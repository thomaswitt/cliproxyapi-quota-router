package main

import (
	"encoding/json"
	"fmt"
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
func TestSwitchCacheByPairAcrossUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().Truncate(5 * time.Minute).Add(time.Minute)
	r := testUsageRouter(path, now)
	dest := accountKey(r.inventory["example.json"])
	bucket := historyBucket(now)
	r.config.NativeRestore = true
	r.restore.hostStart = time.Unix((bucket-2)*300+294, 0)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 3 {
		k := usageKey{bucket - int64(i), "claude", dest, "opus"}
		if _, err := tx.Exec("INSERT INTO cache_health_5m VALUES(?,?,?,?,1,0,2,1,100,100)", k.bucket, k.provider, k.account, k.model); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			for _, write := range []int64{0, 100} {
				e := usageEvent{PreviousAccount: "first", visitGap: time.Minute,
					Totals: usageTotals{Success: 1, Switches: 1, Input: 100, CacheCreation: write}}
				if err := writeAttemptEvents(tx, k, e); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		// Only the first legacy bucket has a unique previous account.
		for _, from := range []string{"first", "second"}[:i] {
			if err := writeRoute(tx, routingKey{k, from, "switch", "unknown"}, int64(3-i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeRoute(tx, routingKey{k, "", "failover", "bound"}, 64); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	out, err := r.statistics(statisticsRequest((bucket-2)*300, (bucket+1)*300), now)
	if err != nil {
		t.Fatal(err)
	}
	var measured, large, switches int64
	report := out.(statisticsReport)
	rows := report.Routing
	if report.HostStarted != r.restore.hostStart.Unix() || len(report.RestartWindows) != 3 ||
		report.RestartWindows[0].Start != (bucket-2)*300 || report.RestartWindows[2].Start != bucket*300 {
		t.Fatalf("wrong restart comparison: %+v", report.RestartWindows)
	}
	filtered, err := r.statistics(fmt.Appendf(nil, `{"edges":[%d,%d],"provider":"codex"}`, (bucket-2)*300, (bucket+1)*300), now)
	if err != nil || len(filtered.(statisticsReport).RestartWindows) != 0 {
		t.Fatalf("restart comparison leaked another provider: %v", err)
	}
	for _, row := range rows {
		n := row["events"].(int64)
		switch row["kind"] {
		case "switch":
			switches += n
		case "switch_cache":
			measured += n
			switch row["detail"] {
			case "large":
				large += n
			case "legacy":
				large += row["large"].(int64)
			}
		case "failover":
			t.Fatal("legacy host flags must not masquerade as switches")
		}
	}
	if measured != 4 || large != 2 || switches != 6 {
		t.Fatalf("ambiguous or double-counted cache data: %+v", rows)
	}
}

func TestOutcomeCoverageAcrossHostUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, now)
	for i := 0; i < 3; i++ {
		start := now.Add(time.Duration(i-3) * time.Hour)
		h := usageHistory{run: [16]byte{byte(i + 1)}, start: start, outcomes: i == 2}
		if err := s.saveUsage(h.nextBatch(start.Add(59*time.Minute), true), now); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			// A recording from before routing history existed.
			if _, err := s.db.Exec("DELETE FROM routing_runs"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		hours int64
		want  string
	}{{1, "supported"}, {2, "partial"}, {3, "partial"}, {0, "unavailable"}} {
		start, end := now.Unix()-tt.hours*3600, now.Unix()
		if tt.hours == 0 {
			start, end = end-7200, end-3600
		}
		out, err := r.statistics(statisticsRequest(start, end), now)
		if err != nil || out.(statisticsReport).OutcomeCoverage != tt.want {
			t.Fatal(tt, out, err)
		}
	}
}

func TestFailureClasses(t *testing.T) {
	for code, want := range map[int]string{0: "unknown", 401: "authentication", 403: "authentication", 429: "rate_limit", 408: "timeout", 504: "timeout", 499: "cancelled", 500: "server", 400: "other_client"} {
		if got := failureClass(code); got != want {
			t.Fatalf("%d: %s", code, got)
		}
	}
}
