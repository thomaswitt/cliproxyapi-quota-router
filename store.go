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

type historyStore struct{ db *sql.DB }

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
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("history database must be a private regular file")
	}
	return nil
}

func openHistory(path string) (*historyStore, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := createHistoryFile(path); err != nil {
		return nil, err
	}
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_busy_timeout=1000&_journal_mode=WAL"}
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS quota_history (
		bucket INTEGER NOT NULL,
		account TEXT NOT NULL CHECK(account <> ''),
		window TEXT NOT NULL CHECK(window IN ('five_hour','weekly')),
		reset_ns INTEGER NOT NULL,
		observed_ns INTEGER NOT NULL CHECK(observed_ns < reset_ns),
		used REAL NOT NULL CHECK(used BETWEEN 0 AND 100),
		PRIMARY KEY(bucket, account, window, reset_ns)
	) WITHOUT ROWID`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &historyStore{db}, nil
}

// The bucket bounds storage and indexes time ranges. Keep both sides of a
// reset in one bucket, and never replace the observation time with flush time.
func historyBucket(at time.Time) int64 {
	return at.Unix() / 300
}

func (s *historyStore) save(points []quotaPoint, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before := now.Add(-storeRetention)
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

func (s *historyStore) close() error { return s.db.Close() }
