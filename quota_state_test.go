package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestCheckpointAbsenceAndBackoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	a := account{ID: "private.json", Provider: "claude", Priority: 7}
	now := time.Now().UTC().Truncate(time.Second)
	cfg := settings{Enabled: true, AutoRefresh: true, HistoryEnabled: true, HistoryPath: path, Accounts: map[string]rule{a.ID: {Limit: ptr(80)}}}
	r := newRouter()
	r.config = cfg
	r.inventory[a.ID] = a
	plan := claudeQuotaPlan("claude_team", "default_claude_max_20x")
	at := now.Add(-3 * time.Minute)
	old := &sample{Used: 25, Reset: at.Add(week), At: at}
	r.record(t.Context(), a.ID, "automatic", &quotaWindows{Weekly: old, Plan: &plan}, nil, at)
	missing := now.Add(-2 * time.Minute)
	r.record(t.Context(), a.ID, "automatic", &quotaWindows{FiveHourAbsentAt: missing}, noWindow, missing)
	failed := now.Add(-time.Minute)
	r.record(t.Context(), a.ID, "manual", nil, &quotaBackoff{time.Hour}, failed)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.writeHistory(ctx, path); err != nil {
		t.Fatal(err)
	}

	next := newRouter()
	next.applySettings(cfg)
	defer next.stop()
	next.mu.Lock()
	next.replaceInventory(map[string]account{a.ID: a}, now)
	next.inventoryReady = true
	o := next.readings[a.ID]
	jobs := next.dueRefreshes(now)
	next.mu.Unlock()
	if len(jobs) != 0 || !o.RefreshAfter.Equal(failed.Add(time.Hour)) || !o.NextAutoRefresh.Equal(o.RefreshAfter) {
		t.Fatalf("lost backoff %+v", o)
	}
	if !o.LastCheckSuccess.Equal(at) || !o.LastCheckError.Equal(failed) || o.LastCheckErrorClass != "rate_limited" || o.Plan != (quotaPlan{"Team", 20}) {
		t.Fatalf("wrong check history %+v", o)
	}
	if !o.WeeklyAbsentAt.Equal(missing) || !o.FiveHourAbsentAt.Equal(missing) {
		t.Fatalf("missing absence markers %+v", o)
	}
	applyQuotaWindows(&o, quotaWindows{Weekly: old, FiveHour: measuredSession(old)}, "passive")
	if o.Current != nil || o.FiveHour != nil {
		t.Fatal("old balance resurrected")
	}
	next.stop()
	view := next.overview(now).(map[string]any)["accounts"].([]row)[0]
	if view.Forecast.PoolSample != nil || view.Gate != "unknown" {
		t.Fatal("restored absent balance", view)
	}
}

func TestQuotaStateScheduleAndRejection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-time.Minute)
	a := account{ID: "example.json", Provider: "claude", Priority: 10}
	reset := now.Add(30 * time.Minute)
	o := observation{Current: &sample{Used: 45, At: old, Reset: now.Add(week)}, FiveHour: &sessionSample{Rejected: true, At: old, Reset: reset}, NextAutoRefresh: now.Add(time.Hour)}
	var log quotaStateLog
	log.put(quotaStateAt(a, o, rule{}, old))
	o.NextAutoRefresh = now.Add(45 * time.Minute)
	log.put(quotaStateAt(a, o, rule{}, now))
	if len(log.pending) != 1 {
		t.Fatal("new schedule generated extra transitions")
	}
	if err := store.saveSnapshot([]quotaPoint{{accountKey(a), "weekly", old, o.Current.Reset, 45}}, log.pending, now); err != nil {
		t.Fatal(err)
	}
	for _, reserved := range []bool{false, true} {
		r := newRouter()
		if reserved {
			r.config.Accounts = map[string]rule{a.ID: {Limit: ptr(80)}}
		}
		r.config.AutoRefresh, r.inventoryReady = true, true
		r.trends.states.startup = loadQuotaStates(path, now)
		r.replaceInventory(map[string]account{a.ID: a}, now)
		got := r.readings[a.ID]
		if got.Current != nil || got.FiveHour == nil || !got.FiveHour.Rejected || !got.FiveHour.Reset.Equal(reset) || got.FiveHour.Used != nil {
			t.Fatalf("bad restoration %+v", got)
		}
		if (!reserved && !got.NextAutoRefresh.Equal(o.NextAutoRefresh)) || (len(r.dueRefreshes(now)) == 1) != reserved {
			t.Fatalf("wrong startup schedule, reserved=%v: %+v", reserved, got)
		}
	}
	r := newRouter()
	r.trends.states.startup = loadQuotaStates(path, reset)
	r.replaceInventory(map[string]account{a.ID: a}, reset)
	if r.readings[a.ID].FiveHour != nil {
		t.Fatal("restored expired rejection")
	}
}

func TestOldFiveHourReadingCannotEstablishAvailability(t *testing.T) {
	at := time.Date(2026, 12, 20, 2, 23, 14, 0, time.UTC)
	now := at.Add(35*time.Minute + 7*time.Second)
	a := account{ID: "a", Provider: "claude"}
	o := observation{Current: &sample{Used: 88, At: at, Reset: at.Add(week)},
		FiveHour: measuredSession(&sample{Used: 99, At: at, Reset: at.Add(time.Hour)})}
	state := func(t time.Time) string { return quotaStateAt(a, o, rule{}, t).availability }
	if state(at.Add(sampleTTL-time.Nanosecond)) != "available" ||
		state(at.Add(sampleTTL)) != "weekly_only" || state(now) != "weekly_only" {
		t.Fatal("weekly evidence renewed an old 5h reading")
	}
	o.FiveHour.Rejected = true
	if state(now) != "five_hour" {
		t.Fatal("confirmed rejection expired before reset")
	}
	o.FiveHour, o.FiveHourAbsentAt = nil, now
	if state(now) != "weekly_only" {
		t.Fatal("a missing window was treated as positive evidence")
	}
}

func TestQuotaStateTransitionsPrivacyAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(time.Second)
	r := newRouter()
	a := account{ID: "private-id", Provider: "claude", Priority: 10}
	r.inventory[a.ID] = a
	r.config = settings{HistoryPath: path, HistoryEnabled: true, Enabled: true, Accounts: map[string]rule{a.ID: {Limit: ptr(80)}}}
	secret := errors.New("private upstream body")
	r.record(t.Context(), a.ID, "manual", nil, secret, now.Add(-time.Minute))
	r.record(t.Context(), a.ID, "manual", &quotaWindows{Weekly: &sample{Used: 85, At: now, Reset: now.Add(week)}}, nil, now)
	a.Disabled = true
	r.replaceInventory(map[string]account{a.ID: a}, now.Add(time.Minute))
	r.replaceInventory(nil, now.Add(2*time.Minute))
	if err := store.saveSnapshot(nil, r.trends.states.pending, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var states string
	if err := store.db.QueryRow("SELECT group_concat(availability,',' ORDER BY at_ns) FROM quota_states WHERE account=? AND error_class IN ('other','') AND (weekly_limit=80 OR availability='removed')", accountKey(a)).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != "unknown,reserve,disabled,removed" {
		t.Fatal(states)
	}
	if len(loadQuotaStates(path, now.Add(2*time.Minute))) != 0 {
		t.Fatal("recovered a removed account")
	}
	if err := store.save(nil, now.Add(storeRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, store, "SELECT count(*) FROM quota_states") != 0 {
		t.Fatal("old states retained")
	}
	if p := claudeQuotaPlan("private org", "private tier"); p != (quotaPlan{}) {
		t.Fatal("unrecognized metadata should stay out of history", p)
	}
}

func TestPauseRetainsOnlyEarlierBackoff(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := testUsageRouter(filepath.Join(t.TempDir(), "history.db"), now)
	a := r.inventory["example.json"]
	check := now.Add(-3 * time.Minute)
	earlier := observation{LastCheckError: check, LastCheckErrorClass: "rate_limited", RefreshAfter: now.Add(time.Hour)}
	r.noteQuotaState(a, earlier, check)
	r.trends.resumedAt = now
	for _, o := range []observation{earlier, {LastCheckError: now.Add(-time.Minute), LastCheckErrorClass: "unreachable", RefreshAfter: now.Add(2 * time.Hour)}} {
		r.noteQuotaState(a, o, now)
		s := r.trends.states.latest[accountKey(a)]
		if s.after != earlier.RefreshAfter.UnixNano() || s.failure > check.UnixNano() {
			t.Fatal("wrong post-pause checkpoint", s)
		}
	}
}
