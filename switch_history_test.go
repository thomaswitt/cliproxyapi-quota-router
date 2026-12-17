package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSwitchHistoryAcrossReloadAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	at := time.Now().UTC().Truncate(time.Second)
	send := func(r *router, u usageRecord) {
		t.Helper()
		r.recordUsage(u, u.RequestedAt.Add(u.Latency))
	}
	flush := func(r *router, now time.Time) {
		t.Helper()
		h := &r.trends.usage
		batch := h.nextBatch(now, true)
		for range 2 {
			if err := s.saveUsage(batch, now); err != nil {
				t.Fatal(err)
			}
		}
		h.writing = nil
	}
	u := usageRecord{AuthID: "example.json", Generate: true, Model: "alias", ResponseModel: "real",
		SessionID: "private", RequestID: "first", RequestedAt: at}
	r := testUsageRouter(path, at)
	old := r.inventory[u.AuthID]
	send(r, u)
	flush(r, at)

	r = testUsageRouter(path, at.Add(time.Second))
	r.startedAt = at.Add(time.Second)
	next := account{ID: "second.json", Provider: "claude"}
	r.inventory[next.ID] = next
	send(r, u) // Prior callback delivered again before the first live one.
	u.AuthID, u.RequestID, u.RequestedAt = next.ID, "switch", at.Add(2*time.Second)
	u.Detail.CacheCreation1hTokens = new(int64(55))
	send(r, u)
	flush(r, u.RequestedAt)
	if usageValue(t, s, "SELECT count(*) FROM usage_visits WHERE account=? AND length(session_hash)=32", accountKey(next)) != 1 ||
		usageValue(t, s, "SELECT sum(tracked_requests) FROM usage_5m") != 2 ||
		usageValue(t, s, "SELECT sum(switch_cache_creation_tokens) FROM usage_5m") != 55 ||
		usageValue(t, s, "SELECT events FROM routing_5m WHERE kind='switch' AND previous=? AND account=? AND detail='unknown'", accountKey(old), accountKey(next)) != 1 {
		t.Fatal("restart or replay corrupted comparison")
	}
	r = testUsageRouter(path, at.Add(3*time.Second))
	u.AuthID, u.RequestID, u.RequestedAt = old.ID, "late", at.Add(time.Second)
	u.Latency = 3 * time.Second // Started before the latest saved visit.
	send(r, u)
	u.AuthID, u.RequestID, u.RequestedAt = next.ID, "same", at.Add(5*time.Second)
	u.Latency = 0
	send(r, u) // Already running before inventory caught up.
	r.inventory[next.ID] = next
	r.trends.usage.resolve(r.inventory)
	flush(r, u.RequestedAt)
	if usageValue(t, s, "SELECT sum(continuations) FROM usage_5m") != 2 ||
		usageValue(t, s, "SELECT sum(session_switches) FROM usage_5m") != 1 ||
		usageValue(t, s, "SELECT sum(tracked_requests) FROM usage_5m") != 3 {
		t.Fatal("late callback replaced a newer start")
	}

	// A paused period severs comparison even across a subsequent reload.
	r = testUsageRouter(path, at.Add(6*time.Second))
	r.trends.resumedAt = at.Add(7 * time.Second)
	r.trends.usage.resumedAt = r.trends.resumedAt
	u.AuthID, u.RequestID, u.RequestedAt = old.ID, "during", at.Add(6*time.Second)
	u.Latency = 2 * time.Second
	send(r, u)
	flush(r, at.Add(8*time.Second))
	if usageValue(t, s, "SELECT count(*) FROM usage_visits") != 0 {
		t.Fatal("retained a comparison across a pause")
	}
	r = testUsageRouter(path, at.Add(9*time.Second))
	u.RequestID, u.RequestedAt, u.Latency = "after", at.Add(9*time.Second), 0
	send(r, u)
	flush(r, u.RequestedAt)
	if usageValue(t, s, "SELECT sum(continuations) FROM usage_5m") != 2 {
		t.Fatal("pause counted a continuation")
	}
	flush(r, u.RequestedAt.Add(time.Hour))
	if usageValue(t, s, "SELECT count(*) FROM usage_visits") != 0 {
		t.Fatal("expired comparison retained")
	}
}

func TestSwitchContextEvidence(t *testing.T) {
	r := newRouter()
	at := time.Now().UTC()
	o := observation{Current: &sample{Used: 100, At: at, Reset: at.Add(time.Hour)}}
	r.readings["first"] = o
	last := sessionVisit{account: "first", at: at.Add(-time.Minute)}
	check := func(when time.Time, want string) {
		t.Helper()
		if got := r.switchContext(last, "", when); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	check(at, "previous_weekly_exhausted")
	check(at.Add(-time.Second), "unknown")
	check(at.Add(time.Hour), "unknown")
	o.Current.Used = 80
	r.config.Accounts = map[string]rule{"first": {Limit: ptr(80)}}
	check(at, "previous_reserve")
	r.config.Accounts["first"] = rule{Limit: ptr(80), Until: &o.Current.Reset}
	check(at, "unknown")
	o.FiveHour = &sessionSample{Rejected: true, At: at, Reset: at.Add(time.Minute)}
	r.readings["first"] = o
	check(at, "previous_five_hour_exhausted")
	check(at.Add(time.Minute), "unknown")
}

func TestSwitchContextsRequireSameRetry(t *testing.T) {
	for _, test := range []struct {
		status int
		trace  string
		want   string
	}{
		{401, "retry", "previous_auth_failure"},
		{429, "retry", "previous_rate_limit"},
		{502, "retry", "previous_upstream_error"},
		{401, "unrelated", "unknown"},
		{429, "", "unknown"},
	} {
		path := filepath.Join(t.TempDir(), "history.db")
		s := testHistoryStore(t, path)
		at := time.Now().UTC()
		r := testUsageRouter(path, at)
		r.inventory["b"] = account{ID: "b", Provider: "claude"}
		u := usageRecord{AuthID: "example.json", Model: "opus", SessionID: "one", RequestedAt: at, Generate: true}
		r.recordUsage(u, at)
		u.Failed, u.TraceID, u.Failure.StatusCode = true, "retry", test.status
		u.RequestedAt = at.Add(time.Second)
		r.recordUsage(u, u.RequestedAt)
		u.RequestedAt = at.Add(2 * time.Second)
		u.AuthID, u.TraceID, u.Failed = "b", test.trace, false
		u.Detail.CacheCreationTokens = 100
		r.recordUsage(u, u.RequestedAt)
		if err := s.saveUsage(r.trends.usage.nextBatch(u.RequestedAt, true), u.RequestedAt); err != nil {
			t.Fatal(err)
		}
		if usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE kind='switch' AND detail=?", test.want) != 1 {
			t.Fatal("incorrect switch evidence", test)
		}
		if usageValue(t, s, "SELECT count(*) FROM cache_context_5m WHERE evidence=? AND large=1 AND large_tokens=100", test.want) != 1 {
			t.Fatal("wrong cache context for retry", test)
		}
	}
}
