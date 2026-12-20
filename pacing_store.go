package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"
)

const pacingSchema = `
CREATE TABLE IF NOT EXISTS pacing_5m (
 bucket INTEGER NOT NULL, model TEXT NOT NULL, action TEXT NOT NULL, reason TEXT NOT NULL,
 quality TEXT NOT NULL, checks INTEGER NOT NULL, observed_at INTEGER NOT NULL,
 gap_at INTEGER NOT NULL, retry_at INTEGER NOT NULL, reduce_until INTEGER NOT NULL,
 factor REAL, baseline REAL NOT NULL, rate REAL NOT NULL,
 PRIMARY KEY(bucket,model,action,reason,quality)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS pacing_gap_ends (
 observed_at INTEGER NOT NULL, model TEXT NOT NULL, gap_end INTEGER NOT NULL,
 PRIMARY KEY(observed_at,model)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS worker_pacing_5m (
 bucket INTEGER NOT NULL, model TEXT NOT NULL, queue TEXT NOT NULL, mode TEXT NOT NULL,
 observed_at INTEGER NOT NULL, deferred INTEGER NOT NULL, would_defer INTEGER NOT NULL,
 started INTEGER NOT NULL, completed INTEGER NOT NULL, quota_aborted INTEGER NOT NULL,
 other_aborted INTEGER NOT NULL, waits TEXT NOT NULL,
 PRIMARY KEY(bucket,model,queue,mode)
) WITHOUT ROWID;`

type workerGroup struct {
	Model string `json:"model"`
	Queue string `json:"queue"`
	Mode  string `json:"mode"`
}

func (g workerGroup) valid() bool {
	return pacingModel(g.Model) && (g.Queue == "issues" || g.Queue == "bugs" || g.Queue == "epic") &&
		(g.Mode == "observe" || g.Mode == "active")
}

type workerStatus struct {
	workerGroup
	Observed  int64 `json:"observed_at"`
	Expires   int64 `json:"expires_at"`
	Waiting   int   `json:"waiting"`
	Open      int   `json:"open"`
	NextCheck int64 `json:"next_check"`
}

type workerTotals struct {
	Deferred     int `json:"deferred"`
	WouldDefer   int `json:"would_defer"`
	Started      int `json:"started"`
	Completed    int `json:"completed"`
	QuotaAborted int `json:"quota_aborted"`
	OtherAborted int `json:"other_aborted"`
}

type workerBucket struct {
	workerGroup
	workerTotals
	At    int64 `json:"at"`
	Waits []int `json:"wait_seconds"`
}

type workerFeedback struct {
	digest  [32]byte
	Version int `json:"version"`
	workerStatus
	Buckets  []workerBucket `json:"buckets"`
	Finished []workerEnding `json:"finished"`
}

const maxFeedbackBytes = 512 << 10

func privatePacingFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0)
}

var errPacingFile = errors.New("invalid worker pacing file")

func readWorkerFeedback(path string, now int64) (*workerFeedback, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !privatePacingFile(info) || info.Size() > maxFeedbackBytes {
		return nil, errPacingFile
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if current, err := file.Stat(); err != nil || !os.SameFile(info, current) {
		return nil, errPacingFile
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxFeedbackBytes+1))
	var f workerFeedback
	if err != nil || len(raw) > maxFeedbackBytes || json.Unmarshal(raw, &f) != nil || f.Version != 1 || !f.valid() ||
		f.Observed > now || f.Expires <= f.Observed || f.Expires > f.Observed+90 ||
		min(f.Waiting, f.Open) < 0 || max(f.Waiting, f.Open) > 100000 || len(f.Buckets) > 1024 ||
		f.Waiting > 0 && (f.Mode != "active" || f.NextCheck <= 0 || f.NextCheck > f.Observed+7*86400) {
		return nil, errPacingFile
	}
	if f.Observed < now-86400 {
		return nil, nil
	}
	if len(f.Finished) > 512 {
		return nil, errPacingFile
	}
	for _, end := range f.Finished {
		if !end.valid(f.Observed) {
			return nil, errPacingFile
		}
	}
	for _, b := range f.Buckets {
		if !b.valid() || b.At%300 != 0 || b.At < f.Observed-86400-300 || b.At > f.Observed ||
			min(b.Deferred, b.WouldDefer, b.Started, b.Completed, b.QuotaAborted, b.OtherAborted) < 0 ||
			max(b.Deferred, b.WouldDefer, b.Started, b.Completed, b.QuotaAborted, b.OtherAborted) > 100000 ||
			len(b.Waits) > b.Started {
			return nil, errPacingFile
		}
		for _, s := range b.Waits {
			if s < 0 || s > 90*86400 {
				return nil, errPacingFile
			}
		}
	}
	f.digest = sha256.Sum256(raw)
	return &f, nil
}

func publishPacing(path string, snapshot pacingSnapshot) (os.FileInfo, error) {
	if info, err := os.Lstat(path); err == nil {
		if !privatePacingFile(info) || info.Size() > 65536 {
			return nil, errPacingFile
		}
		// A custom history directory can contain unrelated private files.
		var prior pacingSnapshot
		if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &prior) != nil ||
			prior.Version != 1 || prior.Models == nil || prior.Observed > snapshot.Observed {
			return nil, errPacingFile
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errPacingFile
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".pacing-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(snapshot)
	info, statErr := tmp.Stat()
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return nil, err
	}
	if statErr != nil {
		return nil, statErr
	}
	return info, os.Rename(tmp.Name(), path)
}

// One owner per history writer. Remove only our own snapshot when a reload,
// opt-out or history pause races another writer. No disk access under r.mu.
type pacingWriter struct {
	path, feedback string
	published      os.FileInfo
	trends         map[string]*pacingTrend
	next           time.Time
	since          time.Time
	imported       [32]byte
}

func newPacingWriter(dbPath string) *pacingWriter {
	prefix := filepath.Join(filepath.Dir(dbPath), "pacing")
	if filepath.Base(dbPath) != "history.db" {
		prefix = dbPath + ".pacing"
	}
	return &pacingWriter{path: prefix + ".json", feedback: prefix + "-workers.json", trends: make(map[string]*pacingTrend)}
}

func (w *pacingWriter) clear() {
	if w.published != nil {
		if fi, err := os.Lstat(w.path); err == nil && os.SameFile(fi, w.published) {
			_ = os.Remove(w.path)
		}
		w.published = nil
	}
	clear(w.trends)
	w.next = time.Time{}
	w.imported = [32]byte{}
}

func (w *pacingWriter) sample(r *router, s *historyStore, now time.Time) {
	r.mu.RLock()
	enabled := r.config.saveBindings() && r.config.PacingObserve
	maxRetry := r.config.maxRetryAfterSeconds()
	resumed := r.pacing.since
	if resumed.Before(r.trends.resumedAt) {
		resumed = r.trends.resumedAt
	}
	r.mu.RUnlock()
	if !resumed.Equal(w.since) {
		w.clear()
		w.since = resumed
	}
	if !enabled {
		w.clear()
		return
	}
	if now.Before(w.next) {
		return
	}
	w.next = now.Add(pacingPeriod - time.Second)
	snapshot := r.pacingSnapshot(now, w.trends)
	snapshot.HintsEnabled = maxRetry > 0
	snapshot.MaxRetryAfterSeconds = maxRetry
	feedback, readErr := readWorkerFeedback(w.feedback, now.Unix())
	var current *workerStatus
	if feedback != nil {
		if feedback.Expires > now.Unix() && feedback.Observed >= resumed.Unix() {
			status := feedback.workerStatus
			current = &status
		}
		if feedback.digest == w.imported {
			feedback = nil
		}
	}
	saveErr := s.savePacing(snapshot, feedback, resumed)
	if saveErr == nil && feedback != nil {
		w.imported = feedback.digest
	}
	var writeErr error
	if saveErr == nil && len(snapshot.Models) > 0 {
		var info os.FileInfo
		info, writeErr = publishPacing(w.path, snapshot)
		if writeErr == nil {
			w.published = info
		}
	} else {
		w.clear()
	}
	r.mu.Lock()
	if r.config.PacingObserve && r.config.saveBindings() && !r.pacing.since.After(resumed) {
		r.pacing.worker = current
		r.pacing.failed = writeErr != nil || readErr != nil || saveErr != nil
	}
	r.mu.Unlock()
}

// The proxy counts decision checks. Worker buckets are cumulative snapshots
// from the launcher. Re-reading one must never add another launch or wait.
func (s *historyStore) savePacing(snapshot pacingSnapshot, f *workerFeedback, resumed time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for model, d := range snapshot.Models {
		result, err := tx.Exec(`INSERT INTO pacing_5m
			(bucket,model,action,reason,quality,checks,observed_at,gap_at,retry_at,reduce_until,factor,baseline,rate)
			VALUES(?,?,?,?,?,1,?,?,?,?,?,?,?)
			ON CONFLICT(bucket,model,action,reason,quality) DO UPDATE SET
			checks=checks+1,observed_at=excluded.observed_at,gap_at=excluded.gap_at,
			retry_at=excluded.retry_at,reduce_until=excluded.reduce_until,factor=excluded.factor,
			baseline=excluded.baseline,rate=excluded.rate WHERE observed_at<excluded.observed_at`,
			snapshot.Observed/300, model, d.Action, d.Reason, d.Quality, snapshot.Observed, d.GapAt, d.RetryAt,
			d.ReduceUntil, d.GapFreeFactor, d.Baseline, d.Rate)
		if err != nil {
			return err
		}
		// Older plugin versions insert pacing_5m by position. Keep the forecast
		// end separate and never attach a replay's end to an older observation.
		if d.GapAt <= 0 || d.gapEnd <= d.GapAt {
			continue
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			continue
		}
		if _, err = tx.Exec(`INSERT OR IGNORE INTO pacing_gap_ends(observed_at,model,gap_end)
			VALUES(?,?,?)`, snapshot.Observed, model, d.gapEnd); err != nil {
			return err
		}
	}
	// A later check can supersede an earlier observation in the same bucket.
	// Limit cleanup to that bucket, preserving other reasons and models.
	if _, err = tx.Exec(`DELETE FROM pacing_gap_ends AS e WHERE observed_at>=?1*300 AND observed_at<(?1+1)*300
		AND NOT EXISTS (SELECT 1 FROM pacing_5m AS p WHERE p.bucket=?1 AND p.model=e.model AND p.observed_at=e.observed_at)`,
		snapshot.Observed/300); err != nil {
		return err
	}
	if f != nil {
		if err := writeWorkerEndings(tx, f.Finished); err != nil {
			return err
		}
		for _, b := range f.Buckets {
			if time.Unix(b.At, 0).Before(resumed) {
				continue
			}
			waits, _ := json.Marshal(b.Waits)
			if _, err = tx.Exec(`INSERT INTO worker_pacing_5m VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(bucket,model,queue,mode) DO UPDATE SET observed_at=excluded.observed_at,
				deferred=excluded.deferred,would_defer=excluded.would_defer,started=excluded.started,
				completed=excluded.completed,quota_aborted=excluded.quota_aborted,
				other_aborted=excluded.other_aborted,waits=excluded.waits WHERE observed_at<=excluded.observed_at`,
				b.At/300, b.Model, b.Queue, b.Mode, f.Observed, b.Deferred, b.WouldDefer, b.Started, b.Completed, b.QuotaAborted, b.OtherAborted, string(waits)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

type pacingChecks struct {
	Model     string `json:"model"`
	Total     int    `json:"total"`
	Uncertain int    `json:"uncertain"`
	Reduce    int    `json:"reduce"`
	Hold      int    `json:"hold"`
}

type workerSummary struct {
	workerGroup
	workerTotals
	Delayed     int      `json:"delayed"`
	WaitSeconds int64    `json:"wait_seconds"`
	Median      *float64 `json:"median_seconds,omitempty"`
	P95         *int     `json:"p95_seconds,omitempty"`
}

type pacingReport struct {
	Warnings []warningScore  `json:"warnings,omitempty"`
	Retries  []retrySummary  `json:"retries,omitempty"`
	Endings  []endingSummary `json:"endings,omitempty"`
	Current  *workerStatus   `json:"current,omitempty"`
	Checks   []pacingChecks  `json:"checks,omitempty"`
	Workers  []workerSummary `json:"workers,omitempty"`
}

func (p *pacingReport) readPacing(ctx context.Context, tx *sql.Tx, q statisticsQuery) error {
	if q.Account != "" || q.Provider != "" && q.Provider != "claude" {
		return nil
	}
	var available bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='pacing_5m')").Scan(&available); err != nil || !available {
		return err
	}
	args := []any{q.Edges[0] / 300, q.Edges[len(q.Edges)-1] / 300, q.Model}
	if err := p.readRetries(ctx, tx, args); err != nil {
		return err
	}
	if err := p.readWarnings(ctx, tx, q); err != nil {
		return err
	}
	const where = " WHERE bucket>=?1 AND bucket<?2 AND (?3='' OR model=?3)"
	rows, err := tx.QueryContext(ctx, `SELECT model,sum(checks),sum(checks*(quality='unknown')),
		sum(checks*(action='reduce')),sum(checks*(action='hold')) FROM pacing_5m`+where+" GROUP BY model ORDER BY model", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c pacingChecks
		if err := rows.Scan(&c.Model, &c.Total, &c.Uncertain, &c.Reduce, &c.Hold); err != nil {
			return err
		}
		p.Checks = append(p.Checks, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	bins, err := tx.QueryContext(ctx, `SELECT model,queue,mode,deferred,would_defer,started,completed,
		quota_aborted,other_aborted,waits FROM worker_pacing_5m`+where+" ORDER BY model,queue,mode,bucket", args...)
	if err != nil {
		return err
	}
	defer bins.Close()
	var waits []int
	finish := func() {
		if len(waits) == 0 {
			return
		}
		row := &p.Workers[len(p.Workers)-1]
		slices.Sort(waits)
		n := len(waits)
		row.Delayed = n
		median := float64(waits[(n-1)/2]+waits[n/2]) / 2
		row.Median = &median
		if n >= 20 {
			p95 := waits[(95*n-1)/100]
			row.P95 = &p95
		}
		waits = nil
	}
	for bins.Next() {
		var b workerBucket
		var raw string
		if err := bins.Scan(&b.Model, &b.Queue, &b.Mode, &b.Deferred, &b.WouldDefer, &b.Started, &b.Completed, &b.QuotaAborted, &b.OtherAborted, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &b.Waits); err != nil {
			return err
		}
		if len(p.Workers) == 0 || p.Workers[len(p.Workers)-1].workerGroup != b.workerGroup {
			finish()
			p.Workers = append(p.Workers, workerSummary{workerGroup: b.workerGroup})
		}
		s := &p.Workers[len(p.Workers)-1]
		s.Deferred += b.Deferred
		s.WouldDefer += b.WouldDefer
		s.Started += b.Started
		s.Completed += b.Completed
		s.QuotaAborted += b.QuotaAborted
		s.OtherAborted += b.OtherAborted
		for _, v := range b.Waits {
			s.WaitSeconds += int64(v)
		}
		waits = append(waits, b.Waits...)
	}
	finish()
	return bins.Err()
}
