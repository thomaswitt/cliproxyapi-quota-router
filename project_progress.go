package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

type progressProject struct {
	ID   string `json:"project_id"`
	Name string `json:"project"`
	Repo string `json:"github_repo"`
}

type progressReport struct {
	progressProject
	Since           int64           `json:"since"`
	CheckedAt       int64           `json:"checked_at"`
	Complete        bool            `json:"complete"`
	Partial         bool            `json:"partial"`
	FirstActivity   int64           `json:"first_activity"`
	AsOf            int64           `json:"as_of"`
	Dropped         int             `json:"dropped"`
	Unresolved      int             `json:"unresolved"`
	UnverifiedEpics int             `json:"unverified_epics"`
	ParentChanges   bool            `json:"parent_changes"`
	Issues          []progressIssue `json:"issues"`
	Epics           []progressEpic  `json:"epics"`
}

type progressIssue struct {
	Number      int64  `json:"issue"`
	Title       string `json:"title"`
	Parent      int64  `json:"parent"`
	ParentTitle string `json:"parent_title"`
	Tracked     bool   `json:"tracked"`
	Worked      bool   `json:"worked"`
	Started     bool   `json:"started"`
	Completed   bool   `json:"completed"`
	InProgress  bool   `json:"in_progress"`
	Open        bool   `json:"open"`
	Reason      string `json:"reason"`
	StartedAt   int64  `json:"started_at"`
	CompletedAt int64  `json:"completed_at"`
}

type progressEpic struct {
	progressIssue
	EarliestStart     int64   `json:"earliest_start,omitempty"`
	TrackedInProgress bool    `json:"tracked_in_progress"`
	Done              int     `json:"done"`
	Remaining         int     `json:"remaining"`
	Dropped           int     `json:"dropped"`
	Total             int     `json:"total"`
	ActiveIssues      []int64 `json:"active_issues"`
	Incomplete        bool    `json:"incomplete"`
}

type progressEvent struct {
	At     int64  `json:"at"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// Only the optional helper creates these tables. Discover projects independently
// of the usage window so a quiet day can still show work completed on GitHub.
func (p *projectReport) readProgress(ctx context.Context, tx *sql.Tx, q statisticsQuery, aliases map[string]string, now time.Time) error {
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=2 FROM sqlite_schema WHERE type='table'
		AND name IN ('project_progress','project_progress_sync')`).Scan(&enabled); err != nil || !enabled {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT project_id,repo,since,checked_at,complete
		FROM project_progress_sync ORDER BY repo`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r progressReport
		if err := rows.Scan(&r.ID, &r.Repo, &r.Since, &r.CheckedAt, &r.Complete); err != nil {
			return err
		}
		owner, name, ok := strings.Cut(r.Repo, "/")
		if !ok || projectGitHubRepo(r.ID, owner, name) == "" {
			continue
		}
		r.Name = cmp.Or(aliases[r.ID], name)
		p.ProgressProjects = append(p.ProgressProjects, r.progressProject)
		if r.ID == q.ProgressProject {
			p.Progress = &r
		}
	}
	if err := rows.Err(); err != nil || p.Progress == nil {
		return err
	}
	first, until := q.Edges[0], q.Edges[len(q.Edges)-1]
	r := p.Progress
	r.AsOf = min(until, now.Unix())
	r.Partial = !r.Complete || first < r.Since
	return r.read(ctx, tx, first, min(until, now.Unix()+1))
}

type progressItem struct {
	progressIssue
	issueType              string
	created, added, closed int64
	expected, linked       int
	children               []*progressItem
	rollup                 *progressEpic
	possibleStart          int64
}

// The issue's current stateReason describes the latest closure only.
// Earlier closures must use their own reason from the timeline.
func (i *progressItem) replay(events []progressEvent, state string, first, until int64) {
	status, reason := "", ""
	at := int64(0)
	for _, e := range events {
		if e.At < i.created || e.At >= until {
			continue
		}
		switch e.Kind {
		case "status":
			status = strings.ToLower(strings.TrimSpace(e.Status))
			if status == "in progress" && i.StartedAt == 0 {
				i.StartedAt = e.At
			}
		case "closed":
			at, reason = e.At, e.Reason
		case "reopened":
			at, reason = 0, ""
		}
	}
	if state == "CLOSED" && i.closed > 0 && i.closed < until {
		if i.closed != at || i.Reason != "" {
			reason = i.Reason
		}
		at = i.closed
	}
	i.Reason = reason
	i.closed = at
	i.Open = at == 0
	i.InProgress = i.Open && status == "in progress"
	i.Started = i.StartedAt >= first && i.StartedAt != 0
	if i.Reason == "COMPLETED" {
		i.CompletedAt = at
		i.Completed = at >= first
	}
}

func (r *progressReport) read(ctx context.Context, tx *sql.Tx, first, until int64) error {
	// Aggregate across accounts and models once per issue. Date filtering only
	// applies to worked, never to the list of linked issues or their start dates.
	rows, err := tx.QueryContext(ctx, `WITH activity AS (
		SELECT issue,min(bucket)*300 AS first_at,
		       max(bucket>=? AND bucket<? AND success>0) AS worked
		FROM project_usage_5m WHERE project_id=? AND issue>0 AND provider='claude' GROUP BY issue
	)
	SELECT i.issue,i.title,i.issue_type,i.state,i.reason,i.created_at,i.closed_at,i.parent,i.added_at,
	       i.children,i.events,coalesce(a.first_at,0),coalesce(a.worked,0)
	FROM project_progress i LEFT JOIN activity a ON a.issue=i.issue
	WHERE i.project_id=? ORDER BY i.issue`, first/300, (until+299)/300, r.ID, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make(map[int64]*progressItem)
	var ordered []*progressItem
	for rows.Next() {
		i := new(progressItem)
		var state string
		var events []progressEvent
		var raw []byte
		var activity int64
		if err := rows.Scan(&i.Number, &i.Title, &i.issueType, &state, &i.Reason, &i.created, &i.closed, &i.Parent,
			&i.added, &i.expected, &raw, &activity, &i.Worked); err != nil {
			return err
		}
		if i.Number <= 0 || i.Number > 2147483647 || !validIssueTitle(i.Title) || !validIssueState(state) ||
			i.created <= 0 || i.Parent < 0 || i.Parent > 2147483647 || i.Number == i.Parent ||
			i.expected < 0 || json.Unmarshal(raw, &events) != nil {
			r.Partial = true
			continue
		}
		if activity > 0 {
			i.Tracked = true
			if r.FirstActivity == 0 || activity < r.FirstActivity {
				r.FirstActivity = activity
			}
		}
		// A later move means the current parent map alone cannot establish
		// the former epic's membership or completion in this window.
		for _, event := range events {
			if event.Kind == "reparented" && event.At >= until && i.created < until {
				r.ParentChanges = true
			}
		}
		i.replay(events, state, first, until)
		items[i.Number] = i
		ordered = append(ordered, i)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.summarize(items, ordered, first, until)
	return nil
}

// Internal work queues can have children too. Prefer GitHub's issue type.
// Repositories without types can use top-level parents and named nested epics.
func (i *progressItem) isEpic() bool {
	if i.issueType != "" {
		return strings.EqualFold(i.issueType, "epic")
	}
	return strings.HasPrefix(strings.ToUpper(i.Title), "EPIC:") ||
		(i.Parent == 0 && (i.expected > 0 || len(i.children) > 0))
}

func (r *progressReport) summarize(items map[int64]*progressItem, ordered []*progressItem, first, until int64) {
	r.Epics = []progressEpic{}
	r.Issues = []progressIssue{}
	for _, i := range ordered {
		if p := items[i.Parent]; p != nil {
			p.linked++
			if i.created < until && p.created < until && i.added < until {
				i.ParentTitle = p.Title
				p.children = append(p.children, i)
			} else {
				i.Parent = 0
			}
		}
	}
	for _, i := range ordered {
		if i.created >= until {
			continue
		}
		if i.closed >= first {
			switch i.Reason {
			case "COMPLETED":
			case "NOT_PLANNED", "DUPLICATE":
				r.Dropped++
			default:
				r.Unresolved++
			}
		}
		if i.isEpic() {
			epic := i.aggregate(first)
			if i.Reason == "COMPLETED" && !epic.Open && epic.CompletedAt == 0 {
				r.UnverifiedEpics++
			}
			if epic.Open || epic.Completed || epic.Started || epic.Worked {
				r.Epics = append(r.Epics, *epic)
			}
			continue
		}
		if i.Started || i.Completed || i.InProgress || i.Worked {
			r.Issues = append(r.Issues, i.progressIssue)
		}
	}
}

// An epic starts when work on its first task belongs to the epic. A pre-existing
// task cannot make it start before it was created or before the task was added.
// A closed parent with outstanding work is still unfinished. Direct counts never
// double-count descendants, but nested work can delay the completion date.
func (i *progressItem) aggregate(first int64) *progressEpic {
	if i.rollup != nil {
		return i.rollup
	}
	e := &progressEpic{progressIssue: i.progressIssue, ActiveIssues: []int64{}, Total: len(i.children)}
	i.rollup = e
	i.possibleStart = 0
	if i.isEpic() {
		e.StartedAt = 0
	} else if i.CompletedAt > 0 && i.StartedAt == 0 {
		// An ordinary task may itself have started before its first follow-up.
		i.possibleStart = i.created
	}
	e.Incomplete = i.expected != i.linked
	e.TrackedInProgress = i.Tracked && i.InProgress
	for _, c := range i.children {
		item := c.progressIssue
		active := item.Tracked && item.InProgress
		if c.expected > 0 || len(c.children) > 0 {
			nested := c.aggregate(first)
			item = nested.progressIssue
			active = nested.TrackedInProgress
			e.Incomplete = e.Incomplete || (nested.Open && nested.Incomplete)
		}
		// Nested epics have their own activity. Only roll up ordinary tasks
		// to avoid double-counting the same work in the tracked overview.
		if !c.isEpic() {
			e.Tracked = e.Tracked || item.Tracked
			e.Worked = e.Worked || item.Worked
			e.TrackedInProgress = e.TrackedInProgress || active
			if item.InProgress {
				e.ActiveIssues = append(e.ActiveIssues, c.Number)
			}
		}
		switch {
		case item.Open:
			e.Remaining++
		case item.Reason == "NOT_PLANNED" || item.Reason == "DUPLICATE":
			e.Dropped++
			e.CompletedAt = max(e.CompletedAt, c.closed)
			continue
		case item.CompletedAt > 0:
			e.Done++
			e.CompletedAt = max(e.CompletedAt, item.CompletedAt)
		default:
			e.Incomplete = true
			e.Remaining++
		}
		// Unknown starts can extend the measured duration only as far back as
		// both issues existed and the task could have belonged to this parent.
		joined := max(i.created, c.created, c.added)
		if item.CompletedAt > 0 && joined > item.CompletedAt {
			continue
		}
		undated := item.StartedAt == 0 || c.added == 0
		if c.possibleStart > 0 || (undated && (item.CompletedAt > 0 || item.StartedAt > 0)) {
			possible := max(joined, cmp.Or(c.possibleStart, item.StartedAt))
			if i.possibleStart == 0 || possible < i.possibleStart {
				i.possibleStart = possible
			}
			e.Incomplete = e.Incomplete || possible == 0
		}
		if undated {
			continue
		}
		s := max(item.StartedAt, joined)
		if item.CompletedAt > 0 && s > item.CompletedAt {
			continue
		}
		if e.StartedAt == 0 || s < e.StartedAt {
			e.StartedAt = s
		}
	}
	e.InProgress = i.InProgress || len(e.ActiveIssues) > 0
	e.Started = e.StartedAt != 0 && e.StartedAt >= first
	e.Open = i.Open || (i.Reason == "COMPLETED" && e.Remaining > 0)
	if e.Open || i.CompletedAt == 0 || i.expected != i.linked {
		e.CompletedAt = 0
	}
	if e.StartedAt > 0 && i.possibleStart >= e.StartedAt {
		i.possibleStart = 0
	}
	if i.possibleStart > 0 {
		e.Incomplete = true
		if e.CompletedAt > 0 && e.StartedAt > 0 {
			e.EarliestStart = i.possibleStart
		}
	}
	e.Completed = e.CompletedAt >= first && e.CompletedAt != 0
	slices.Sort(e.ActiveIssues)
	return e
}
