package main

import (
	"context"
	"database/sql"
	"time"
)

const refusalSchema = `
CREATE TABLE IF NOT EXISTS refusal_5m (
	bucket INTEGER NOT NULL,
	provider TEXT NOT NULL CHECK(provider='claude'),
	account TEXT NOT NULL,
	model TEXT NOT NULL,
	project_id TEXT NOT NULL,
	worker TEXT NOT NULL,
	issue INTEGER NOT NULL,
	name TEXT NOT NULL,
	owner TEXT NOT NULL,
	first_at INTEGER NOT NULL,
	last_at INTEGER NOT NULL,
	attempts INTEGER NOT NULL,
	PRIMARY KEY(bucket,provider,account,model,project_id,worker,issue)
) WITHOUT ROWID;`

const refusalNoticeWindow = 24 * time.Hour

func (h *usageHistory) noteRefusal(key string, at int64) {
	if h.refusals == nil {
		h.refusals = make(map[string]int64)
	}
	h.refusals[key] = max(h.refusals[key], at)
}

// Restore only the last timestamp per account. A missing notice must never
// interrupt the history writer or require a query on each dashboard poll.
func (s *historyStore) recentRefusals(now time.Time) map[string]int64 {
	since := now.Add(-refusalNoticeWindow)
	rows, err := s.db.Query(`SELECT account,max(last_at) FROM refusal_5m
		WHERE bucket BETWEEN ? AND ? AND last_at>? AND last_at<=? GROUP BY account`,
		historyBucket(since), historyBucket(now), since.Unix(), now.Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	recent := make(map[string]int64)
	for rows.Next() {
		var key string
		var at int64
		if rows.Scan(&key, &at) != nil {
			return nil
		}
		recent[key] = at
	}
	if rows.Err() != nil {
		return nil
	}
	return recent
}

// Called only for accepted provider attempts in the usage transaction. A
// locally blocked request never reached Claude and cannot add a refusal.
func writeRefusal(tx *sql.Tx, k usageKey, p projectRegistration, at int64) error {
	if p.ID == "" {
		p = projectRegistration{ID: "unmeasured"}
	}
	_, err := tx.Exec(`INSERT INTO refusal_5m
		(bucket,provider,account,model,project_id,worker,issue,name,owner,first_at,last_at,attempts)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,1)
		ON CONFLICT(bucket,provider,account,model,project_id,worker,issue) DO UPDATE SET
		first_at=min(first_at,excluded.first_at), last_at=max(last_at,excluded.last_at), attempts=attempts+1`,
		k.bucket, k.provider, k.account, k.model, p.ID, p.Group, p.Issue, p.Name, p.Owner, at, at)
	return err
}

func (s *statisticsReport) readRefusals(ctx context.Context, tx *sql.Tx, edges []int64, filter string, args []any, cfg settings) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='refusal_5m')`).Scan(&exists); err != nil || !exists {
		return err
	}
	labels, group := "project_id,max(name) AS name,max(owner) AS owner,issue", "project_id,issue,model"
	if !cfg.projectsEnabled() {
		// Keep model counts visible without disclosing previously tracked projects.
		labels, group = "'unmeasured' AS project_id,'' AS name,'' AS owner,0 AS issue", "model"
	}
	query := "SELECT " + labels + `,model,min(first_at) AS first_at,max(last_at) AS last_at,sum(attempts) AS attempts
		FROM refusal_5m WHERE bucket>=? AND bucket<? AND provider='claude'` + filter +
		" GROUP BY " + group + " ORDER BY last_at DESC,project_id,issue,model"
	rows, err := statisticsRows(ctx, tx, nil, query, edges, false, args...)
	if err != nil {
		return err
	}
	names := projectNames(rows, cfg.ProjectAliases)
	for _, row := range rows {
		id := row["project_id"].(string)
		row["project"] = names[id]
		if issue := row["issue"].(int64); issue > 0 && issue <= 1<<53-1 {
			if repo := projectGitHubRepo(id, row["owner"].(string), row["name"].(string)); repo != "" {
				row["github_repo"] = repo
			}
		}
		delete(row, "name")
		delete(row, "owner")
	}
	s.Refusals = rows
	return nil
}
