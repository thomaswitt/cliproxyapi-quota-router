package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCacheResumeBoundaries(t *testing.T) {
	now := time.Now().UTC()
	for _, tt := range []struct {
		gap  time.Duration
		want string
	}{
		{5*time.Minute - time.Second, "under_5m"},
		{5 * time.Minute, "5m_to_1h"},
		{time.Hour - time.Second, "5m_to_1h"},
		{time.Hour, "1h_to_150m"},
		{150*time.Minute - time.Second, "1h_to_150m"},
		{150 * time.Minute, "150m_to_3h"},
		{180*time.Minute - time.Second, "150m_to_3h"},
		{3 * time.Hour, "3h_to_5h"},
		{5*time.Hour - time.Second, "3h_to_5h"},
		{5 * time.Hour, "5h_to_7h"},
		{7*time.Hour - time.Second, "5h_to_7h"},
		{7 * time.Hour, "unknown"},
	} {
		var c resumeCache
		first := resumeSample{[32]byte{1}, now, now.Add(4 * time.Minute)}
		if got := c.compare(first, "a", "mixed", time.Time{}, first.end); got.Gap != "unknown" {
			t.Fatal("compared first turn")
		}
		next := first
		next.start, next.end = now.Add(tt.gap), now.Add(tt.gap+time.Second)
		got := c.compare(next, "b", "1h", time.Time{}, next.end)
		if got.Gap != tt.want || tt.want != "unknown" && (got.AccountChange != "switched" || got.PreviousTTL != "mixed") {
			t.Fatalf("gap %s: %+v", tt.gap, got)
		}
	}
}

func TestCacheResumeAmbiguousAndBounded(t *testing.T) {
	now := time.Now().UTC()
	var c resumeCache
	observe := func(start, end time.Duration) string {
		s := resumeSample{[32]byte{1}, now.Add(start), now.Add(end)}
		return c.compare(s, "a", "5m", time.Time{}, s.end).Gap
	}
	if observe(0, time.Minute) != "unknown" || observe(30*time.Second, 2*time.Minute) != "unknown" ||
		observe(time.Second, 3*time.Minute) != "unknown" || observe(4*time.Minute, 4*time.Minute) != "unknown" {
		t.Fatal("ambiguous late or overlapping streams must not be ordered")
	}
	for i := range maxResumeSessions + 2 {
		key := [32]byte{0, byte(i >> 8), byte(i)}
		c.compare(resumeSample{key, now, now}, "a", "5m", time.Time{}, now)
	}
	if len(c.visits) != maxResumeSessions {
		t.Fatalf("unbounded cache: %d", len(c.visits))
	}
	c.prune(now.Add(resumeHorizon + 4*time.Minute))
	if len(c.visits) != 0 {
		t.Fatal("retained expired comparisons")
	}
}

func TestCacheResumeScopedToCallerAndModel(t *testing.T) {
	var u usageRecord
	const marker = "private-caller"
	if err := json.Unmarshal([]byte(`{"APIKey":"private-caller","RequestID":"request","Model":"opus","Generate":true,"SessionID":"private-session"}`), &u); err != nil {
		t.Fatal(err)
	}
	u.RequestedAt = time.Now()
	base := u.resumeSample()
	if base.key == ([32]byte{}) || strings.Contains(fmt.Sprint(u), marker) {
		t.Fatal("caller was missing or raw")
	}
	for _, change := range []func(*usageRecord){
		func(v *usageRecord) { v.AccessProvider = "other" },
		func(v *usageRecord) { v.SessionID = "another" },
		func(v *usageRecord) { v.Model = "sonnet" },
		func(v *usageRecord) { v.ResponseModel = "sonnet" },
		func(v *usageRecord) { v.APIKey.UnmarshalJSON([]byte(`"different"`)) },
	} {
		v := u
		change(&v)
		if key := v.resumeSample().key; key == base.key || key == ([32]byte{}) {
			t.Fatal("crossed caller, session or model")
		}
	}
	for _, change := range []func(*usageRecord){
		func(v *usageRecord) { v.APIKey = pacingCaller{} },
		func(v *usageRecord) { v.SessionID = "" },
		func(v *usageRecord) { v.RequestedAt = time.Time{} },
		func(v *usageRecord) { v.RequestID = "" },
		func(v *usageRecord) { v.Failed = true },
	} {
		v := u
		change(&v)
		if v.resumeSample() != (resumeSample{}) {
			t.Fatal("created ambiguous comparison key")
		}
	}
}

// Replay a whole batch after commit to exercise the SQLite sequence guard.
func flushPacingMetrics(t *testing.T, r *router, s *historyStore, now time.Time) {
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

func readPacingMetrics(t *testing.T, r *router, q statisticsQuery, now time.Time) statisticsReport {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	data, err := r.statistics(body, now)
	if err != nil {
		t.Fatal(err)
	}
	return data.(statisticsReport)
}

func TestCacheResumeHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, now)
	b := account{ID: "second", Provider: "claude", Email: "b@example.invalid"}
	r.inventory[b.ID] = b
	u := usageRecord{AuthID: "example.json", Model: "opus", Generate: true, SessionID: "private-session", APIKey: pacingCaller{1}}
	u.Detail.CacheCreation5mTokens = new(int64(60))
	u.Detail.CacheCreation1hTokens = new(int64(40))
	u.Detail.CacheReadTokens = 45
	emit := func(id string, offset time.Duration) {
		u.RequestID, u.RequestedAt = id, now.Add(offset)
		r.recordUsage(u, u.RequestedAt)
		flushPacingMetrics(t, r, s, u.RequestedAt)
	}
	emit("one", 0)
	u.AuthID = b.ID
	u.Detail.CacheCreation5mTokens = nil
	emit("two", 150*time.Minute)
	emit("three", 151*time.Minute)
	if usageValue(t, s, "SELECT sum(continuations) FROM usage_5m") != 1 || usageValue(t, s, "SELECT sum(session_switches) FROM usage_5m") != 0 {
		t.Fatal("long pauses altered the original one-hour session counters")
	}
	q := statisticsQuery{Edges: []int64{now.Unix(), now.Add(4 * time.Hour).Unix()}, Provider: "claude", Model: "opus", Account: b.Email}
	read := func() []cacheResumeRow {
		return readPacingMetrics(t, r, q, now.Add(3*time.Hour)).CacheResumptions
	}
	rows := read()
	if len(rows) != 2 || !slices.Contains(rows, cacheResumeRow{resumeCohort{"150m_to_3h", "switched", "mixed"}, 1, 0, 45, 40}) ||
		!slices.Contains(rows, cacheResumeRow{resumeCohort{"under_5m", "same", "1h"}, 1, 0, 45, 40}) {
		t.Fatal(rows)
	}
	q.Model = "sonnet"
	if got := read(); len(got) != 0 {
		t.Fatal(got)
	}
	q.Model, q.Account = "", ""
	if got := read(); len(got) != 3 || !slices.Contains(got, cacheResumeRow{resumeCohort{"unknown", "unknown", "unknown"}, 1, 1, 45, 100}) {
		t.Fatal(got)
	}
	r = testUsageRouter(path, now.Add(152*time.Minute))
	r.inventory[b.ID] = b
	emit("three", 151*time.Minute)            // replayed after reload
	emit("late", 150*time.Minute+time.Second) // previous run, never written
	emit("four", 153*time.Minute)
	if usageValue(t, s, "SELECT sum(requests) FROM cache_resumptions_5m") != 5 ||
		usageValue(t, s, "SELECT sum(requests) FROM cache_resumptions_5m WHERE gap='unknown'") != 3 {
		t.Fatal("replayed attempt or matched across restart")
	}
	flushPacingMetrics(t, r, s, now.Add(storeRetention+4*time.Hour))
	if usageValue(t, s, "SELECT count(*) FROM cache_resumptions_5m") != 0 {
		t.Fatal("cache aggregates retained beyond 90 days")
	}
	if _, err := s.db.Exec("DROP TABLE cache_resumptions_5m"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != nil {
		t.Fatal("legacy store claimed coverage", got)
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	if got := read(); got == nil || len(got) != 0 {
		t.Fatal("migration failed", got)
	}
}

func TestPacingHintCoverageAcrossFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	begin := time.Now().UTC().Truncate(time.Hour)
	now := begin.Add(4 * time.Minute)
	r := testUsageRouter(path, now)
	flushPacingMetrics(t, r, s, begin)
	for _, id := range []string{"confirmed", "late", "canceled", "lost", "mismatch", ""} {
		r.notePacingHintLocked(id, "opus", now)
	}
	r.notePacingHintLocked("confirmed", "opus", now)
	r.recordRequestOutcome("confirmed", "rejected", 429, now)
	r.recordRequestOutcome("mismatch", "rejected", 403, now)
	flushPacingMetrics(t, r, s, now)
	if usageValue(t, s, `SELECT events FROM routing_5m WHERE kind='request_outcome' AND detail='unknown'`) != 5 {
		t.Fatal("missing completions were not visible")
	}
	for range 2 {
		r.recordRequestOutcome("late", "rejected", 429, now.Add(2*time.Minute))
		r.recordRequestOutcome("canceled", "cancelled", 0, now.Add(2*time.Minute))
	}
	r.resolveRequests(nil, now.Add(time.Hour))
	r.recordRequestOutcome("lost", "rejected", 429, now.Add(time.Hour))
	flushPacingMetrics(t, r, s, now.Add(time.Hour))
	if len(r.trends.usage.hints) != 0 || usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE account<>'' OR events<=0") != 0 ||
		usageValue(t, s, "SELECT count(*) FROM usage_5m") != 0 {
		t.Fatal("invented provider, non-positive counter, or retained pending hint")
	}
	q := statisticsQuery{Edges: []int64{begin.Unix(), begin.Add(5 * time.Minute).Unix()}, Provider: "claude", Model: "opus"}
	report := readPacingMetrics(t, r, q, now.Add(time.Hour))
	got := map[string]int64{}
	for _, row := range report.Routing {
		got[row["kind"].(string)+"."+row["detail"].(string)] += row["events"].(int64)
	}
	for key, n := range map[string]int64{
		"request_outcome.unknown": 3, "request_outcome.pacing_429": 2, "request_outcome.canceled": 1,
		"pacing_hint.generated": 6, "pacing_hint.confirmed": 2, "pacing_hint.canceled": 1,
	} {
		if got[key] != n {
			t.Fatal(got)
		}
	}
	if _, ok := report.Accounts[""]; ok || !slices.Contains(report.Models, "opus") {
		t.Fatal("phantom account or missing model")
	}
	q.Account = "unknown account"
	filtered := readPacingMetrics(t, r, q, now.Add(time.Hour))
	if len(filtered.Routing) != 0 {
		t.Fatal(filtered.Routing)
	}
	for _, interval := range filtered.RequestIntervals {
		if len(interval.Outcomes) != 0 {
			t.Fatal(interval)
		}
	}
	r.config.HistoryEnabled = false
	r.notePacingHintLocked("paused", "opus", now)
	if len(r.trends.usage.hints) != 0 || len(r.trends.usage.routing) != 0 {
		t.Fatal("recorded while paused")
	}
}

func TestPacingHintLateCommitAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC()
	r := testUsageRouter(path, now)
	r.notePacingHintLocked("private-id", "opus", now)
	flushPacingMetrics(t, r, s, now)
	r.recordRequestOutcome("private-id", "rejected", 429, now.Add(time.Second))
	if _, err := s.db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON routing_5m
		WHEN new.detail='confirmed' BEGIN SELECT RAISE(ABORT,'write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.saveUsage(r.trends.usage.nextBatch(now, true), now); err == nil {
		t.Fatal("expected transaction failure")
	}
	if usageValue(t, s, "SELECT events FROM routing_5m WHERE detail='unknown'") != 1 ||
		usageValue(t, s, "SELECT count(*) FROM routing_5m") != 2 {
		t.Fatal("partial reclassification after rollback")
	}
	if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	flushPacingMetrics(t, r, s, now.Add(time.Minute))
	if usageValue(t, s, "SELECT count(*) FROM routing_5m WHERE detail='unknown' OR events<>1") != 0 ||
		usageValue(t, s, "SELECT count(*) FROM routing_5m") != 3 {
		t.Fatal("lost, duplicated or negative counts after retry")
	}
}

func TestPacingHintBufferLimit(t *testing.T) {
	now := time.Now().UTC()
	r := testUsageRouter("unused", now)
	for i := range maxPendingUsage + 1 {
		r.notePacingHintLocked(fmt.Sprint(i), "opus", now)
	}
	h := &r.trends.usage
	if len(h.hints) != maxPendingUsage || len(h.requests) != 0 {
		t.Fatal("hint callbacks used normal account observation capacity")
	}
	r.recordRequestOutcome(fmt.Sprint(maxPendingUsage), "rejected", 429, now)
	k := usageKey{historyBucket(now), "claude", "", "opus"}
	if h.routing[routingKey{k, "", "request_outcome", "unknown"}] != maxPendingUsage+1 {
		t.Fatal("dropped callback reported a guessed result")
	}
	r.resolveRequests(nil, now.Add(time.Hour))
	if len(h.hints) != 0 {
		t.Fatal("abandoned hints retained")
	}
}
