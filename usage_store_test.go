package main

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testUsageRouter(path string, now time.Time) *router {
	r := newRouter()
	r.config = settings{Enabled: true, HistoryEnabled: true, HistoryPath: path}
	r.startedAt = now.Add(-time.Minute)
	r.inventory["example.json"] = account{ID: "example.json", Provider: "claude", Email: "private@example.invalid"}
	return r
}

func usageValue(t *testing.T, s *historyStore, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := s.db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatal(query, err)
	}
	return value
}

func TestUsageBatchReplayRollbackAndLaterDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	r := testUsageRouter(path, now)
	a := r.inventory["example.json"]
	e := usageEvent{Totals: usageTotals{Success: 1, Input: 12, Output: 4, Total: 16}, LatencyBin: 8, TTFTBin: 7}
	add := func(id string) { r.enqueueUsage(a, "opus", id, now, now, e) }
	add("same")
	add("same")
	add("")
	h := &r.trends.usage
	b := h.nextBatch(now, false)
	add("late")
	if h.nextBatch(now, false) != b || len(b.deltas) != 3 || len(h.pending) != 1 {
		t.Fatal("retry changed the active batch")
	}
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON usage_timing_5m BEGIN SELECT RAISE(ABORT,'timing unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if s.saveUsage(b, now) == nil {
		t.Fatal("timing failure did not abort")
	}
	for _, name := range []string{"usage_seen", "usage_runs", "usage_5m", "usage_timing_5m"} {
		if usageValue(t, s, "SELECT count(*) FROM "+name) != 0 {
			t.Fatal("partial transaction in", name)
		}
	}
	if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	// Simulate losing a commit acknowledgement, including a callback with no ID.
	for range 2 {
		if err := s.saveUsage(b, now); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT duplicates FROM usage_runs") != 1 || usageValue(t, s, "SELECT missing_ids FROM usage_runs") != 1 {
		t.Fatal("invalid replay counters")
	}
	h.writing = nil
	next := h.nextBatch(now.Add(time.Second), false)
	for _, batch := range []*usageBatch{next, b, next} {
		if err := s.saveUsage(batch, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT total_tokens FROM usage_5m") != 48 || usageValue(t, s, "SELECT success FROM usage_5m") != 3 ||
		usageValue(t, s, "SELECT ttft FROM usage_timing_5m WHERE bin=7") != 3 ||
		usageValue(t, s, "SELECT latency FROM usage_timing_5m WHERE bin=8") != 3 {
		t.Fatal("retry or late delivery miscounted")
	}
}

func TestUsageSurvivesRestartAndUsesCompletionTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	edge := time.Now().UTC().Truncate(5 * time.Minute)
	now := edge.Add(10 * time.Second)
	r := testUsageRouter(path, now)
	u := usageRecord{AuthID: "example.json", RequestID: "first", Model: "alias", ResponseModel: "claude-actual", Generate: true, Stream: true, SessionID: "private", RequestedAt: edge.Add(-time.Second), Latency: time.Second, TTFT: 50 * time.Millisecond}
	u.Detail.InputTokens = 7
	u.Detail.OutputTokens = 3
	u.Detail.TotalTokens = 10
	r.recordUsage(u, now)
	r.recordUsage(u, now.Add(time.Second))
	u.RequestID = "prior"
	u.RequestedAt = edge.Add(-2 * time.Second)
	r.recordUsage(u, now)
	flush := func(r *router) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.writeHistory(ctx, path); err != nil {
			t.Fatal(err)
		}
	}
	flush(r)
	r = testUsageRouter(path, now)
	r.startedAt = now
	r.recordUsage(u, now.Add(time.Second))
	u.RequestID = "late"
	r.recordUsage(u, now.Add(time.Second))
	if len(r.usage) != 0 {
		t.Fatal("pre-start replay became live")
	}
	u.RequestID = "retry"
	u.RequestedAt = now
	u.Failed = true
	r.recordUsage(u, now.Add(time.Second))
	flush(r)
	s := testHistoryStore(t, path)
	if usageValue(t, s, "SELECT count(*) FROM usage_5m WHERE provider='claude' AND model='claude-actual' AND account=?", accountKey(r.inventory[u.AuthID])) != 2 {
		t.Fatal("wrong model, account, or time bucket")
	}
	if usageValue(t, s, "SELECT success FROM usage_5m WHERE bucket=?", historyBucket(edge)-1) != 2 ||
		usageValue(t, s, "SELECT success FROM usage_5m WHERE bucket=?", historyBucket(edge)) != 1 ||
		usageValue(t, s, "SELECT sum(failed) FROM usage_5m") != 1 ||
		usageValue(t, s, "SELECT sum(total_tokens) FROM usage_5m") != 40 ||
		usageValue(t, s, "SELECT sum(ttft) FROM usage_timing_5m") != 3 ||
		usageValue(t, s, "SELECT count(*) FROM usage_seen WHERE length(digest)=32") != 4 {
		t.Fatal("wrong restart totals")
	}
}

func TestUsageRetentionBoundedBacklogAndModelLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC()
	r := testUsageRouter(path, now)
	a := r.inventory["example.json"]
	e := usageEvent{Totals: usageTotals{Success: 1, Total: math.MaxInt64}, LatencyBin: 3, TTFTBin: -1}
	for i := 0; i < maxUsageModels+4; i++ {
		r.enqueueUsage(a, fmt.Sprintf("m%d", i), fmt.Sprint(i), now, now, e)
	}
	h := &r.trends.usage
	flush := func(at time.Time) {
		if err := s.saveUsage(h.nextBatch(at, true), at); err != nil {
			t.Fatal(err)
		}
		h.writing = nil
	}
	flush(now)
	r.enqueueUsage(a, "m1", "retry", now, now, e)
	r.enqueueUsage(a, "another", "one-more", now, now, e)
	r.enqueueUsage(a, a.Email, "private", now, now, e)
	flush(now)
	if usageValue(t, s, "SELECT count(*) FROM usage_5m") != maxUsageModels+1 ||
		usageValue(t, s, "SELECT success FROM usage_5m WHERE model=?", otherModels) != 6 ||
		usageValue(t, s, "SELECT total_tokens FROM usage_5m WHERE model='m1'") != math.MaxInt64 {
		t.Fatal("unbounded models or overflow")
	}
	flush(now.Add(time.Hour))
	if usageValue(t, s, "SELECT count(*) FROM usage_seen") != 0 || usageValue(t, s, "SELECT count(*) FROM usage_5m") == 0 {
		t.Fatal("digest retention")
	}
	*h = usageHistory{}
	flush(now.Add(storeRetention + time.Hour + 5*time.Minute))
	if usageValue(t, s, "SELECT count(*) FROM usage_5m") != 0 || usageValue(t, s, "SELECT count(*) FROM usage_timing_5m") != 0 || usageValue(t, s, "SELECT count(*) FROM usage_runs") != 1 {
		t.Fatal("history retention")
	}
	h.pending = make([]usageDelta, maxPendingUsage)
	r.enqueueUsage(a, "m", "full", now, now, e)
	if h.dropped != 1 || len(h.pending) != maxPendingUsage {
		t.Fatal("unbounded queue")
	}
}

func TestUsageHistoryOptOutAndResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	// Separate the old callback from the resume boundary even on coarse clocks.
	now := time.Now().UTC().Add(-time.Second)
	r := testUsageRouter(path, now)
	u := usageRecord{AuthID: "example.json", Generate: true, Model: "claude", RequestedAt: now, RequestID: "before"}
	r.recordUsage(u, now)
	cfg := r.config
	cfg.HistoryEnabled = false
	r.applySettings(cfg)
	u.RequestID = "during"
	r.recordUsage(u, now)
	if len(r.trends.usage.pending) > 0 || r.trends.usage.writing != nil {
		t.Fatal("queued while paused")
	}
	cfg.HistoryEnabled = true
	r.applySettings(cfg)
	u.RequestID = "delayed"
	r.recordUsage(u, time.Now())
	u.RequestedAt = r.trends.resumedAt.Add(time.Millisecond)
	u.RequestID = "after"
	r.recordUsage(u, u.RequestedAt)
	r.stop()
	s := testHistoryStore(t, path)
	if usageValue(t, s, "SELECT sum(success) FROM usage_5m") != 1 || usageValue(t, s, "SELECT count(*) FROM usage_seen") != 1 {
		t.Fatal("pause or shutdown flush failed")
	}
	if got := r.usage[u.AuthID].stats(u.RequestedAt).Success; got != 4 {
		t.Fatal("live usage", got)
	}
}

func TestUsageTotalsColumnMapping(t *testing.T) {
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	now := time.Now().UTC()
	batch := usageBatch{seq: 1, start: now, through: now, deltas: []usageDelta{{key: usageKey{historyBucket(now), "claude", "hash", "test"}}}}
	values := reflect.ValueOf(&batch.deltas[0].event.Totals).Elem()
	var fields []any
	for i := 0; i < values.NumField(); i++ {
		values.Field(i).SetInt(int64(i + 1))
		fields = append(fields, new(int64))
	}
	if err := s.saveUsage(&batch, now); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT * FROM usage_5m").Scan(append([]any{new(int64), new(string), new(string), new(string)}, fields...)...); err != nil {
		t.Fatal(err)
	}
	for i, field := range fields {
		if *field.(*int64) != int64(i+1) {
			t.Fatalf("wrong column %s", values.Type().Field(i).Name)
		}
	}
}

func TestUsageMixedCoverageInOneBucket(t *testing.T) {
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	now := time.Now().UTC()
	k := usageKey{historyBucket(now), "codex", "hash", "test"}
	b := usageBatch{seq: 1, start: now, through: now}
	for _, totals := range []usageTotals{
		{Success: 1, Cached: 10, CacheRead: 10, CacheCreation: 8, CacheCreation5m: 2},
		{Success: 1, Cached: 3, CacheCreation5m: 4, CacheCreation1h: 5},
		{Success: 1, MissingTokens: 1},
		{Failed: 1, Total: 50},
	} {
		b.deltas = append(b.deltas, usageDelta{key: k, event: usageEvent{Totals: totals, TTFTBin: -1, LatencyBin: -1}})
	}
	for n := int64(1); n <= 2; n++ {
		b.seq = n
		if err := s.saveUsage(&b, now); err != nil {
			t.Fatal(err)
		}
		if usageValue(t, s, "SELECT extra_read_tokens FROM usage_5m") != 3*n ||
			usageValue(t, s, "SELECT extra_write_tokens FROM usage_5m") != 9*n ||
			usageValue(t, s, "SELECT unitemized FROM usage_5m") != n ||
			usageValue(t, s, "SELECT missing_tokens FROM usage_5m") != n {
			t.Fatal("one explicit attempt obscured another attempt's coverage")
		}
	}
}

func TestUsageMigrationIsAtomicAndOnlyBackfillsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := historyDatabase(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := usageColumns[:len(usageColumns)-len(legacyUsageExtras)]
	_, err = db.Exec(`CREATE TABLE usage_5m (
		bucket INTEGER, provider TEXT, account TEXT, model TEXT,
		` + strings.Join(legacy, " INTEGER NOT NULL DEFAULT 0,") + ` INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(bucket,provider,account,model)) WITHOUT ROWID;
		INSERT INTO usage_5m (bucket,provider,account,model,success,failed,missing_tokens,
			cached_tokens,cache_creation_5m_tokens,cache_creation_1h_tokens,total_tokens)
		VALUES (1,'codex','a','test',1,0,0,17,0,0,17),
			(2,'claude','b','test',1,0,0,12,4,8,12),
			(3,'claude','b','test',2,1,1,0,0,0,50);
		CREATE TRIGGER interrupted BEFORE UPDATE ON usage_5m BEGIN SELECT RAISE(ABORT,'interrupted'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := initHistorySchema(db); err == nil {
		t.Fatal("migration should fail when backfill fails")
	}
	var columns int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('usage_5m')").Scan(&columns); err != nil || columns != len(legacy)+4 {
		t.Fatal("incomplete migration persisted columns", columns, err)
	}
	if _, err := db.Exec("DROP TRIGGER interrupted"); err != nil {
		t.Fatal(err)
	}
	s := testHistoryStore(t, path)
	if usageValue(t, s, "SELECT sum(extra_read_tokens) FROM usage_5m") != 17 ||
		usageValue(t, s, "SELECT sum(extra_write_tokens) FROM usage_5m") != 12 ||
		usageValue(t, s, "SELECT sum(unitemized) FROM usage_5m") != 2 ||
		usageValue(t, s, "SELECT sum(total_tokens) FROM usage_5m") != 79 {
		t.Fatal("legacy backfill changed or missed usage")
	}
	if _, err := s.db.Exec("UPDATE usage_5m SET cache_read_tokens=20 WHERE bucket=1"); err != nil {
		t.Fatal(err)
	}
	reopened := testHistoryStore(t, path)
	if usageValue(t, reopened, "SELECT extra_read_tokens FROM usage_5m WHERE bucket=1") != 17 {
		t.Fatal("reopening overwrote existing derived coverage")
	}
}

func TestHistoryWaitsForInventoryAndCountsExpiredDelivery(t *testing.T) {
	now := time.Now().UTC()
	r := testUsageRouter(filepath.Join(t.TempDir(), "history.db"), now)
	inventory := r.inventory
	r.inventory = nil
	u := usageRecord{AuthID: "example.json", RequestID: "queued", Generate: true, Model: "claude", RequestedAt: now}
	r.recordUsage(u, now)
	u.AuthID = "unmonitored"
	r.recordUsage(u, now)
	h := &r.trends.usage
	if len(h.pending) != 0 || len(h.waiting) != 2 {
		t.Fatal("unconfirmed inventory")
	}
	r.replaceInventory(inventory, now)
	if len(h.waiting) != 0 || len(h.pending) != 1 || h.pending[0].key.account != accountKey(inventory["example.json"]) || h.pending[0].key.provider != "claude" {
		t.Fatal("incorrect account resolution")
	}
	u.AuthID = "example.json"
	r.recordUsage(u, now.Add(15*time.Minute))
	if h.dropped != 1 || len(h.pending) != 1 {
		t.Fatal("missed expired callback")
	}
}

func TestUsageChangePathAndDisable(t *testing.T) {
	cfg := settings{Enabled: true, HistoryEnabled: true, HistoryPath: filepath.Join(t.TempDir(), "old.db")}
	r := newRouter()
	r.inventory["account"] = account{ID: "account", Provider: "codex"}
	r.applySettings(cfg)
	defer r.stop()
	u := usageRecord{Generate: true, Model: "gpt-test", AuthID: "account", RequestID: "first", RequestedAt: time.Now().Add(-time.Second)}
	r.recordUsage(u, u.RequestedAt)
	old := cfg.HistoryPath
	cfg.HistoryPath = filepath.Join(t.TempDir(), "new.db")
	r.applySettings(cfg)
	u.RequestID = "old callback"
	r.recordUsage(u, time.Now())
	u.RequestID = "second"
	u.RequestedAt = r.trends.resumedAt.Add(time.Millisecond)
	r.recordUsage(u, u.RequestedAt)
	cfg.Enabled = false
	r.applySettings(cfg)
	cfg.Enabled = true
	r.applySettings(cfg)
	u.RequestID = "third"
	u.RequestedAt = r.trends.resumedAt.Add(time.Millisecond)
	r.recordUsage(u, u.RequestedAt)
	r.stop()
	s1 := testHistoryStore(t, old)
	s2 := testHistoryStore(t, cfg.HistoryPath)
	if usageValue(t, s1, "SELECT sum(success) FROM usage_5m") != 1 || usageValue(t, s2, "SELECT sum(success) FROM usage_5m") != 2 || usageValue(t, s2, "SELECT count(*) FROM usage_runs") != 2 {
		t.Fatal("data crossed database or recording boundaries")
	}
}
