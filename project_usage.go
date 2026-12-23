package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const projectKeyColumns = "bucket,provider,account,model,project_id,worker,issue,parent"

var projectSchema = `
CREATE TABLE IF NOT EXISTS project_usage_5m (
 bucket INTEGER NOT NULL,
 provider TEXT NOT NULL,
 account TEXT NOT NULL,
 model TEXT NOT NULL,
 project_id TEXT NOT NULL,
 worker TEXT NOT NULL,
 issue INTEGER NOT NULL,
 parent INTEGER NOT NULL,
 name TEXT NOT NULL,
 owner TEXT NOT NULL,
 ` + strings.Join(usageColumns, " INTEGER NOT NULL,\n ") + ` INTEGER NOT NULL,
 PRIMARY KEY(` + projectKeyColumns + `)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS project_issue_usage ON project_usage_5m(project_id,issue) WHERE issue>0;
CREATE TABLE IF NOT EXISTS project_issues (
 project_id TEXT NOT NULL,
 issue INTEGER NOT NULL,
 title TEXT NOT NULL,
 parent INTEGER NOT NULL,
 parent_title TEXT NOT NULL,
 checked_at INTEGER NOT NULL,
 PRIMARY KEY(project_id,issue)
) WITHOUT ROWID;`

// Before deleting expired buckets, check only the issues in those buckets.
// The partial index also covers the bucket through the usage primary key.
const expireProjectIssues = `DELETE FROM project_issues
 WHERE (project_id,issue) IN (
   SELECT project_id,issue FROM project_usage_5m WHERE bucket<?1 AND issue>0
 ) AND NOT EXISTS (
   SELECT 1 FROM project_usage_5m u WHERE u.project_id=project_issues.project_id
   AND u.issue=project_issues.issue AND u.issue>0 AND u.bucket>=?1
 )`

type projectKey struct {
	usageKey
	projectRegistration
}

var addProjectSQL = usageInsertSQL("project_usage_5m", projectKeyColumns, "name", "owner")

func saveProjectTotals(tx *sql.Tx, totals map[projectKey]usageTotals) error {
	if len(totals) == 0 {
		return nil
	}
	stmt, err := tx.Prepare(addProjectSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for k, t := range totals {
		if err := t.save(stmt, k.bucket, k.provider, k.account, k.model, k.ID, k.Group, k.Issue, k.Parent, k.Name, k.Owner); err != nil {
			return err
		}
	}
	return nil
}

type projectReport struct {
	Available        bool              `json:"available"`
	FirstBucket      int64             `json:"first_bucket,omitempty"`
	Rows             []map[string]any  `json:"rows"`
	ProgressProjects []progressProject `json:"progress_projects,omitempty"`
	Progress         *progressReport   `json:"progress,omitempty"`
}

func newProjectReport(cfg settings) *projectReport {
	p := &projectReport{Rows: []map[string]any{}}
	if root := openRegistry(cfg.ProjectRegistryDir); root != nil {
		root.Close()
		p.Available = true
	}
	return p
}

// Reconcile against the ordinary counters in the very same read transaction.
// Earlier installations and periods without a registry have unknown attribution.
// They are different from observed sessions with no matching registration.
func (p *projectReport) read(ctx context.Context, tx *sql.Tx, usage []map[string]any, edges []int64, filter string, args []any, aliases map[string]string) error {
	var exists, issues, states bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_usage_5m'),
		EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='project_issues'),
		(SELECT count(*)=3 FROM pragma_table_info('project_issues') WHERE name IN ('state','parent_state','state_checked_at'))`).Scan(&exists, &issues, &states); err != nil {
		return err
	}
	if exists {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(min(bucket), 0) * 300 FROM project_usage_5m").Scan(&p.FirstBucket); err != nil {
			return err
		}
		grouped := "SELECT project_id, max(name) AS name, max(owner) AS owner, worker, issue, parent, provider, model, " + usageSums(false) +
			" FROM project_usage_5m WHERE bucket>=? AND bucket<? AND provider='claude'" + filter +
			" GROUP BY project_id,worker,issue,parent,provider,model"
		// Current GitHub metadata describes an issue across all its historical
		// groups. Attach it only after filtering and summing the usage.
		query := "SELECT u.* FROM (" + grouped + ") u"
		if issues {
			query = `SELECT u.*, i.title AS github_title, i.parent AS github_parent,
				i.parent_title AS github_parent_title, i.checked_at AS github_checked_at`
			if states {
				// An older helper can change the parent without refreshing its status.
				query += `, CASE WHEN i.state_checked_at=i.checked_at THEN i.state END AS github_state`
			}
			query += ` FROM (` + grouped + `) u LEFT JOIN project_issues i
				ON i.project_id=u.project_id AND i.issue=u.issue AND i.checked_at BETWEEN 1 AND unixepoch()`
		}
		query += " ORDER BY u.project_id,u.worker,u.issue,u.parent,u.model"
		rows, err := statisticsRows(ctx, tx, nil, query, edges, false, args...)
		if err != nil {
			return err
		}
		p.Rows = rows
	}
	names := projectNames(p.Rows, aliases)
	missing := make(map[string]map[string]any)
	for _, r := range usage {
		if r["provider"] != "claude" {
			continue
		}
		model := r["model"].(string)
		row := missing[model]
		if row == nil {
			row = map[string]any{"project_id": "unmeasured", "project": "Not measured", "group": "", "issue": int64(0), "parent": int64(0), "provider": "claude", "model": model}
			missing[model] = row
		}
		for _, c := range usageColumns {
			n, _ := row[c].(int64)
			row[c] = n + r[c].(int64)
		}
	}
	for _, r := range p.Rows {
		id := r["project_id"].(string)
		r["project"] = names[id]
		issue := r["issue"].(int64)
		if issue > 0 && issue <= 1<<53-1 {
			if repo := projectGitHubRepo(id, r["owner"].(string), r["name"].(string)); repo != "" {
				r["github_repo"] = repo
			}
		}
		valid := r["github_repo"] != nil && validIssueMetadata(r, issue)
		if !valid {
			delete(r, "github_title")
			delete(r, "github_parent")
			delete(r, "github_parent_title")
			delete(r, "github_checked_at")
		}
		if !valid || !validIssueState(r["github_state"]) {
			delete(r, "github_state")
		}
		r["group"] = r["worker"]
		delete(r, "name")
		delete(r, "owner")
		delete(r, "worker")
		row := missing[r["model"].(string)]
		if row == nil {
			return errors.New("project usage without matching usage")
		}
		for _, c := range usageColumns {
			value := row[c].(int64) - r[c].(int64)
			if value < 0 {
				return errors.New("project usage exceeds total")
			}
			row[c] = value
		}
	}
	if err := p.readParents(ctx, tx, states); err != nil {
		return err
	}
	var keys []string
	for model, r := range missing {
		if r["success"].(int64) > 0 || r["failed"].(int64) > 0 {
			keys = append(keys, model)
		}
	}
	slices.Sort(keys)
	for _, model := range keys {
		p.Rows = append(p.Rows, missing[model])
	}
	return nil
}

// Siblings refresh on different schedules. Keep each child's own relationship
// but share the latest verified parent observation across all dates and models.
func (p *projectReport) readParents(ctx context.Context, tx *sql.Tx, states bool) error {
	type key struct {
		project string
		number  int64
	}
	wanted := make(map[key][]map[string]any)
	var projects []any
	for _, row := range p.Rows {
		if number, _ := row["github_parent"].(int64); number > 0 {
			k := key{row["project_id"].(string), number}
			wanted[k] = append(wanted[k], row)
			if len(projects) == 0 || projects[len(projects)-1] != k.project {
				projects = append(projects, k.project)
			}
		}
	}
	if len(projects) == 0 {
		return nil
	}
	status := "NULL AS state, NULL AS parent_state"
	if states {
		status = `CASE WHEN state_checked_at=checked_at THEN state END AS state,
			CASE WHEN state_checked_at=checked_at THEN parent_state END AS parent_state`
	}
	query := `WITH cache AS (
		SELECT project_id,issue,title,parent,parent_title,checked_at,` + status + `
		FROM project_issues WHERE project_id IN (?` + strings.Repeat(",?", len(projects)-1) + `)
			AND typeof(checked_at)='integer' AND checked_at BETWEEN 1 AND unixepoch()
			AND typeof(issue)='integer' AND issue BETWEEN 1 AND 9007199254740991 AND issue<>parent AND title<>''
	), observations AS (
		SELECT project_id,issue AS number,title,state,checked_at,issue FROM cache
		UNION ALL
		SELECT project_id,parent,parent_title,parent_state,checked_at,issue FROM cache WHERE typeof(parent)='integer' AND parent>0
	)
	SELECT project_id,number,title,state,checked_at FROM observations WHERE typeof(title)='text'
	ORDER BY coalesce(state IN ('OPEN','CLOSED'),0) DESC, checked_at DESC, issue=number DESC, issue`
	rows, err := tx.QueryContext(ctx, query, projects...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k key
		var title string
		var state any
		var checked int64
		if err := rows.Scan(&k.project, &k.number, &title, &state, &checked); err != nil {
			return err
		}
		if len(wanted[k]) == 0 || !validIssueTitle(title) {
			continue
		}
		for _, row := range wanted[k] {
			row["github_parent_title"], row["github_parent_checked_at"] = title, checked
			if validIssueState(state) {
				row["github_parent_state"] = state
			}
		}
		delete(wanted, k)
		if len(wanted) == 0 {
			break
		}
	}
	return rows.Err()
}

func validIssueState(value any) bool {
	return value == "OPEN" || value == "CLOSED"
}

func validIssueTitle(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 512 &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

func validIssueMetadata(row map[string]any, issue int64) bool {
	title, _ := row["github_title"].(string)
	parent, hasParent := row["github_parent"].(int64)
	parentTitle, hasTitle := row["github_parent_title"].(string)
	_, checked := row["github_checked_at"].(int64)
	return checked && validIssueTitle(title) && hasParent && hasTitle &&
		(parent == 0 && parentTitle == "" || parent > 0 && parent <= 1<<53-1 && parent != issue && validIssueTitle(parentTitle))
}

func projectNames(rows []map[string]any, aliases map[string]string) map[string]string {
	names := map[string]string{"unassigned": "Unassigned", "unmeasured": "Not measured"}
	owners := map[string]string{}
	for _, r := range rows {
		id := r["project_id"].(string)
		if _, ok := names[id]; ok {
			continue
		}
		label := aliases[id]
		if label == "" {
			label = r["name"].(string)
		}
		names[id], owners[id] = label, r["owner"].(string)
	}
	for pass := 0; pass < 2; pass++ {
		count := make(map[string]int)
		for _, name := range names {
			count[strings.ToLower(name)]++
		}
		for id, owner := range owners {
			name := names[id]
			if count[strings.ToLower(name)] < 2 {
				continue
			}
			if pass == 0 && owner != "" {
				names[id] = owner + "/" + name
			}
			if pass == 1 {
				names[id] = statisticsLabel(name, id)
			}
		}
	}
	return names
}
