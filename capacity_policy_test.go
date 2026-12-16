package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestCapacityPolicyReleaseInMemory(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	a := account{ID: "example.json", Provider: "claude"}
	key := accountKey(a)
	r := newRouter()
	r.config = settings{Accounts: map[string]rule{a.ID: {Limit: ptr(80)}}}
	start := now.Add(-48 * time.Hour)
	released := now.Add(-10 * time.Minute)
	r.noteQuotaState(a, observation{}, start)
	r.noteQuotaState(a, observation{}, start.Add(time.Hour))
	r.config.Accounts[a.ID] = rule{Limit: ptr(80), Until: &reset}
	r.noteQuotaState(a, observation{}, released)
	if len(r.trends.policies[key]) != 2 || len(r.trends.states.pending) != 0 {
		t.Fatal("only two memory-only transitions expected")
	}
	for _, tt := range []struct {
		at, window time.Time
		want       float64
		next       time.Time
	}{
		{start.Add(-time.Minute), reset, 60, start},
		{start, reset, 80, released},
		{released.Add(-time.Nanosecond), reset, 80, released},
		{released, reset, 100, reset},
		{released, reset.Add(week), 80, time.Time{}},
		{reset, reset.Add(week), 80, time.Time{}},
	} {
		if got, next := r.trends.policyAt(key, tt.at, tt.window, 60); got != tt.want || !next.Equal(tt.next) {
			t.Fatalf("at %v with reset %v got %v next %v, want %v next %v", tt.at, tt.window, got, next, tt.want, tt.next)
		}
	}
}

func TestCapacityPolicyStartupMerge(t *testing.T) {
	now := time.Now().UTC()
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	a := account{ID: "example.json", Provider: "claude"}
	key := accountKey(a)
	var states quotaStateLog
	changed := now.Add(-12 * time.Hour)
	reset := now.Add(24 * time.Hour)
	for _, tt := range []struct {
		at       time.Time
		limit    float64
		disabled bool
	}{
		{now.Add(-week - 2*time.Hour), 90, false},
		{now.Add(-week - time.Hour), 80, false},
		{changed, 70, false},
		{changed.Add(time.Hour), 70, false},
		{changed.Add(2 * time.Hour), 70, true},
		{changed.Add(3 * time.Hour), 70, false},
	} {
		a.Disabled = tt.disabled
		states.put(quotaStateAt(a, observation{}, rule{Limit: ptr(tt.limit)}, tt.at))
	}
	if err := s.saveSnapshot(nil, states.pending, now); err != nil {
		t.Fatal(err)
	}
	h := newQuotaHistory()
	if err := s.loadPolicies(&h, now); err != nil {
		t.Fatal(err)
	}
	if n := len(h.policies[key]); n != 4 {
		t.Fatalf("expected 4 transitions including predecessor, got %d", n)
	}
	live := newQuotaHistory()
	live.notePolicy(key, policyFor(a, rule{Limit: ptr(60)}, changed.Add(3*time.Hour)))
	live.notePolicy(key, policyFor(a, rule{Limit: ptr(60), Until: &reset}, now))
	h.mergePolicies(live.policies)
	for _, tt := range []struct {
		at   time.Time
		want float64
	}{
		{now.Add(-week), 80},
		{changed.Add(time.Hour), 70},
		{changed.Add(2 * time.Hour), 0},
		{changed.Add(3 * time.Hour), 60},
		{now, 100},
		{reset, 60},
	} {
		if got, _ := h.policyAt(key, tt.at, reset, 100); got != tt.want {
			t.Fatalf("at %v got %g want %g", tt.at, got, tt.want)
		}
	}
	h.notePolicy(key, policyFor(a, rule{}, now.Add(week+time.Hour)))
	if len(h.policies[key]) != 2 {
		t.Fatal("old policy transitions retained", h.policies[key])
	}
}
