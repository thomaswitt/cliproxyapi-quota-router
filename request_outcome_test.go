package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestRequestOutcomesFollowTerminalCallback(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	for id, limit := range map[string]float64{"reserve": 80, "full": 100, "missing": 80} {
		r.inventory[id] = account{ID: id, Provider: "claude"}
		r.config.Accounts[id] = rule{Limit: ptr(limit)}
		if id != "missing" {
			r.readings[id] = observation{Current: &sample{limit, now.Add(week), now}}
		}
	}
	for _, tc := range []struct {
		path    []string
		outcome string
		code    int
		want    string
	}{
		{[]string{"b"}, "succeeded", 200, "succeeded"},
		{[]string{"reserve", "missing", "b"}, "succeeded", 200, "succeeded_after_gate"},
		{[]string{"reserve", "b", "b"}, "succeeded", 200, "succeeded_after_gate"},
		{[]string{"reserve", "b"}, "failed", 429, "other_429"},
		{[]string{"reserve", "b"}, "rejected", 429, "other_429"},
		{[]string{"reserve", "missing"}, "rejected", 503, "quota_unknown_503"},
		{[]string{"missing", "reserve"}, "rejected", 429, "weekly_reserve_429"},
		{[]string{"reserve", "full"}, "rejected", 429, "weekly_exhausted_429"},
		{[]string{"b", "reserve"}, "failed", 429, "other_429"},
		{[]string{"b", "missing"}, "failed", 503, "other_503"},
		{[]string{"reserve"}, "rejected", 503, "other_503"},
		{[]string{"missing"}, "rejected", 429, "other_429"},
		{[]string{"b"}, "rejected", 403, "rejected"},
		{[]string{"b"}, "failed", 502, "failed"},
		{[]string{"b"}, "canceled", 0, "canceled"},
		{[]string{"reserve"}, "cancelled", 0, "canceled"},
		{[]string{"b"}, "garbage", 200, "unknown"},
	} {
		h := &r.trends.usage
		clear(h.routing)
		for _, id := range tc.path {
			r.intercept("request", id, "opus", now)
		}
		for key := range h.routing {
			if key.kind == "request_outcome" {
				t.Fatal("counted an intermediate decision as terminal")
			}
		}
		body := fmt.Appendf(nil, `{"RequestID":"request","Outcome":%q,"StatusCode":%d}`, tc.outcome, tc.code)
		for range 2 {
			if _, err := r.handle("request.complete", body); err != nil {
				t.Fatal(err)
			}
		}
		last := r.inventory[tc.path[len(tc.path)-1]]
		var count, recoveries int64
		for key, n := range h.routing {
			if key.kind == "quota_recovery" {
				recoveries += n
				if key.previous != accountKey(r.inventory["reserve"]) || key.account != accountKey(last) ||
					key.detail != "weekly_reserve_429" || key.model != "opus" {
					t.Fatalf("%+v: wrong first denial %+v", tc, key)
				}
			}
			if key.kind != "request_outcome" {
				continue
			}
			if key.provider != last.Provider || key.account != accountKey(last) || key.model != "opus" || key.detail != tc.want {
				t.Fatalf("%+v: wrong attribution %+v", tc, key)
			}
			count += n
		}
		if recoveries > 1 || (recoveries == 1) != (tc.want == "succeeded_after_gate") {
			t.Fatalf("%+v: got %d recoveries", tc, recoveries)
		}
		if count != 1 || len(h.requests) != 0 {
			t.Fatalf("%+v: got %d terminal records, %d still pending", tc, count, len(h.requests))
		}
	}
}

func TestQuotaRecoveryResolvesFirstDenialAfterInventory(t *testing.T) {
	for _, present := range []bool{false, true} {
		now := time.Now()
		r := testUsageRouter(filepath.Join(t.TempDir(), "history.db"), now)
		r.observeRequest("request", "first", "opus", now).rejection = "quota_unknown_503"
		r.observeRequest("request", "next", "opus", now)
		r.recordRequestOutcome("request", "succeeded", 200, now)
		r.inventory["next"] = account{ID: "next", Provider: "claude"}
		want := ""
		if present {
			r.inventory["first"] = account{ID: "first", Provider: "claude"}
			want = accountKey(r.inventory["first"])
		}
		r.resolveRequests(r.inventory, now)
		k := routingKey{usageKey{historyBucket(now), "claude", accountKey(r.inventory["next"]), "opus"}, want, "quota_recovery", "quota_unknown_503"}
		if r.trends.usage.routing[k] != 1 {
			t.Fatalf("present=%v: wrong recovery %+v", present, r.trends.usage.routing)
		}
	}
}

func TestRequestOutcomesIgnoreUnmonitoredAndAbandonedRequests(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	r.interceptWithBinding("count", "b", "opus", bindingMetadata{Count: true}, now)
	r.intercept("", "b", "opus", now)
	r.intercept("unrelated", "b", "opus", now)
	r.intercept("unrelated", "another-provider", "opus", now)
	r.config.HistoryEnabled = false
	r.intercept("paused", "b", "opus", now)
	r.config.HistoryEnabled = true
	r.intercept("resumed", "b", "opus", now)
	r.trends.resumedAt = now.Add(time.Second)
	r.recordRequestOutcome("resumed", "failed", 400, r.trends.resumedAt)
	r.intercept("abandoned", "b", "opus", r.trends.resumedAt)
	r.replaceInventory(r.inventory, r.trends.resumedAt.Add(time.Hour))
	if len(r.trends.usage.requests) != 0 {
		t.Fatal("untracked or abandoned request retained")
	}
	for _, id := range []string{"count", "", "unrelated", "paused", "abandoned", "no-candidate"} {
		r.recordRequestOutcome(id, "failed", 500, now.Add(2*time.Hour))
	}
	for key := range r.trends.usage.routing {
		if key.kind == "request_outcome" {
			t.Fatalf("unexpected completion %+v", key)
		}
	}
}

func TestRequestOutcomeCancellationDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		r.config.HistoryEnabled, r.config.HistoryPath = true, filepath.Join(t.TempDir(), "history.db")
		go r.intercept("request", "a", "opus", time.Now())
		synctest.Wait()
		if _, err := r.handle("request.complete", []byte(`{"RequestID":"request","Outcome":"canceled"}`)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		key := usageKey{historyBucket(time.Now()), "claude", accountKey(r.inventory["a"]), "opus"}
		h := &r.trends.usage
		if len(h.requests) != 0 || h.routing[routingKey{key, "", "request_outcome", "canceled"}] != 1 {
			t.Fatal("completion while waiting lost or resurrected")
		}
	})
}

func TestRequestOutcomesBeforeInventory(t *testing.T) {
	r, _ := bindingFixture(t)
	r.inventoryReady = false
	r.inventory = map[string]account{}
	now := time.Now().Truncate(5 * time.Minute)
	known := account{ID: "confirmed-private", Provider: "codex"}
	other := account{ID: "unsupported", Provider: "other"}
	for _, id := range []string{known.ID, other.ID, "not-monitored"} {
		r.config.Accounts[id] = rule{Limit: ptr(80)}
		// The selection namespace alone must never establish the provider.
		assertRetryResponse(t, r.interceptWithBinding(id, id, "model", bindingMetadata{Provider: "claude"}, now))
		r.recordRequestOutcome(id, "rejected", 503, now)
		r.recordRequestOutcome(id, "succeeded", 200, now.Add(time.Second))
	}
	r.resolveRequests(nil, now.Add(time.Minute))
	h := &r.trends.usage
	if len(h.requests) != 3 || len(h.routing) != 0 {
		t.Fatal("startup requests lost or attributed before inventory")
	}
	r.inventoryReady = true
	r.replaceInventory(map[string]account{known.ID: known, other.ID: other}, now.Add(5*time.Minute))
	k := usageKey{historyBucket(now), known.Provider, accountKey(known), "model"}
	if len(h.requests) != 0 || len(h.routing) != 1 || h.routing[routingKey{k, "", "request_outcome", "quota_unknown_503"}] != 1 {
		t.Fatalf("wrong startup outcomes: %+v", h.routing)
	}
}

func TestRequestOutcomeDuringStartupWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a", "b")
		r.config.HistoryEnabled, r.config.HistoryPath = true, filepath.Join(t.TempDir(), "history.db")
		r.inventoryReady, r.starting = false, true
		inventory := r.inventory
		r.inventory = map[string]account{}
		start := time.Now()
		go func() {
			time.Sleep(time.Second)
			r.mu.Lock()
			r.inventoryReady, r.starting = true, false
			r.replaceInventory(inventory, time.Now())
			r.mu.Unlock()
		}()
		assertRetryResponse(t, r.intercept("request", "a", "opus", start))
		r.readings["b"] = observation{Current: &sample{30, start.Add(week), time.Now()}}
		if r.intercept("request", "b", "opus", time.Now()) != (struct{}{}) {
			t.Fatal("fallback denied")
		}
		r.recordRequestOutcome("request", "succeeded", 200, time.Now())
		k := usageKey{historyBucket(time.Now()), "claude", accountKey(inventory["b"]), "opus"}
		if r.trends.usage.routing[routingKey{k, "", "request_outcome", "succeeded_after_gate"}] != 1 {
			t.Fatal("lost prior denial while waiting for inventory")
		}
	})
}

func TestPendingStartupOutcomesBounded(t *testing.T) {
	r, _ := bindingFixture(t)
	r.inventoryReady = false
	now := time.Now()
	for i := range maxPendingUsage + 1 {
		id := fmt.Sprint(i)
		r.observeRequest(id, "unknown", "model", now)
		r.recordRequestOutcome(id, "rejected", 503, now)
	}
	h := &r.trends.usage
	if len(h.requests) != maxPendingUsage || h.dropped != 1 || len(h.routing) != 0 {
		t.Fatal("startup queue limit not enforced")
	}
	r.resolveRequests(nil, now.Add(time.Hour))
	if len(h.requests) != 0 || len(h.routing) != 0 {
		t.Fatal("stale startup outcomes retained")
	}
}

func TestRequestOutcomePartialRecording(t *testing.T) {
	r, _ := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	now := time.Now().Truncate(time.Hour)
	for i, tracked := range []bool{true, false, true} {
		start := now.Add(time.Duration(i-3) * time.Hour)
		if _, err := s.db.Exec(`INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped,request_tracking)
			VALUES(?,?,?,1,0,?)`, i, start.UnixNano(), start.Add(59*time.Minute).UnixNano(), tracked); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		hours, sinceHours int64
		partial           bool
	}{{1, 1, false}, {2, 1, true}, {3, 3, true}} {
		out, err := r.statistics(statisticsRequest(now.Unix()-tc.hours*3600, now.Unix()), now)
		if err != nil {
			t.Fatal(err)
		}
		report := out.(statisticsReport)
		if report.RequestPartial != tc.partial || report.RequestSince != now.Unix()-tc.sinceHours*3600 {
			t.Fatalf("%dh selected, partial %v, since %d", tc.hours, report.RequestPartial, report.RequestSince)
		}
	}
}

func TestRequestOutcomeHistoryWithoutProviderAttempts(t *testing.T) {
	r, _ := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	r.inventory["account-private"] = account{ID: "account-private", Provider: "codex", Email: "test@example.invalid"}
	r.config.Accounts["account-private"] = rule{Limit: ptr(0)}
	if _, err := r.handle("request.intercept_after", []byte(`{"RequestID":"private-id","Model":"provider-model","RequestedModel":"alias","Metadata":{"selected_auth_id":"account-private"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"private-id","Outcome":"rejected","StatusCode":429,"Error":"private-body"}`)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	batch := r.trends.usage.nextBatch(now, true)
	for range 2 {
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE account||previous||model||detail LIKE '%private%'") != 0 {
		t.Fatal("unexpected identifiers in database")
	}
	query, _ := json.Marshal(statisticsQuery{Edges: []int64{historyBucket(now)*300 - 300, historyBucket(now)*300 + 300},
		Provider: "codex", Account: "test@example.invalid", Model: "alias"})
	read := func() statisticsReport {
		t.Helper()
		value, err := r.statistics(query, now)
		if err != nil {
			t.Fatal(err)
		}
		return value.(statisticsReport)
	}
	out := read()
	if out.RequestSince != now.Unix() || len(out.Usage) != 0 || !slices.Contains(out.Models, "alias") {
		t.Fatal(out)
	}
	var count int64
	for _, row := range out.Routing {
		if row["kind"] == "request_outcome" && row["detail"] == "weekly_reserve_429" {
			count += row["events"].(int64)
		}
	}
	if count != 1 {
		t.Fatalf("expected one terminal reserve rejection, got %d", count)
	}
	if _, err := s.db.Exec("ALTER TABLE usage_runs DROP COLUMN request_tracking"); err != nil {
		t.Fatal(err)
	}
	if read().RequestSince != 0 {
		t.Fatal("claimed tracking in legacy database")
	}
}
