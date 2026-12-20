package main

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func getQuotaSummary(t *testing.T, db *sql.DB, start, end time.Time) []quotaSummary {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := readQuotaSummary(t.Context(), tx, map[string]string{"a": "Alice"}, []int64{start.Unix(), end.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestQuotaSummaryClipsCoverageAndStateChanges(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	for i, run := range [][2]int{{-20, 35}, {30, 50}, {60, 220}} {
		if _, err := store.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(?,?,?,1,0)", i, at(run[0]).UnixNano(), at(run[1]).UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	var log quotaStateLog
	for _, transition := range []struct {
		minute int
		state  string
	}{
		{-10, "available"}, {5, "weekly_only"}, {15, "five_hour"}, {40, "weekly"}, {65, "reserve"}, {70, "unknown"}, {80, "disabled"}, {180, "removed"},
	} {
		log.put(quotaState{key: "a", provider: "claude", at: at(transition.minute).UnixNano(), availability: transition.state})
	}
	if err := store.saveSnapshot(nil, log.pending, at(240)); err != nil {
		t.Fatal(err)
	}
	got := getQuotaSummary(t, store.db, start, at(240))
	// No time counted from 50 to 65, including the first 5 minutes after
	// restart with no account state. The missing heartbeat caps disabled time.
	want := map[string]int64{"available": 300, "five_hour": 1500, "weekly": 600, "reserve": 300, "unknown": 1200, "disabled": 4500}
	if len(got) != 1 || got[0].Account != "Alice" || got[0].Provider != "claude" || !reflect.DeepEqual(got[0].Seconds, want) || len(got[0].Resets) != 0 {
		t.Fatal(got)
	}
	if _, err := store.db.Exec("DROP TABLE quota_states"); err != nil {
		t.Fatal(err)
	}
	if old := getQuotaSummary(t, store.db, start, at(240)); len(old) != 0 {
		t.Fatal(old)
	}
}

func TestQuotaSummaryLastReadingAtReset(t *testing.T) {
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	start := time.Now().UTC().Truncate(time.Hour)
	end := start.Add(time.Hour)
	before := start.Add(-2 * time.Hour)
	if _, err := store.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(1,?,?,1,0)", before.UnixNano(), end.UnixNano()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, status  string
		age, override time.Duration
		expected      float64
	}{
		{"reserve", "available", 10 * time.Minute, 0, 10},
		{"stale five-hour balance", "weekly_only", 10 * time.Minute, 0, 10},
		{"exactly 75 minutes", "available", 75 * time.Minute, 0, 10},
		{"stale", "available", 75*time.Minute + 1, 0, -1},
		{"same week override", "available", 30 * time.Minute, time.Second, 30},
		{"different override", "available", 30 * time.Minute, 2 * time.Second, 10},
		{"unknown state", "unknown", time.Minute, 0, -1},
		{"disabled", "disabled", time.Minute, 0, -1},
		{"missing state", "", time.Minute, 0, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.db.Exec("DELETE FROM quota_history; DELETE FROM quota_states"); err != nil {
				t.Fatal(err)
			}
			var log quotaStateLog
			if tc.status != "" {
				s := quotaState{key: "a", provider: "claude", at: start.Add(-time.Hour).UnixNano(), availability: tc.status, limit: sql.NullFloat64{Float64: 80, Valid: true}}
				if tc.override != 0 {
					s.override = start.Add(tc.override).UnixNano()
				}
				log.put(s)
			}
			points := []quotaPoint{
				{"a", "weekly", start.Add(-tc.age - time.Minute), start.Add(-time.Second), 60},
				{"a", "weekly", start.Add(-tc.age), start, 70},
				{"a", "weekly", end.Add(-time.Minute), end, 10},
				{"a", "five_hour", start.Add(-time.Minute), start, 40},
			}
			if err := store.saveSnapshot(points, log.pending, end); err != nil {
				t.Fatal(err)
			}
			got := getQuotaSummary(t, store.db, start, end)
			if tc.expected < 0 {
				if len(got) > 0 && len(got[0].Resets) > 0 {
					t.Fatal(got)
				}
				return
			}
			want := []quotaResetSummary{{start.Unix(), int64(tc.age / time.Second), tc.expected}}
			if len(got) != 1 || !reflect.DeepEqual(got[0].Resets, want) {
				t.Fatal(got)
			}
			for _, prev := range getQuotaSummary(t, store.db, before, start) {
				if len(prev.Resets) > 0 {
					t.Fatal("double-counted one reset", prev)
				}
			}
		})
	}
}
