package main

import (
	"encoding/json"
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestCacheHealthCohorts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	at := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, at)
	a := r.inventory["example.json"]
	b := account{ID: "b", Provider: "claude", Email: "b@example.invalid"}
	c := account{ID: "c", Provider: "codex", Email: "c@example.invalid"}
	r.inventory[b.ID], r.inventory[c.ID] = b, c
	flush := func(now time.Time) {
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
	flush(at)
	u := usageRecord{Generate: true, Model: "alias", ResponseModel: "real", SessionID: "parent"}
	u.Detail.InputTokens, u.Detail.CacheReadTokens, u.Detail.CacheCreationTokens = 40, 60, 100
	send := func(id string, acc account, offset time.Duration) {
		u.AuthID, u.RequestID, u.RequestedAt = acc.ID, id, at.Add(offset)
		r.recordUsage(u, u.RequestedAt.Add(u.Latency))
	}
	send("first", a, 0)
	send("half", a, time.Minute)
	flush(at.Add(time.Minute))
	r = testUsageRouter(path, at.Add(2*time.Minute))
	r.inventory[b.ID], r.inventory[c.ID] = b, c
	send("half", a, time.Minute) // replay after reload
	u.Failed = true
	send("fail", b, 90*time.Second)
	u.Failed = false
	u.Detail.CacheCreationTokens = 0
	u.Detail.CacheCreation1hTokens = new(int64(99))
	send("retry", b, 2*time.Minute)
	u.Detail.CacheCreation1hTokens = nil
	send("idle", b, 7*time.Minute)
	u.Detail.CacheCreationTokens = 150
	u.Detail.CacheCreation5mTokens = new(int64(150)) // subset of total
	send("switch-idle", a, 12*time.Minute)
	u.SessionID, u.ParentSessionID = "agent", "parent"
	send("agent", b, 13*time.Minute)
	u.SessionID, u.ParentSessionID = "parent", ""
	send("codex", c, 14*time.Minute)
	send("codex-follow", c, 15*time.Minute)
	u.Model = " "
	send("unknown-model", a, 15*time.Minute+time.Second)
	send("unknown-again", b, 15*time.Minute+2*time.Second)
	u.Model = "alias"
	flush(at.Add(16 * time.Minute))

	u.Latency = 10 * time.Minute
	send("stale", b, 11*time.Minute)
	u.Latency = 0
	send("hour", b, 72*time.Minute)
	flush(at.Add(72 * time.Minute))

	q := statisticsQuery{Edges: []int64{at.Unix(), at.Add(2 * time.Hour).Unix()}}
	read := func() statisticsReport {
		t.Helper()
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		report, err := r.statistics(body, at.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return report.(statisticsReport)
	}
	want := []cacheHealthRow{
		{false, false, 1, 1, 100, 100},
		{false, true, 1, 0, 0, 0},
		{true, false, 1, 0, 99, 0},
		{true, true, 1, 1, 150, 150},
	}
	if got := read(); got.CacheHealthSince != at.Unix() || !reflect.DeepEqual(got.CacheHealth, want) {
		t.Fatalf("unexpected cohorts %+v since %d", got.CacheHealth, got.CacheHealthSince)
	}
	q.Account, q.Provider, q.Model = b.Email, "claude", "real"
	if got := read(); !reflect.DeepEqual(got.CacheHealth, want[1:3]) {
		t.Fatal(got.CacheHealth)
	}
	q.Model = "alias"
	if got := read(); len(got.CacheHealth) != 0 {
		t.Fatal(got.CacheHealth)
	}
	q.Provider, q.Account, q.Model = "codex", "", ""
	if got := read(); len(got.CacheHealth) != 0 {
		t.Fatal(got.CacheHealth)
	}
	q.Provider = ""
	q.Edges[1] = at.Add(5 * time.Minute).Unix()
	if got := read(); !reflect.DeepEqual(got.CacheHealth, []cacheHealthRow{want[0], want[2]}) {
		t.Fatal(got.CacheHealth)
	}
	flush(at.Add(storeRetention + 3*time.Hour))
	if usageValue(t, s, "SELECT count(*) FROM cache_health_5m") != 0 {
		t.Fatal("expired cache counters retained")
	}
}

func TestCacheHealthNeedsBreakdown(t *testing.T) {
	var g usageGroup
	for _, v := range []usageTotals{
		{Success: 1, MissingTokens: 1},
		{Success: 1, Output: 200, Total: 200},
		{Success: 1, Cached: 400, Input: 1},
		{Failed: 1, CacheCreation: 40},
		{Success: 1, Input: 1, CacheCreation5m: 2, CacheCreation1h: 2},
		{Success: 1, Input: math.MaxInt64, CacheRead: 2, CacheCreation: 1},
	} {
		v.classifyUsage("claude")
		g.recordCacheHealth(usageEvent{Totals: v, visitGap: time.Minute})
	}
	if g.cache[0] != (cacheHealthRow{Eligible: 2, Large: 1, WrittenTokens: 5, LargeTokens: 4}) {
		t.Fatal(g.cache)
	}
}

func TestCacheHealthPausedLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	at := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, at)
	if err := s.saveUsage(r.trends.usage.nextBatch(at, true), at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DROP TABLE cache_health_5m; ALTER TABLE usage_runs DROP COLUMN cache_tracking"); err != nil {
		t.Fatal(err)
	}
	r.config.HistoryEnabled = false
	body := statisticsRequest(at.Unix(), at.Add(time.Hour).Unix())
	v, err := r.statistics(body, at)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.(statisticsReport); got.CacheHealthSince != 0 || len(got.CacheHealth) != 0 ||
		usageValue(t, s, "SELECT count(*) FROM sqlite_schema WHERE name='cache_health_5m'") != 0 {
		t.Fatal("legacy recordings were changed or treated as measured")
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	later := at.Add(time.Hour)
	next := testUsageRouter(path, later)
	if err := s.saveUsage(next.trends.usage.nextBatch(later, true), later); err != nil {
		t.Fatal(err)
	}
	for _, start := range []time.Time{at, later} {
		v, err := next.statistics(statisticsRequest(start.Unix(), start.Add(time.Hour).Unix()), later)
		if err != nil {
			t.Fatal(err)
		}
		got := v.(statisticsReport)
		if (start == at && got.CacheHealthSince != 0) || (start == later && got.CacheHealthSince != later.Unix()) || len(got.CacheHealth) != 0 {
			t.Fatalf("unexpected coverage for %v: %v, %v", start, got.CacheHealthSince, got.CacheHealth)
		}
	}
}
