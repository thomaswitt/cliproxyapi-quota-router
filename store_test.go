package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func testHistoryStore(t *testing.T, path string) *historyStore {
	t.Helper()
	store, err := openHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestHistoryStoreReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private #1", "quota 100%.db")
	s := testHistoryStore(t, path)
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	before := quotaPoint{"a", "weekly", start.Add(time.Minute + 7), start.Add(2 * time.Minute), 98}
	after := quotaPoint{"a", "weekly", start.Add(3 * time.Minute), start.Add(7 * 24 * time.Hour), 0}
	short := quotaPoint{"a", "five_hour", start.Add(4 * time.Minute), start.Add(time.Hour), 25.5}
	other := quotaPoint{"b", "weekly", start.Add(4*time.Minute + 10), after.Reset, 30}
	later := quotaPoint{"a", "weekly", start.Add(25 * time.Minute), after.Reset, 2}
	older, lower := before, before
	older.At, older.Used, lower.Used = start, 100, 97
	if err := s.save([]quotaPoint{short, lower, after, before, other, later}, later.At); err != nil {
		t.Fatal(err)
	}
	// A retiring instance may flush old observations after the new one starts.
	retiring := testHistoryStore(t, path)
	if err := retiring.save([]quotaPoint{older, lower}, later.At); err != nil {
		t.Fatal(err)
	}
	if err := retiring.close(); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}

	s = testHistoryStore(t, path)
	got, err := s.load(start)
	if err != nil || !slices.Equal(got, []quotaPoint{before, after, short, other, later}) {
		t.Fatalf("reloaded observations: %+v, %v", got, err)
	}
	got, err = s.load(short.At.Add(time.Nanosecond))
	if err != nil || !slices.Equal(got, []quotaPoint{other, later}) {
		t.Fatalf("filtered observations: %+v, %v", got, err)
	}
}

func TestHistoryStoreRetentionAndRollback(t *testing.T) {
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	now := time.Date(2026, 12, 15, 10, 2, 0, 0, time.UTC)
	edge := now.Add(-90 * 24 * time.Hour)
	expired := quotaPoint{"a", "weekly", edge.Add(-time.Nanosecond), edge.Add(time.Hour), 10}
	keep := quotaPoint{"b", "weekly", edge, edge.Add(time.Hour), 10}
	future := quotaPoint{"a", "weekly", now.Add(time.Second), now.Add(time.Hour), 40}
	if err := s.save([]quotaPoint{expired, keep, future}, edge); err != nil {
		t.Fatal(err)
	}
	invalid := keep
	invalid.Used = 101
	if err := s.save([]quotaPoint{invalid}, now); err == nil {
		t.Fatal("invalid usage accepted")
	}
	got, err := s.load(expired.At)
	if err != nil || !slices.Equal(got, []quotaPoint{expired, keep}) {
		t.Fatalf("pruning wasn't rolled back: %+v, %v", got, err)
	}
	if err := s.save(nil, now); err != nil {
		t.Fatal(err)
	}
	if err := s.save([]quotaPoint{expired}, now); err != nil {
		t.Fatal(err)
	}
	got, err = s.load(expired.At)
	if err != nil || !slices.Equal(got, []quotaPoint{keep}) {
		t.Fatalf("after pruning and stale replay: %+v, %v", got, err)
	}
}

func TestHistoryStorePrivateWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.db")
	s := testHistoryStore(t, path)
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %q, %v", mode, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for _, name := range []string{filepath.Dir(path), path, path + "-wal", path + "-shm"} {
		if info, err := os.Stat(name); err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("missing or non-private path %s: %v, %v", name, info, err)
		}
	}
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if alias, err := openHistory(link); err == nil {
		alias.close()
		t.Fatal("unexpectedly followed a symlink")
	}
}
