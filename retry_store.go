package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"slices"
	"time"
)

// Only a terminal 429 creates a row. A successful response for an unrelated
// request leaves no trace in this table. Keep the date filter on the 429.
const retrySchema = `
CREATE TABLE IF NOT EXISTS retry_blocks (
 bucket INTEGER NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL, job BLOB NOT NULL,
 worker BLOB, responses INTEGER NOT NULL, first_ns INTEGER NOT NULL, last_ns INTEGER NOT NULL,
 hint INTEGER NOT NULL, success_ns INTEGER, result TEXT NOT NULL,
 PRIMARY KEY(bucket,model,kind,job)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS retry_waiting ON retry_blocks(job,model,kind,last_ns) WHERE success_ns IS NULL;
CREATE TABLE IF NOT EXISTS retry_workers (
 worker BLOB PRIMARY KEY, ended INTEGER NOT NULL, result TEXT NOT NULL
) WITHOUT ROWID;`

type workerEnding struct {
	Worker string `json:"worker"`
	At     int64  `json:"at"`
	Result string `json:"result"`
}

func (e workerEnding) valid(now int64) bool {
	return projectID.MatchString(e.Worker) && e.At <= now && e.At >= now-86400 &&
		(e.Result == "completed" || e.Result == "quota_aborted" || e.Result == "other_aborted")
}

// Feedback is an absolute 24-hour snapshot and can arrive before the last
// usage flush. Keep a single result even across process restarts.
func writeWorkerEndings(tx *sql.Tx, ends []workerEnding) error {
	for _, e := range ends {
		key, err := hex.DecodeString(e.Worker)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT OR IGNORE INTO retry_workers(worker,ended,result) VALUES(?,?,?)", key, e.At, e.Result); err != nil {
			return err
		}
	}
	return nil
}

func (b *usageBatch) writeRetries(tx *sql.Tx, before time.Time) error {
	if len(b.retries) == 0 {
		return nil
	}
	// Exclude parallel work that was already running when the error arrived.
	// The matching window follows the documented six-hour watchdog budget.
	// Late inventory resolution walks a map, not the original event sequence.
	slices.SortStableFunc(b.retries, func(a, b retryEvent) int { return a.at.Compare(b.at) })
	next, err := tx.Prepare(`UPDATE retry_blocks SET
  success_ns=CASE WHEN ?1='succeeded' THEN ?2 END, result=?1
  WHERE job=?3 AND model=?4 AND kind=?5 AND success_ns IS NULL AND last_ns>=?6 AND first_ns<?7`)
	if err != nil {
		return err
	}
	defer next.Close()
	for _, e := range b.retries {
		if e.at.Before(before) {
			continue
		}
		if e.kind == "worker" {
			p := b.projects[e.root]
			if p.Group == "" || p.Issue == 0 {
				e.kind = "unknown"
			}
		}
		if e.kind == "unknown" || e.key == [32]byte{} {
			if e.status != "429" {
				continue
			}
			e.kind, e.key, e.worker = "unknown", [32]byte{}, [32]byte{}
		}
		if e.status != "429" {
			if e.started.IsZero() || e.started.After(e.at) {
				continue
			}
			if _, err = next.Exec(e.status, e.at.UnixNano(), e.key[:], e.model, e.kind, e.started.Add(-6*time.Hour).UnixNano(), e.started.UnixNano()); err != nil {
				return err
			}
			continue
		}
		var worker []byte
		if e.worker != [32]byte{} {
			worker = e.worker[:]
		}
		_, err = tx.Exec(`INSERT INTO retry_blocks(bucket,model,kind,job,worker,responses,first_ns,last_ns,hint,result)
   VALUES(?,?,?,?,?,1,?,?,?,'unknown') ON CONFLICT(bucket,model,kind,job) DO UPDATE SET
   responses=responses+1, first_ns=min(first_ns,excluded.first_ns), last_ns=max(last_ns,excluded.last_ns),
   hint=CASE WHEN hint=0 THEN excluded.hint ELSE hint END,
   result=CASE WHEN success_ns IS NULL THEN 'unknown' ELSE result END`,
			historyBucket(e.at), e.model, e.kind, e.key[:], worker, e.at.UnixNano(), e.at.UnixNano(), e.wait)
		if err != nil {
			return err
		}
	}
	return nil
}

type retrySummary struct {
	Model      string   `json:"model"`
	Kind       string   `json:"kind"`
	Responses  int64    `json:"responses"`
	Jobs       int      `json:"jobs"`
	Resumed    int      `json:"resumed"`
	Failed     int      `json:"failed"`
	Canceled   int      `json:"canceled"`
	WithHint   int      `json:"with_hint"`
	MedianHint *float64 `json:"median_hint_seconds,omitempty"`
	MedianWait *float64 `json:"median_wait_seconds,omitempty"`
}

type endingSummary struct {
	Model        string `json:"model"`
	Completed    int    `json:"completed"`
	QuotaAborted int    `json:"quota_aborted"`
	OtherAborted int    `json:"other_aborted"`
}

func medianSeconds(values []float64) *float64 {
	n := len(values)
	if n == 0 {
		return nil
	}
	slices.Sort(values)
	m := (values[(n-1)/2] + values[n/2]) / 2
	return &m
}

func (p *pacingReport) readRetries(ctx context.Context, tx *sql.Tx, args []any) error {
	var ready bool
	if err := tx.QueryRowContext(ctx, "SELECT count(*)=2 FROM sqlite_schema WHERE name IN ('retry_blocks','retry_workers')").Scan(&ready); err != nil || !ready {
		return err
	}
	// A repeated rejection crossing a five-minute or calendar boundary is
	// still one affected job. Only aggregate values leave the database.
	const where = ` WHERE bucket>=?1 AND bucket<?2 AND (?3='' OR model=?3)`
	rows, err := tx.QueryContext(ctx, `SELECT model,kind,sum(responses),min(first_ns),min(success_ns),
  min(first_hint),min(latest_result) FROM (
   SELECT *,first_value(hint) OVER (PARTITION BY model,kind,job ORDER BY hint=0,first_ns) AS first_hint,
     first_value(result) OVER (PARTITION BY model,kind,job ORDER BY last_ns DESC) AS latest_result
   FROM retry_blocks`+where+`) GROUP BY model,kind,job ORDER BY model,kind`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var group *retrySummary
	var hints, waits []float64
	finish := func() {
		if group != nil {
			group.MedianHint, group.MedianWait = medianSeconds(hints), medianSeconds(waits)
		}
		hints, waits = nil, nil
	}
	for rows.Next() {
		var model, kind, result string
		var responses, first int64
		var hint float64
		var success sql.NullInt64
		if err := rows.Scan(&model, &kind, &responses, &first, &success, &hint, &result); err != nil {
			return err
		}
		if group == nil || group.Model != model || group.Kind != kind {
			finish()
			p.Retries = append(p.Retries, retrySummary{Model: model, Kind: kind})
			group = &p.Retries[len(p.Retries)-1]
		}
		group.Responses += responses
		if kind == "unknown" {
			continue
		}
		group.Jobs++
		if hint > 0 {
			group.WithHint++
			hints = append(hints, hint)
		}
		switch {
		case success.Valid:
			group.Resumed++
			waits = append(waits, float64(success.Int64-first)/float64(time.Second))
		case result == "failed":
			group.Failed++
		case result == "canceled":
			group.Canceled++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	ends, err := tx.QueryContext(ctx, `SELECT model,sum(result='completed'),sum(result='quota_aborted'),sum(result='other_aborted')
  FROM (SELECT model,worker,min(first_ns) AS first FROM retry_blocks`+where+` AND worker IS NOT NULL GROUP BY model,worker)
  JOIN retry_workers USING(worker) WHERE ended>=first/1000000000 GROUP BY model ORDER BY model`, args...)
	if err != nil {
		return err
	}
	defer ends.Close()
	for ends.Next() {
		var e endingSummary
		if err := ends.Scan(&e.Model, &e.Completed, &e.QuotaAborted, &e.OtherAborted); err != nil {
			return err
		}
		p.Endings = append(p.Endings, e)
	}
	return ends.Err()
}
