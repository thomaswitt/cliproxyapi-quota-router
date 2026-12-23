package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestProgressReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	now := time.Now().Truncate(5 * time.Minute)
	r := testUsageRouter(path, now)
	r.config.ProjectRegistryDir = t.TempDir()
	first := now.Add(-48 * time.Hour).Unix()
	until := first + 86400
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00github.com/acme/demo")))
	read := func(project string, lo, hi int64) *projectReport {
		t.Helper()
		body, _ := json.Marshal(statisticsQuery{Projects: true, ProgressProject: project, Edges: []int64{lo, hi}})
		v, err := r.statistics(body, now)
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport).Projects
	}
	if p := read(id, first, until); p.Progress != nil || len(p.ProgressProjects) != 0 {
		t.Fatal("progress enabled without helper")
	}
	if _, err := store.db.Exec(`
		CREATE TABLE project_progress_sync (project_id TEXT PRIMARY KEY,repo TEXT,since INTEGER,checked_at INTEGER,complete INTEGER);
		CREATE TABLE project_progress (project_id TEXT, issue INTEGER, title TEXT, issue_type TEXT, state TEXT, reason TEXT, created_at INTEGER,
			closed_at INTEGER, parent INTEGER, added_at INTEGER, children INTEGER, events TEXT, checked_at INTEGER, PRIMARY KEY(project_id,issue));
		INSERT INTO project_progress_sync VALUES (?1,'acme/demo',?2,?3,1),('invalid','acme/demo',?2,?3,1)`,
		id, first-86400, now.Unix()); err != nil {
		t.Fatal(err)
	}
	insert := func(n, parent, children int64, title string, start, closed, added int64, reason string) {
		t.Helper()
		state := "OPEN"
		events := []progressEvent{}
		if start != 0 {
			events = append(events, progressEvent{At: start, Kind: "status", Status: "In progress"})
		}
		if closed != 0 {
			state = "CLOSED"
			events = append(events, progressEvent{At: closed, Kind: "closed"})
		}
		raw, _ := json.Marshal(events)
		_, err := store.db.Exec(`INSERT INTO project_progress VALUES (?,?,?,'',?,?,?,?,?,?,?,?,?)`,
			id, n, title, state, reason, first-86400, closed, parent, added, children, string(raw), now.Unix())
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(1, 0, 3, "EPIC: One", 0, first+100, 0, "COMPLETED")
	insert(2, 1, 0, "Early", first-3600, first, first-60, "COMPLETED")
	insert(3, 1, 0, "Later", first+60, first+120, first-60, "COMPLETED")
	insert(4, 1, 0, "Canceled", 0, first+30, first-60, "NOT_PLANNED")
	insert(5, 0, 0, "Still working", first-7200, until, 0, "COMPLETED")
	insert(6, 0, 0, "No start", 0, first+50, 0, "COMPLETED")
	insert(7, 0, 0, "Starts at end", until, 0, 0, "")
	insert(8, 0, 0, "No linked work", first+300, 0, 0, "")
	linked := projectRegistration{ID: id, Name: "demo", Owner: "acme", Issue: 2}
	seedIssueUsage(t, store, map[projectKey]usageTotals{
		{usageKey{first/300 - 1, "claude", "account", "opus"}, linked}: {Success: 1},
	})
	if p := read("", first, until); len(p.ProgressProjects) != 1 || p.ProgressProjects[0].Repo != "acme/demo" || p.Progress != nil {
		t.Fatal("unexpected project catalog", p)
	}
	p := read(id, first, until)
	if len(p.Rows) != 0 || p.Progress == nil {
		t.Fatal("a day without local requests still has GitHub events")
	}
	got := p.Progress
	if got.FirstActivity != first-300 || got.Dropped != 1 || got.Partial || got.AsOf != until ||
		len(got.Epics) != 1 || len(got.Issues) != 5 {
		t.Fatalf("%+v", got)
	}
	epic := got.Epics[0]
	if !epic.Tracked || epic.Worked || !epic.Completed || epic.Started || epic.StartedAt != first-60 ||
		epic.CompletedAt != first+120 || epic.Incomplete || epic.Total != 3 || epic.Done != 2 || epic.Dropped != 1 {
		t.Fatalf("wrong epic %+v", epic)
	}
	early, later, open, incomplete := got.Issues[0], got.Issues[1], got.Issues[2], got.Issues[3]
	if !early.Tracked || early.Started || !early.Completed || early.StartedAt != first-3600 || early.ParentTitle != epic.Title ||
		later.Tracked || !later.Started || !later.Completed || !open.InProgress || !open.Open || open.CompletedAt != 0 ||
		!incomplete.Completed || incomplete.StartedAt != 0 {
		t.Fatalf("unexpected issue history %+v", got.Issues)
	}
	// Multiple successful attempts for an issue, including across providers'
	// accounts, still count as just one issue. Failed-only work is not activity.
	linked.Issue = 3
	failed := linked
	failed.Issue = 8
	seedIssueUsage(t, store, map[projectKey]usageTotals{
		{usageKey{first / 300, "claude", "account", "opus"}, linked}:   {Success: 2},
		{usageKey{first/300 + 1, "claude", "other", "sonnet"}, linked}: {Success: 4},
		{usageKey{first/300 + 1, "claude", "other", "sonnet"}, failed}: {Failed: 2},
	})
	got = read(id, first, until).Progress
	if !got.Issues[1].Worked || !got.Epics[0].Worked || got.Issues[4].Worked || len(got.Issues) != 5 {
		t.Fatal(got)
	}
	if _, err := store.db.Exec(`UPDATE project_progress SET events=json_insert(events,'$[#]',json_object('at',?,'kind','reparented')) WHERE issue=2`, until); err != nil {
		t.Fatal(err)
	}
	if !read(id, first, until).Progress.ParentChanges {
		t.Fatal("a later reassignment must flag the historical parent counts")
	}
	if _, err := store.db.Exec("DELETE FROM project_progress WHERE issue=2"); err != nil {
		t.Fatal(err)
	}
	got = read(id, first, until).Progress
	if len(got.Epics) != 1 || got.Epics[0].Completed || !got.Epics[0].Incomplete || got.UnverifiedEpics != 1 {
		t.Fatal("missing child must prevent confirmed completion")
	}
}

func TestProgressReplay(t *testing.T) {
	events := []progressEvent{
		{At: 100, Kind: "status", Status: "In progress"}, {At: 140, Kind: "status", Status: "Ready"}, {At: 160, Kind: "status", Status: "In progress"},
		{At: 180, Kind: "closed", Reason: "COMPLETED"}, {At: 181, Kind: "status", Status: "Done"}, {At: 210, Kind: "reopened"},
		{At: 215, Kind: "status", Status: "In progress"}, {At: 240, Kind: "closed"},
	}
	for _, tc := range []struct {
		until        int64
		active, open bool
		at           int64
	}{
		{150, false, true, 0}, {180, true, true, 0}, {190, false, false, 180},
		{215, false, true, 0}, {230, true, true, 0}, {241, false, false, 240},
	} {
		i := progressItem{closed: 240, progressIssue: progressIssue{Reason: "COMPLETED"}}
		i.replay(events, "CLOSED", 120, tc.until)
		if i.InProgress != tc.active || i.Open != tc.open || i.StartedAt != 100 || i.Started || i.CompletedAt != tc.at {
			t.Fatalf("until=%d %+v", tc.until, i)
		}
	}
}

func TestProgressQueryFilters(t *testing.T) {
	now := time.Now().Truncate(time.Hour)
	for _, q := range []statisticsQuery{
		{Projects: true, ProgressProject: "demo"},
		{ProgressProject: fmt.Sprintf("%064d", 1)},
		{Projects: true, ProgressProject: fmt.Sprintf("%064d", 1), Account: "other"},
		{Projects: true, ProgressProject: fmt.Sprintf("%064d", 1), Provider: "codex"},
	} {
		q.Edges = []int64{now.Unix() - 3600, now.Unix()}
		data, _ := json.Marshal(q)
		var parsed statisticsQuery
		if err := parsed.parse(data, now); !errors.Is(err, errStatisticsRange) {
			t.Fatal(q, err)
		}
	}
}

func TestProgressNestedActivity(t *testing.T) {
	// An ordinary task with follow-ups keeps its own start and status.
	root := &progressItem{progressIssue: progressIssue{Number: 1, Open: true}, issueType: "Epic", expected: 2}
	task := &progressItem{progressIssue: progressIssue{Number: 2, Parent: 1, Open: true, InProgress: true, StartedAt: 100, Tracked: true, Worked: true}, issueType: "Task", expected: 1, added: 110}
	followup := &progressItem{progressIssue: progressIssue{Number: 3, Parent: 2, Open: true}, issueType: "Bug", added: 150}
	nested := &progressItem{progressIssue: progressIssue{Number: 4, Parent: 1, Open: true}, issueType: "EPIC", expected: 1, added: 130}
	different := &progressItem{progressIssue: progressIssue{Number: 5, Parent: 4, Open: true, InProgress: true, StartedAt: 150}, issueType: "Task", added: 145}
	batch := &progressItem{progressIssue: progressIssue{Number: 6, Open: true, InProgress: true}, issueType: "Internal", expected: 1}
	later := &progressItem{progressIssue: progressIssue{Number: 7, Parent: 6, Open: true, InProgress: true, StartedAt: 160}, added: 210}
	items := []*progressItem{root, task, followup, nested, different, batch, later}
	byID := map[int64]*progressItem{}
	for _, i := range items {
		byID[i.Number] = i
	}
	r := progressReport{}
	r.summarize(byID, items, 90, 200)
	if len(r.Epics) != 2 || len(r.Issues) != 4 || r.Issues[3].Parent != 0 {
		t.Fatal("wrong hierarchy", r.Epics, r.Issues)
	}
	first, second := r.Epics[0], r.Epics[1]
	if first.StartedAt != 110 || !first.TrackedInProgress || !first.Worked || !first.Started || first.Total != 2 ||
		len(first.ActiveIssues) != 1 || first.ActiveIssues[0] != 2 || !second.InProgress || second.Tracked || second.TrackedInProgress {
		t.Fatal(first, second)
	}
}

func TestProgressEpicWaitsForChildren(t *testing.T) {
	task := &progressItem{progressIssue: progressIssue{Number: 2, Open: true}}
	parent := &progressItem{progressIssue: progressIssue{Number: 1, Reason: "COMPLETED", CompletedAt: 100}, expected: 1, linked: 1, children: []*progressItem{task}}
	got := parent.aggregate(1)
	if got.Completed || !got.Open || got.CompletedAt != 0 || got.Remaining != 1 {
		t.Fatal("premature completion", got)
	}
	task.Open = false
	task.Reason = "COMPLETED"
	task.CompletedAt = 125
	parent.rollup = nil
	got = parent.aggregate(1)
	if !got.Completed || got.Open || got.CompletedAt != 125 || got.Done != 1 || !got.Incomplete {
		t.Fatal("missing start must not hide completion", got)
	}
	task.Reason = "NOT_PLANNED"
	task.closed, task.CompletedAt = 150, 0
	parent.rollup = nil
	got = parent.aggregate(130)
	if !got.Completed || got.CompletedAt != 150 || got.Done != 0 || got.Dropped != 1 {
		t.Fatal("the last task was dropped after its parent closed", got)
	}
}

func TestProgressEpicStartBounds(t *testing.T) {
	const known, end = 100, 200
	for _, tc := range []struct {
		name                               string
		created, added, started, wantBound int64
	}{
		{"missing status", 30, 40, 0, 40},
		{"missing link", 30, 0, 50, 50},
		{"only creation known", 30, 0, 0, 30},
		{"task predates epic", 10, 0, 0, 20},
		{"task joined later", 30, known + 1, 0, 0},
		{"joined after closure", 30, 160, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			early := &progressItem{progressIssue: progressIssue{StartedAt: tc.started, CompletedAt: 150},
				created: tc.created, added: tc.added}
			dated := &progressItem{progressIssue: progressIssue{StartedAt: known, CompletedAt: known + 10}, added: known - 60}
			parent := &progressItem{progressIssue: progressIssue{Reason: "COMPLETED", CompletedAt: end},
				created: 20, expected: 2, linked: 2, children: []*progressItem{early, dated}}
			e := parent.aggregate(known + 1)
			if !e.Completed || e.CompletedAt != end || e.Done != 2 || e.Started || e.StartedAt != known ||
				e.EarliestStart != tc.wantBound || e.Incomplete != (tc.wantBound > 0) {
				t.Fatalf("unexpected start bounds %+v", e)
			}
		})
	}
}

func TestProgressEpicNestedStartBounds(t *testing.T) {
	unknown := &progressItem{progressIssue: progressIssue{CompletedAt: 150}, created: 70, added: 90}
	dropped := &progressItem{progressIssue: progressIssue{Reason: "NOT_PLANNED"}, created: 30, added: 35, closed: 80}
	nested := &progressItem{progressIssue: progressIssue{CompletedAt: 160}, issueType: "Epic", created: 20,
		added: 100, expected: 2, linked: 2, children: []*progressItem{unknown, dropped}}
	dated := &progressItem{progressIssue: progressIssue{StartedAt: 110, CompletedAt: 140}, added: 50}
	parent := &progressItem{progressIssue: progressIssue{Reason: "COMPLETED", CompletedAt: 200},
		created: 10, expected: 2, linked: 2, children: []*progressItem{nested, dated}}
	e := parent.aggregate(1)
	if !e.Incomplete || e.EarliestStart != 100 || e.StartedAt != 110 || e.Done != 2 {
		t.Fatal("the nested epic must respect its own membership date", e)
	}
	if n := nested.rollup; !n.Incomplete || n.EarliestStart != 0 || n.StartedAt != 0 || n.Dropped != 1 {
		t.Fatal("no confirmed start must not create a duration", n)
	}
	parent.linked, parent.rollup = 1, nil
	if e := parent.aggregate(1); e.Completed || e.EarliestStart != 0 {
		t.Fatal("an unresolved completion cannot have duration bounds", e)
	}
	parent.linked, parent.rollup = 2, nil
	nested.Reason, nested.CompletedAt, nested.closed, nested.rollup = "NOT_PLANNED", 0, 160, nil
	if e := parent.aggregate(1); !e.Completed || e.Incomplete || e.EarliestStart != 0 || e.Dropped != 1 {
		t.Fatal("a dropped branch cannot change the measured start", e)
	}
}
