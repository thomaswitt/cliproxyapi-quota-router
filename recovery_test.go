package main

import (
	"maps"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaReadingCoverage(t *testing.T) {
	now := time.Now().UTC()
	r, _ := bindingFixture(t)
	key := usageKey{historyBucket(now), "claude", accountKey(r.inventory["b"]), "opus"}
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	check := func(o observation, weekly, fiveHour string) {
		t.Helper()
		clear(r.trends.usage.routing)
		r.readings["b"] = o
		r.recordCoverage("b", "opus", now)
		want := map[routingKey]int64{{key, "", "five_hour_reading", fiveHour}: 1}
		if weekly != "" {
			want[routingKey{key, "", "reserve_reading", weekly}] = 1
		}
		if got := r.trends.usage.routing; !maps.Equal(got, want) {
			t.Fatalf("want weekly %q, five-hour %q, got %+v", weekly, fiveHour, got)
		}
	}
	s := &sample{40, now.Add(week), now}
	check(observation{Current: s, FiveHour: measuredSession(s)}, "under_5m", "measured")
	s.At = now.Add(-sampleTTL)
	check(observation{Current: s, FiveHour: measuredSession(s)}, "5m_to_1h", "stale")
	s.At = now.Add(-time.Hour)
	check(observation{Current: s, FiveHourAbsentAt: now}, "at_least_1h", "absent")
	s.Reset = now
	check(observation{Current: s, FiveHourAbsentAt: now.Add(-sampleTTL)}, "missing", "stale")
	check(observation{FiveHour: &sessionSample{Rejected: true, At: now, Reset: now.Add(time.Hour)}}, "missing", "measured")
	check(observation{FiveHour: &sessionSample{Used: ptr(25), At: now.Add(-time.Minute), Reset: now}}, "missing", "stale")
	check(observation{FiveHour: &sessionSample{Rejected: true, At: now.Add(-sampleTTL), Reset: now.Add(time.Hour)}}, "missing", "stale")
	check(observation{FiveHourInvalidAt: now}, "missing", "invalid")
	check(observation{FiveHourMissingAt: now}, "missing", "missing")
	check(observation{FiveHourStaleAt: now}, "missing", "stale")
	check(observation{FiveHourInvalidAt: now.Add(time.Second)}, "missing", "unknown")
	check(observation{FiveHourAbsentAt: now.Add(-time.Minute), FiveHourInvalidAt: now}, "missing", "absent")
	check(observation{FiveHourAbsentAt: now.Add(-sampleTTL), FiveHourMissingAt: now}, "missing", "missing")
	for _, limit := range []*float64{nil, ptr(0), ptr(100)} {
		r.config.Accounts["b"] = rule{Limit: limit}
		check(observation{}, "", "unknown")
	}
	clear(r.trends.usage.routing)
	r.interceptWithBinding("count", "b", "opus", bindingMetadata{Count: true}, now)
	r.config.HistoryEnabled = false
	r.intercept("paused", "b", "opus", now)
	if len(r.trends.usage.routing) != 0 {
		t.Fatal("count-tokens or paused request recorded")
	}
}

func TestQuotaWaitAccounting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		r.config.HistoryEnabled, r.config.HistoryPath = true, filepath.Join(t.TempDir(), "history.db")
		start := time.Now()
		go func() {
			time.Sleep(time.Second)
			r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{40, start.Add(week), time.Now()}}, nil, time.Now())
		}()
		if r.intercept("one", "a", "opus", start) != (struct{}{}) {
			t.Fatal("request denied")
		}
		key := usageKey{historyBucket(start), "claude", accountKey(r.inventory["a"]), "opus"}
		got := r.trends.usage.routing
		if got[routingKey{key, "", "reserve_reading", "missing"}] != 1 || len(got) != 2 {
			t.Fatalf("expected pre-check readings only before completion, got %+v", got)
		}
		for range 2 {
			if _, err := r.handle("request.complete", []byte(`{"RequestID":"one","Outcome":"succeeded"}`)); err != nil {
				t.Fatal(err)
			}
		}
		key.bucket = historyBucket(time.Now())
		if got[routingKey{key, "", "quota_wait", "succeeded"}] != 1 ||
			got[routingKey{key, "", "request_outcome", "succeeded"}] != 1 || len(got) != 4 {
			t.Fatalf("success not counted exactly once: %+v", got)
		}
	})
}

func TestQuotaWaitOutcomes(t *testing.T) {
	r, _ := bindingFixture(t)
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	now := time.Now()
	w := quotaWait{first: "a", until: now.Add(quotaWaitLimit), tracked: true}
	for _, tc := range []struct {
		outcome, final, detail string
	}{
		{"failed", "a", "failed"},
		{"rejected", "", "rejected"},
		{"cancelled", "", "canceled"},
		{"succeeded", "b", "fallback_succeeded"},
		{"succeeded", "a", "unknown"},
		{"succeeded", "", "unknown"},
	} {
		clear(r.trends.usage.routing)
		r.recordWait(w, attempt{ID: tc.final, Model: "opus"}, tc.outcome, "opus", now)
		id := tc.final
		if id == "" {
			id = w.first
		}
		key := usageKey{historyBucket(now), "claude", accountKey(r.inventory[id]), "opus"}
		if got := r.trends.usage.routing; len(got) != 1 || got[routingKey{key, "", "quota_wait", tc.detail}] != 1 {
			t.Fatalf("%+v: got %+v", tc, got)
		}
	}
	clear(r.trends.usage.routing)
	r.trends.resumedAt = now.Add(time.Second)
	r.recordWait(w, attempt{}, "failed", "opus", now.Add(2*time.Second))
	w.tracked = false
	w.until = w.until.Add(2 * time.Second)
	r.recordWait(w, attempt{}, "failed", "opus", now.Add(3*time.Second))
	if len(r.trends.usage.routing) != 0 {
		t.Fatal("wait crossed a recording pause or started untracked")
	}
}

func TestRetryEvidenceRequiresDistinctOrderedAttempts(t *testing.T) {
	now := time.Now()
	f := usageRecord{RequestID: "first", TraceID: "trace", SessionID: "session", Model: "opus", Failed: true, RequestedAt: now.Add(-time.Second)}
	f.Failure.StatusCode = 429
	for _, tc := range []struct {
		id, trace, session, model, provider string
		delay                               time.Duration
		want                                string
	}{
		{"second", "trace", "session", "opus", "claude", time.Minute, "rate_limit"},
		{"second", "trace", "session", "opus", "claude", time.Minute + time.Nanosecond, ""},
		{"second", "trace", "session", "opus", "claude", -time.Nanosecond, ""},
		{"first", "trace", "session", "opus", "claude", 0, ""},
		{"second", "", "session", "opus", "claude", 0, ""},
		{"second", "other", "session", "opus", "claude", 0, ""},
		{"second", "trace", "other", "opus", "claude", 0, ""},
		{"second", "trace", "session", "other", "claude", 0, ""},
		{"second", "trace", "session", "opus", "codex", 0, ""},
	} {
		var h usageHistory
		h.retryEvidence("claude", f, now)
		u := usageRecord{RequestID: tc.id, TraceID: tc.trace, SessionID: tc.session, Model: tc.model, RequestedAt: now.Add(tc.delay)}
		if got := h.retryEvidence(tc.provider, u, now.Add(time.Minute*2)); got != tc.want {
			t.Fatalf("%+v: got %q", tc, got)
		}
	}
	h := usageHistory{resumedAt: now}
	h.retryEvidence("claude", f, now)
	if len(h.failures) != 0 {
		t.Fatal("carried failure from before history resumed")
	}
}

func TestRetrySuccessPersistsOnceAtDestination(t *testing.T) {
	now := time.Now()
	r, _ := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	for i, code := range []int{429, 503, 0, 0} {
		u := usageRecord{AuthID: "a", TraceID: "private-trace", SessionID: "private-chat", Model: "opus", Generate: true,
			RequestID: "private-" + strconv.Itoa(i), RequestedAt: now, Failed: code != 0}
		if !u.Failed {
			u.AuthID = "b"
		}
		u.Failure.StatusCode = code
		r.recordUsage(u, now)
		r.recordUsage(u, now)
		now = now.Add(time.Second)
	}
	b := r.trends.usage.nextBatch(now, true)
	for range 2 {
		if err := s.saveUsage(b, now); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT coalesce(sum(events),0) FROM routing_5m WHERE kind='retry_success'") != 1 ||
		usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE kind='retry_success' AND detail='server' AND account=? AND model='opus' AND previous=''", accountKey(r.inventory["b"])) != 1 {
		t.Fatal("expected one successful retry attributed to the last failure and serving account")
	}
	if usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE account||previous||detail||model LIKE '%private%'") != 0 {
		t.Fatal("private identifiers in routing events")
	}
}
