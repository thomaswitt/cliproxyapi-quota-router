package main

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const storeRetention = 90 * 24 * time.Hour

type quotaPoint struct {
	Account, Window string
	At, Reset       time.Time
	Used            float64
}

type historyStore struct {
	db      *sql.DB
	resumes resumeCache
}

// Pre-create the database privately so SQLite's WAL and shared memory inherit
// its permissions. Never change the permissions of an existing configured file.
func createHistoryFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		return file.Close()
	}
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

// Readers never create a database or apply migrations, even while the
// background writer is paused. Both modes require a private, regular file.
func historyDatabase(path string, readOnly bool) (*sql.DB, error) {
	if readOnly && path == "" {
		return nil, nil
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	options := "mode=ro&_query_only=1&_busy_timeout=500"
	if !readOnly {
		if err := createHistoryFile(path); err != nil {
			return nil, err
		}
		options = "mode=rw&_busy_timeout=1000&_journal_mode=WAL"
	}
	info, err := os.Lstat(path)
	if readOnly && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("history database must be a private regular file")
	}
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: options}
	return sql.Open("sqlite3", uri.String())
}

func openHistory(path string) (*historyStore, error) {
	db, err := historyDatabase(path, false)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := initHistorySchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &historyStore{db: db}, nil
}

func initHistorySchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS quota_history (
		bucket INTEGER NOT NULL,
		account TEXT NOT NULL CHECK(account <> ''),
		window TEXT NOT NULL CHECK(window IN ('five_hour','weekly')),
		reset_ns INTEGER NOT NULL,
		observed_ns INTEGER NOT NULL CHECK(observed_ns < reset_ns),
		used REAL NOT NULL CHECK(used BETWEEN 0 AND 100),
		PRIMARY KEY(bucket, account, window, reset_ns)
	) WITHOUT ROWID;` + usageSchema + projectSchema + bindingSchema + routingSchema + visitSchema + quotaStateSchema + forecastSchema)
	if err != nil {
		return err
	}
	if err := migrateUsage(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(pacingSchema + retrySchema); err != nil {
		return err
	}
	var hasGapEnd bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('pool_forecasts') WHERE name='gap_end')").Scan(&hasGapEnd); err != nil {
		return err
	}
	if !hasGapEnd {
		if _, err := tx.Exec("ALTER TABLE pool_forecasts ADD COLUMN gap_end INTEGER"); err != nil {
			return err
		}
	}
	for name, definition := range map[string]string{"restored_ns": "INTEGER", "native": "TEXT"} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name=?)", name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE session_bindings ADD COLUMN " + name + " " + definition); err != nil {
				return err
			}
		}
	}
	// Import the confirmations still present at the first upgrade, once.
	// Subsequent completions are counted in usage batches, even after expiry.
	var hasTracking bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='restore_tracking')").Scan(&hasTracking); err != nil {
		return err
	}
	if !hasTracking {
		if _, err := tx.Exec(`ALTER TABLE usage_runs ADD COLUMN restore_tracking INTEGER NOT NULL DEFAULT 0;
			CREATE TABLE IF NOT EXISTS binding_restores_5m (
				bucket INTEGER NOT NULL, account TEXT NOT NULL, restored INTEGER NOT NULL,
				PRIMARY KEY(bucket, account)
			) WITHOUT ROWID;`); err != nil {
			return err
		}
		now := time.Now()
		if _, err := tx.Exec(`INSERT INTO binding_restores_5m(bucket,account,restored)
			SELECT restored_ns/300000000000,account,count(*) FROM session_bindings
			WHERE account<>'' AND restored_ns BETWEEN ? AND observed_ns AND observed_ns <= ?
			GROUP BY 1,2 ON CONFLICT(bucket, account) DO NOTHING`, now.Add(-storeRetention).UnixNano(), now.UnixNano()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// The bucket bounds storage and indexes time ranges. Keep both sides of a
// reset in one bucket, and never replace the observation time with flush time.
func historyBucket(at time.Time) int64 {
	return at.Unix() / 300
}

func (s *historyStore) save(points []quotaPoint, now time.Time) error {
	return s.saveSnapshot(points, nil, now)
}

func (s *historyStore) saveSnapshot(points []quotaPoint, states map[stateKey]quotaState, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveQuotaStates(tx, states, now); err != nil {
		return err
	}
	before := now.Add(-storeRetention)
	for _, table := range []string{"pacing_5m", "worker_pacing_5m"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE bucket < ?", historyBucket(before)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM pacing_gap_ends WHERE observed_at < ?", before.Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM quota_history WHERE bucket <= ? AND observed_ns < ?", historyBucket(before), before.UnixNano()); err != nil {
		return err
	}
	insert, err := tx.Prepare(`INSERT INTO quota_history (bucket, account, window, reset_ns, observed_ns, used)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket, account, window, reset_ns)
		DO UPDATE SET observed_ns = excluded.observed_ns, used = excluded.used
		WHERE (excluded.observed_ns, excluded.used) > (observed_ns, used)`)
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, p := range points {
		if p.At.Before(before) || p.At.After(now) {
			continue
		}
		if _, err := insert.Exec(historyBucket(p.At), p.Account, p.Window, p.Reset.UnixNano(), p.At.UnixNano(), p.Used); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *historyStore) load(since time.Time) ([]quotaPoint, error) {
	rows, err := s.db.Query(`SELECT account, window, observed_ns, reset_ns, used FROM quota_history
		WHERE bucket >= ? AND observed_ns >= ? ORDER BY bucket, observed_ns`, historyBucket(since), since.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var points []quotaPoint
	for rows.Next() {
		var p quotaPoint
		var at, reset int64
		if err := rows.Scan(&p.Account, &p.Window, &at, &reset, &p.Used); err != nil {
			return nil, err
		}
		p.At, p.Reset = time.Unix(0, at).UTC(), time.Unix(0, reset).UTC()
		points = append(points, p)
	}
	return points, rows.Err()
}

func (s *historyStore) close() error {
	s.resumes = resumeCache{}
	return s.db.Close()
}
