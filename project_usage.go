package main

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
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
) WITHOUT ROWID;`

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
	Available   bool             `json:"available"`
	FirstBucket int64            `json:"first_bucket,omitempty"`
	Rows        []map[string]any `json:"rows"`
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
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='project_usage_5m')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(min(bucket), 0) * 300 FROM project_usage_5m").Scan(&p.FirstBucket); err != nil {
			return err
		}
		query := "SELECT project_id, max(name) AS name, max(owner) AS owner, worker, issue, parent, provider, model, " + usageSums(false) +
			" FROM project_usage_5m WHERE bucket>=? AND bucket<? AND provider='claude'" + filter +
			" GROUP BY project_id,worker,issue,parent,provider,model ORDER BY project_id,worker,issue,parent,model"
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
		if r["issue"].(int64) > 0 {
			if repo := projectGitHubRepo(id, r["owner"].(string), r["name"].(string)); repo != "" {
				r["github_repo"] = repo
			}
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
