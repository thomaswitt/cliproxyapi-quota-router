package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecisionHistoryCorrelatesEitherOrderAndDeduplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now()
	r := testUsageRouter(path, now)
	r.config.BindingOutcomesSupported = true
	r.preferences["claude"] = preferenceStats{Suggested: 2}
	for i, id := range []string{"private-selection", "later-selection"} {
		u := usageRecord{AuthID: "example.json", Generate: true, Model: "model-1", RequestID: id + "-request", SelectionID: id, Failed: i == 1, RequestedAt: now}
		u.Failure.StatusCode = 429
		if i == 0 {
			r.recordUsage(u, now)
		}
		if _, err := r.handle("session_binding.outcome", []byte(`{"provider":"claude","result":"applied","selection_id":"`+id+`"}`)); err != nil {
			t.Fatal(err)
		}
		r.recordUsage(u, now)
		r.recordUsage(u, now)
	}
	before := bindingPoint{Key: [32]byte{1}, At: now.Add(-time.Minute), Account: accountKey(r.inventory["example.json"])}
	r.restore.before = map[[32]byte]bindingPoint{before.Key: before}
	later := before
	later.At = now
	for range 2 {
		r.recordReturn(later, "claude", now)
	}
	h := &r.trends.usage
	batch := h.nextBatch(now, true)
	for range 2 {
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	for detail, want := range map[string]int64{"applied": 2, "applied_succeeded": 1, "applied_failed": 1, "rate_limit": 1, "same_account": 1} {
		if got := usageValue(t, s, "SELECT coalesce(sum(events),0) FROM routing_5m WHERE detail=?", detail); got != want {
			t.Fatalf("%s got %d want %d", detail, got, want)
		}
	}
	if n := usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE (account<>'' AND length(account)<>64) OR detail LIKE '%selection%'"); n != 0 {
		t.Fatal("unexpected identifiers")
	}
	start := historyBucket(now) * 300
	out, err := r.statistics(statisticsRequest(start-300, start+600), now)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "applied_succeeded") || strings.Contains(string(data), before.Account) || strings.Contains(string(data), "private-selection") {
		t.Fatal(string(data))
	}
	r.config.HistoryEnabled = false
	r.routeEvent(now, "claude", "", "", "", "evaluation", "native")
	if len(h.routing) != 0 {
		t.Fatal("paused event recorded")
	}
}
func TestFailureClasses(t *testing.T) {
	for code, want := range map[int]string{0: "unknown", 401: "authentication", 403: "authentication", 429: "rate_limit", 408: "timeout", 504: "timeout", 499: "cancelled", 500: "server", 400: "other_client"} {
		if got := failureClass(code); got != want {
			t.Fatalf("%d: %s", code, got)
		}
	}
}
