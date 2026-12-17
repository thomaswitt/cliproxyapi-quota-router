package main

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func getPlanLifetimes(t *testing.T, db *sql.DB, start, end time.Time) []planLifetime {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := readPlanLifetimes(t.Context(), tx, map[string]string{"a": "Alice"}, []int64{start.Unix(), end.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPlanLifetimeCountsWeeklyExhaustionOnceAtHistoricalTier(t *testing.T) {
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	opened := start.Add(-20 * time.Hour)
	end := start.Add(3 * week)
	var points []quotaPoint
	var states quotaStateLog
	for i, plan := range []quotaPlan{{"Max 20x", 20}, {"Max 20x", 20}, {"Team", 5}} {
		at := opened.Add(time.Duration(i) * week)
		reset := at.Add(week)
		full := at.Add(time.Duration(20+i) * time.Hour)
		points = append(points,
			quotaPoint{"a", "weekly", full.Add(-poolMaxGap), reset.Add(-time.Second), 95},
			quotaPoint{"a", "weekly", full, reset, 100},
			quotaPoint{"a", "weekly", full.Add(time.Hour), reset.Add(-time.Second), 100},
			quotaPoint{"a", "weekly", full.Add(2 * time.Hour), reset, 99},
			quotaPoint{"a", "weekly", full.Add(3 * time.Hour), reset, 100},
		)
		states.put(quotaState{key: "a", provider: "claude", at: full.UnixNano(), plan: plan, availability: "weekly"})
	}
	if err := store.saveSnapshot(points, states.pending, end); err != nil {
		t.Fatal(err)
	}
	want := []planLifetime{{"Alice", "claude", "Max 20x", 20, 2, 41 * 3600}, {"Alice", "claude", "Team", 5, 1, 22 * 3600}}
	if got := getPlanLifetimes(t, store.db, start, end); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	for _, span := range [][2]time.Time{{opened, start}, {start.Add(time.Hour), start.Add(week)}} {
		if got := getPlanLifetimes(t, store.db, span[0], span[1]); len(got) > 0 {
			t.Fatal("duplicate or out-of-range week", got)
		}
	}
}

func TestPlanLifetimeRequiresObservedTransitionAndKnownTier(t *testing.T) {
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	end, reset := start.Add(time.Hour), start.Add(24*time.Hour)
	var states quotaStateLog
	var points []quotaPoint
	for _, key := range []string{"initially-empty", "reserve", "five-hour", "other-week", "future-plan", "tier-change", "no-plan", "unknown-weight", "stale", "outage", "retired"} {
		prev := quotaPoint{key, "weekly", start.Add(-time.Hour), reset, 50}
		full := quotaPoint{key, "weekly", start, reset, 100}
		state := quotaState{key: key, provider: "claude", at: start.Add(-time.Minute).UnixNano(), plan: quotaPlan{"Max 5x", 5}, availability: "available"}
		switch key {
		case "initially-empty":
			prev.Used = 100
			prev.Reset = reset.Add(time.Second)
		case "reserve":
			full.Used = 80
			state.availability = "reserve"
		case "five-hour":
			full.Window = "five_hour"
		case "other-week":
			prev.Reset = start
		case "future-plan":
			state.at = start.Add(time.Second).UnixNano()
		case "tier-change":
			states.put(quotaState{key: key, provider: "claude", at: prev.At.UnixNano(), plan: quotaPlan{"Pro", 1}})
		case "no-plan":
			state.plan = quotaPlan{}
		case "unknown-weight":
			state.plan = quotaPlan{"Max", 0}
		case "stale":
			state.at = start.Add(-poolSampleTTL - 1).UnixNano()
		case "outage":
			prev.At = start.Add(-poolMaxGap - 1)
		case "retired":
			state.at = start.Add(-poolSampleTTL).UnixNano()
		}
		points = append(points, prev, full)
		states.put(state)
	}
	if err := store.saveSnapshot(points, states.pending, end); err != nil {
		t.Fatal(err)
	}
	want := []planLifetime{{statisticsLabel("Archived", "retired"), "claude", "Max 5x", 5, 1, 144 * 3600}}
	if got := getPlanLifetimes(t, store.db, start, end); !slices.Equal(got, want) {
		t.Fatal(got)
	}
	if _, err := store.db.Exec("DROP TABLE quota_states"); err != nil {
		t.Fatal(err)
	}
	if old := getPlanLifetimes(t, store.db, start, end); len(old) != 0 {
		t.Fatal(old)
	}
}
