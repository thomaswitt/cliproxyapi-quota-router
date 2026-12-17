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
	if got := read(); got.CacheHealthSince != at.Unix() || got.CacheDetailSince != at.Unix() || !reflect.DeepEqual(got.CacheHealth, want) {
		t.Fatalf("unexpected cohorts %+v since %d", got.CacheHealth, got.CacheHealthSince)
	}
	q.Account, q.Provider, q.Model = b.Email, "claude", "real"
	if got := read(); !reflect.DeepEqual(got.CacheHealth, want[1:3]) || len(got.CacheContexts) != 2 ||
		got.CacheContexts[0].LongTokens != 99 || got.CacheContexts[1].PreviousTTL != "1h" {
		t.Fatal(got.CacheHealth, got.CacheContexts)
	}
	q.Model = "alias"
	if got := read(); len(got.CacheHealth) != 0 || len(got.CacheContexts) != 0 {
		t.Fatal(got.CacheHealth)
	}
	q.Provider, q.Account, q.Model = "codex", "", ""
	if got := read(); len(got.CacheHealth) != 0 || len(got.CacheContexts) != 0 {
		t.Fatal(got.CacheHealth)
	}
	q.Provider = ""
	q.Edges[1] = at.Add(5 * time.Minute).Unix()
	if got := read(); !reflect.DeepEqual(got.CacheHealth, []cacheHealthRow{want[0], want[2]}) {
		t.Fatal(got.CacheHealth)
	}
	flush(at.Add(storeRetention + 3*time.Hour))
	if usageValue(t, s, "SELECT count(*) FROM cache_health_5m") != 0 || usageValue(t, s, "SELECT count(*) FROM cache_context_5m") != 0 {
		t.Fatal("expired cache counters retained")
	}
}

func TestCacheHealthPreviousTTL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	at := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, at)
	send := func(session string, start, duration time.Duration, short, long, written int64) {
		u := usageRecord{AuthID: "example.json", Generate: true, Model: "opus", SessionID: session,
			ParentSessionID: "parent", RequestedAt: at.Add(start), Latency: duration}
		u.Detail.CacheCreationTokens = written
		u.Detail.CacheCreation5mTokens, u.Detail.CacheCreation1hTokens = &short, &long
		r.recordUsage(u, u.RequestedAt.Add(duration))
	}
	send("one", 0, time.Minute, 30, 0, 30)
	send("two", 0, 0, 30, 40, 70)
	send("three", 0, time.Minute, 30, 0, 30)
	send("four", 0, 0, 30, 0, 50)
	send("five", 0, 2*time.Minute, 30, 0, 30)
	if err := s.saveUsage(r.trends.usage.nextBatch(at.Add(2*time.Minute), true), at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r = testUsageRouter(path, at.Add(2*time.Minute))
	send("five", time.Minute, 2*time.Minute, 0, 50, 50)
	send("three", 5*time.Minute, 0, 0, 30, 30)
	send("one", 6*time.Minute, 0, 0, 100, 100)
	send("two", 6*time.Minute, 0, 0, 70, 70)
	send("four", 6*time.Minute, 0, 0, 40, 40)
	send("one", 12*time.Minute, 0, 80, 0, 80)
	now := at.Add(13 * time.Minute)
	if err := s.saveUsage(r.trends.usage.nextBatch(now, true), now); err != nil {
		t.Fatal(err)
	}
	data, err := r.statistics(statisticsRequest(at.Unix(), at.Add(time.Hour).Unix()), now)
	if err != nil {
		t.Fatal(err)
	}
	got := data.(statisticsReport).CacheContexts
	want := []cacheContext{
		{true, true, "5m", "possible_expiry"}, {true, true, "1h", "same_account"},
		{true, true, "mixed", "same_account"}, {false, true, "5m", "overlap"},
		{true, true, "unknown", "same_account"}, {true, true, "5m", "same_account"},
	}
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i, w := range want {
		c := got[i]
		if c.cacheContext != w || c.Model != "opus" || c.Eligible != 1 || c.Large != 1 || c.LargeTokens != c.ShortTokens+c.LongTokens {
			t.Errorf("got %+v, want %+v", c, w)
		}
	}
}

func TestCacheHealthContextMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	start := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, start)
	u := usageRecord{AuthID: "example.json", Model: "opus", SessionID: "private", Generate: true}
	u.Detail.CacheCreation5mTokens = new(int64(45))
	flush := func(now time.Time) {
		u.RequestedAt = now
		r.recordUsage(u, now)
		if err := s.saveUsage(r.trends.usage.nextBatch(now, true), now); err != nil {
			t.Fatal(err)
		}
		r.trends.usage.writing = nil
	}
	flush(start)
	flush(start.Add(time.Minute))
	if _, err := s.db.Exec(`DROP TABLE cache_context_5m;
		ALTER TABLE usage_runs DROP COLUMN cache_context_tracking;
		ALTER TABLE usage_visits DROP COLUMN completed_ns;
		ALTER TABLE usage_visits DROP COLUMN cache_ttl`); err != nil {
		t.Fatal(err)
	}
	read := func() statisticsReport {
		v, err := r.statistics(statisticsRequest(start.Unix(), start.Add(time.Hour).Unix()), start.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport)
	}
	r.config.HistoryEnabled = false
	if old := read(); len(old.CacheHealth) != 1 || old.CacheDetailSince != 0 || len(old.CacheContexts) != 0 {
		t.Fatal(old.CacheContexts)
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	next := start.Add(8 * time.Minute)
	r = testUsageRouter(path, next)
	flush(next)
	got := read()
	if got.CacheDetailSince != next.Unix() || len(got.CacheHealth) != 2 || len(got.CacheContexts) != 1 ||
		got.CacheContexts[0].PreviousTTL != "unknown" || got.CacheContexts[0].Evidence != "same_account" {
		t.Fatal(got.CacheContexts)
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
