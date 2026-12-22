package main

import (
	"database/sql"
	"strings"
	"time"
)

// A run is one uninterrupted recording period. Its last sequence number
// acknowledges the batch even if the caller never saw the successful commit.
const usageSchema = `
CREATE TABLE IF NOT EXISTS usage_runs (
	run BLOB PRIMARY KEY,
	started_ns INTEGER NOT NULL,
	through_ns INTEGER NOT NULL,
	sequence INTEGER NOT NULL,
	dropped INTEGER NOT NULL,
	duplicates INTEGER NOT NULL DEFAULT 0,
	missing_ids INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS usage_seen (
	digest BLOB PRIMARY KEY,
	expires INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_seen_expiry ON usage_seen(expires);
CREATE TABLE IF NOT EXISTS usage_5m (
	bucket INTEGER NOT NULL,
	provider TEXT NOT NULL,
	account TEXT NOT NULL,
	model TEXT NOT NULL,
	success INTEGER NOT NULL,
	failed INTEGER NOT NULL,
	streams INTEGER NOT NULL,
	missing_tokens INTEGER NOT NULL,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	reasoning_tokens INTEGER NOT NULL,
	cached_tokens INTEGER NOT NULL,
	cache_read_tokens INTEGER NOT NULL,
	cache_creation_tokens INTEGER NOT NULL,
	total_tokens INTEGER NOT NULL,
	cache_creation_5m_tokens INTEGER NOT NULL,
	cache_creation_1h_tokens INTEGER NOT NULL,
	cache_5m_reported INTEGER NOT NULL,
	cache_1h_reported INTEGER NOT NULL,
	tracked_requests INTEGER NOT NULL,
	continuations INTEGER NOT NULL,
	session_switches INTEGER NOT NULL,
	switch_cache_creation_tokens INTEGER NOT NULL,
	extra_read_tokens INTEGER NOT NULL DEFAULT 0,
	extra_write_tokens INTEGER NOT NULL DEFAULT 0,
	unitemized INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(bucket,provider,account,model)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS usage_timing_5m (
	bucket INTEGER NOT NULL,
	provider TEXT NOT NULL,
	account TEXT NOT NULL,
	model TEXT NOT NULL,
	bin INTEGER NOT NULL,
	ttft INTEGER NOT NULL,
	latency INTEGER NOT NULL,
	PRIMARY KEY(bucket,provider,account,model,bin)
) WITHOUT ROWID;` + cacheHealthSchema + cacheResumeSchema + refusalSchema

var usageColumns = strings.Fields(`success failed streams missing_tokens input_tokens output_tokens
		reasoning_tokens cached_tokens cache_read_tokens cache_creation_tokens total_tokens
		cache_creation_5m_tokens cache_creation_1h_tokens cache_5m_reported cache_1h_reported
		tracked_requests continuations session_switches switch_cache_creation_tokens
		extra_read_tokens extra_write_tokens unitemized`)

// Older five-minute rows cannot reveal the mix of attempts inside a bucket.
// Infer only what the original fields establish for the bucket as a whole.
var legacyUsageExtras = map[string]string{
	"extra_read_tokens": `CASE WHEN provider='codex' AND cache_read_tokens=0 THEN cached_tokens ELSE 0 END`,
	"extra_write_tokens": `CASE WHEN cache_creation_tokens=0 THEN
		cache_creation_5m_tokens+min(cache_creation_1h_tokens,9223372036854775807-cache_creation_5m_tokens)
		ELSE 0 END`,
	"unitemized": `CASE WHEN max(total_tokens,reasoning_tokens,cached_tokens)>0
		AND max(input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,
			cache_creation_5m_tokens,cache_creation_1h_tokens)=0
		AND (provider<>'codex' OR cached_tokens=0)
		THEN max(0,success+min(failed,9223372036854775807-success)-missing_tokens) ELSE 0 END`,
}

func migrateUsage(tx *sql.Tx) error {
	for _, field := range []struct{ table, name, definition string }{
		{"usage_runs", "cache_tracking", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_runs", "cache_context_tracking", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_runs", "request_tracking", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_visits", "completed_ns", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_visits", "cache_ttl", "TEXT NOT NULL DEFAULT 'unknown'"},
		{"project_issues", "state", "TEXT NOT NULL DEFAULT ''"},
		{"project_issues", "parent_state", "TEXT NOT NULL DEFAULT ''"},
		{"project_issues", "state_checked_at", "INTEGER NOT NULL DEFAULT 0"},
		{"quota_states", "auth_paused_ns", "INTEGER"},
	} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", field.table, field.name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + field.table + " ADD COLUMN " + field.name + " " + field.definition); err != nil {
			return err
		}
	}
	var backfill []string
	for _, column := range usageColumns {
		expr, ok := legacyUsageExtras[column]
		if !ok {
			continue
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_5m') WHERE name=?)", column).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE usage_5m ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		backfill = append(backfill, column+"="+expr)
	}
	if len(backfill) > 0 {
		_, err := tx.Exec("UPDATE usage_5m SET " + strings.Join(backfill, ","))
		return err
	}
	return nil
}

// Only fixed internal column names are interpolated. Saturate counters before
// SQLite can promote a large integer to an imprecise floating point value.
var addUsageSQL = usageInsertSQL("usage_5m", "bucket,provider,account,model")

func usageInsertSQL(table, keys string, labels ...string) string {
	columns := usageColumns
	var updates []string
	for _, c := range columns {
		updates = append(updates, c+"="+c+"+min(excluded."+c+",9223372036854775807-"+c+")")
	}
	fields := keys
	if len(labels) > 0 {
		fields += "," + strings.Join(labels, ",")
	}
	return "INSERT INTO " + table + "(" + fields + "," + strings.Join(columns, ",") +
		") VALUES (?" + strings.Repeat(",?", strings.Count(fields, ",")+len(columns)) + ") ON CONFLICT(" + keys + ") DO UPDATE SET " +
		strings.Join(updates, ",")
}

func (g usageTotals) save(stmt *sql.Stmt, keys ...any) error {
	_, err := stmt.Exec(append(keys,
		g.Success, g.Failed, g.Streams, g.MissingTokens, g.Input, g.Output, g.Reasoning, g.Cached, g.CacheRead,
		g.CacheCreation, g.Total, g.CacheCreation5m, g.CacheCreation1h, g.Cache5mReported, g.Cache1hReported,
		g.Tracked, g.Continuations, g.Switches, g.SwitchCacheCreation,
		g.ExtraRead, g.ExtraWrite, g.Unitemized)...)
	return err
}

type usageGroup struct {
	usageTotals
	resumes  map[resumeCohort]*cacheResumeRow
	bins     map[int]*timingCounts
	cache    [4]cacheHealthRow
	contexts map[cacheContext]*cacheContextRow
}

type timingCounts struct{ ttft, latency int64 }

func (g *usageGroup) record(e usageEvent) {
	g.add(e.Totals)
	for i, bin := range [...]int{e.TTFTBin, e.LatencyBin} {
		if bin < 0 {
			continue
		}
		c := g.bins[bin]
		if c == nil {
			c = &timingCounts{}
			g.bins[bin] = c
		}
		if i == 0 {
			c.ttft++
		} else {
			c.latency++
		}
	}
}

// Bound the number of distinct model names even across flushes and reloads.
func loadModels(tx *sql.Tx, k usageKey) (map[string]bool, error) {
	rows, err := tx.Query("SELECT model FROM usage_5m WHERE bucket=? AND provider=? AND account=?", k.bucket, k.provider, k.account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := make(map[string]bool)
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		if m != otherModels {
			models[m] = true
		}
	}
	return models, rows.Err()
}

func (s *historyStore) saveUsage(batch *usageBatch, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped,restore_tracking,cache_tracking,cache_context_tracking,request_tracking)
		VALUES (?,?,?,?,?,?,1,1,1) ON CONFLICT(run) DO UPDATE SET
		through_ns=excluded.through_ns, sequence=excluded.sequence, dropped=excluded.dropped
		WHERE usage_runs.sequence < excluded.sequence`,
		batch.run[:], batch.start.UnixNano(), batch.through.UnixNano(), batch.seq, batch.dropped, batch.restoreTracking)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	before := now.Add(-storeRetention)
	if _, err := tx.Exec("INSERT OR IGNORE INTO routing_runs(run,started_ns,outcomes) VALUES(?,?,?)", batch.run[:], batch.start.UnixNano(), batch.outcomes); err != nil {
		return err
	}
	expireVisits := now.Add(-time.Hour).UnixNano()
	if !batch.resumedAt.IsZero() {
		expireVisits = max(expireVisits, batch.resumedAt.UnixNano()-1)
	}
	for _, q := range []struct {
		sql    string
		cutoff int64
	}{
		{"DELETE FROM usage_seen WHERE expires <= ?", now.Unix()},
		{"DELETE FROM routing_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM refusal_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM retry_blocks WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM retry_workers WHERE ended < ?", before.Unix()},
		{"DELETE FROM usage_visits WHERE started_ns <= ?", expireVisits},
		{"DELETE FROM usage_runs WHERE through_ns < ?", before.UnixNano()},
		{"DELETE FROM usage_5m WHERE bucket < ?", historyBucket(before)},
		{expireProjectIssues, historyBucket(before)},
		{"DELETE FROM project_usage_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM usage_timing_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM cache_health_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM cache_context_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM cache_resumptions_5m WHERE bucket < ?", historyBucket(before)},
		{"DELETE FROM binding_restores_5m WHERE bucket < ?", historyBucket(before)},
	} {
		if _, err := tx.Exec(q.sql, q.cutoff); err != nil {
			return err
		}
	}
	for key, count := range batch.restores {
		if key.bucket < historyBucket(before) {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO binding_restores_5m(bucket, account, restored)
			VALUES (?, ?, ?) ON CONFLICT(bucket, account) DO UPDATE SET restored=restored+excluded.restored`,
			key.bucket, key.account, count); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM routing_runs WHERE run NOT IN (SELECT run FROM usage_runs)"); err != nil {
		return err
	}
	for key, n := range batch.routing {
		if key.bucket >= historyBucket(before) && n != 0 {
			if n < 0 {
				if err := reclassifyPacingHint(tx, key, -n); err != nil {
					return err
				}
				continue
			}
			if err := writeRoute(tx, key, n); err != nil {
				return err
			}
		}
	}
	if err := batch.writeRetries(tx, before); err != nil {
		return err
	}
	if s.resumes.run != batch.run {
		s.resumes = resumeCache{run: batch.run}
	}
	if len(batch.deltas) > 0 {
		if err := writeUsage(tx, batch, now, &s.resumes); err != nil {
			// A failed transaction cannot be the basis for future comparisons.
			clear(s.resumes.visits)
			return err
		}
	}
	s.resumes.prune(now)
	if err := tx.Commit(); err != nil {
		clear(s.resumes.visits)
		return err
	}
	return nil
}

func writeUsage(tx *sql.Tx, batch *usageBatch, now time.Time, resumes *resumeCache) error {
	seen, err := tx.Prepare("INSERT INTO usage_seen(digest,expires) VALUES (?,?) ON CONFLICT(digest) DO NOTHING")
	if err != nil {
		return err
	}
	defer seen.Close()
	models := make(map[usageKey]map[string]bool)
	groups := make(map[usageKey]*usageGroup)
	projects := make(map[projectKey]usageTotals)
	var duplicates, missing int64
	expiry := now.Add(time.Hour).Unix()
	for _, d := range batch.deltas {
		if d.key.bucket < historyBucket(now.Add(-storeRetention)) {
			continue
		}
		if d.digest == [32]byte{} {
			missing++
		} else {
			result, err := seen.Exec(d.digest[:], expiry)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				duplicates++
				continue
			}
		}
		k := d.key
		account := k
		account.model = ""
		names := models[account]
		if names == nil {
			names, err = loadModels(tx, k)
			if err != nil {
				return err
			}
			models[account] = names
		}
		if !names[k.model] && len(names) >= maxUsageModels {
			k.model = otherModels
		} else if k.model != otherModels {
			names[k.model] = true
		}
		d.event.Totals.classifyUsage(k.provider)
		if err := writeVisit(tx, k, &d.event, now); err != nil {
			return err
		}
		if err := writeAttemptEvents(tx, k, d.event); err != nil {
			return err
		}
		g := groups[k]
		if g == nil {
			g = &usageGroup{bins: make(map[int]*timingCounts)}
			groups[k] = g
		}
		if k.provider == "claude" {
			var p projectRegistration
			if d.event.projectDir == batch.projectDir {
				p = batch.projects[d.event.projectRoot]
			}
			if p.ID != "" {
				key := projectKey{k, p}
				t := projects[key]
				t.add(d.event.Totals)
				projects[key] = t
			}
			if d.event.ErrorClass == "policy_refusal" {
				if err := writeRefusal(tx, k, p, d.event.completedAt); err != nil {
					return err
				}
			}
			g.recordCacheHealth(d.event)
			g.recordResume(resumes, k, d.event, batch.resumedAt, now)
		}
		g.record(d.event)
	}
	if _, err := tx.Exec("UPDATE usage_runs SET duplicates=duplicates+?, missing_ids=missing_ids+? WHERE run=?", duplicates, missing, batch.run[:]); err != nil {
		return err
	}
	totals, err := tx.Prepare(addUsageSQL)
	if err != nil {
		return err
	}
	defer totals.Close()
	timing, err := tx.Prepare(`INSERT INTO usage_timing_5m(bucket,provider,account,model,bin,ttft,latency)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(bucket,provider,account,model,bin) DO UPDATE SET
		ttft=ttft+excluded.ttft, latency=latency+excluded.latency`)
	if err != nil {
		return err
	}
	defer timing.Close()
	for k, g := range groups {
		if err := g.saveResumes(tx, k); err != nil {
			return err
		}
		if err := g.saveCacheHealth(tx, k); err != nil {
			return err
		}
		if err := g.save(totals, k.bucket, k.provider, k.account, k.model); err != nil {
			return err
		}
		for bin, c := range g.bins {
			if _, err := timing.Exec(k.bucket, k.provider, k.account, k.model, bin, c.ttft, c.latency); err != nil {
				return err
			}
		}
	}
	return saveProjectTotals(tx, projects)
}
