package main

import (
	"sync"
	"testing"
	"time"
)

func resetCandidates(r *router, now time.Time) (late, early, short affinityCandidate) {
	r.config.RoutingSupported = true
	add := func(id string, priority int, resetIn time.Duration, used float64) affinityCandidate {
		a := account{ID: id, Provider: "claude"}
		r.inventory[id] = a
		reset := now.Add(resetIn)
		for i := 2; i >= 0; i-- {
			at := now.Add(-time.Duration(i) * 15 * time.Minute)
			r.trends.add(quotaPoint{accountKey(a), "weekly", at, reset, used - float64(i)})
		}
		r.readings[id] = observation{Current: &sample{Used: used, Reset: reset, At: now}, FiveHourAbsentAt: now}
		return affinityCandidate{ID: id, Provider: a.Provider, Priority: priority}
	}
	// The first candidate has exactly 60 minutes left at four points/hour.
	return add("a", 9, 24*time.Hour, 96), add("b", 5, 6*time.Hour, 79), add("c", 10, time.Hour, 99)
}

func TestResetComparisonDecisions(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r, _ := bindingFixture(t)
	a, b, short := resetCandidates(r, now)
	check := func(wantID, wantDetail string, candidates ...affinityCandidate) {
		t.Helper()
		clear(r.trends.usage.routing)
		r.config.HistoryEnabled = false
		without := r.preferBinding(candidates, now)
		r.config.HistoryEnabled = true
		with := r.preferBinding(candidates, now)
		if with != without || with.AuthID != wantID || with.Handled != (wantID != "") {
			t.Fatalf("changed recommendation: %+v / %+v, want %q", without, with, wantID)
		}
		got := ""
		for k, n := range r.trends.usage.routing {
			if k.kind == "reset_comparison" {
				if got != "" || n != 1 || k.account != "" || k.previous != "" || k.model != "" {
					t.Fatalf("unexpected comparison %+v x%d", k, n)
				}
				got = k.detail
			}
		}
		if got != wantDetail {
			t.Fatalf("got %q, want %q for %v", got, wantDetail, candidates)
		}
	}
	check("", "native_different", a, b)
	check("a", "different", b, short, a)
	check("a", "", short, a)
	check("", "", a, a)
	b.Priority = a.Priority
	check("", "tie", b, a)
	check("a", "different", short, b, a)
	b.Priority++
	short.Priority++
	check("", "native_same", a, b)
	check("b", "same", b, a, short)

	// Exclude candidates with a short, unknown or exhausted window.
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	check("a", "", a, b)
	r.config.Accounts["b"] = rule{Limit: ptr(79)}
	check("a", "", a, b)
	r.config.Accounts["b"] = rule{Limit: ptr(79), Until: &r.readings["b"].Current.Reset}
	check("", "native_same", a, b)
	o := r.readings["b"]
	o.FiveHourAbsentAt = time.Time{}
	r.readings["b"] = o
	check("a", "", a, b)
	o.FiveHour = measuredSession(&sample{Used: 99, Reset: now.Add(3 * time.Hour), At: now})
	for i := 2; i >= 0; i-- {
		at := now.Add(-time.Duration(i) * 15 * time.Minute)
		r.trends.add(quotaPoint{accountKey(r.inventory["b"]), "five_hour", at, o.FiveHour.Reset, 99 - float64(i)})
	}
	r.readings["b"] = o
	check("a", "", a, b)
}

func TestResetComparisonExclusions(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r, _ := bindingFixture(t)
	a, b, short := resetCandidates(r, now)
	check := func(want string, candidates ...affinityCandidate) {
		t.Helper()
		clear(r.trends.usage.routing)
		r.preferBinding(candidates, now)
		var count int64
		for k, n := range r.trends.usage.routing {
			if k.kind == "reset_excluded" || k.kind == "reset_comparison" {
				if k.kind != "reset_excluded" || k.detail != want || k.account != "" || k.model != "" || k.previous != "" {
					t.Fatalf("%v: unexpected event %+v, want %q", candidates, k, want)
				}
				count += n
			}
		}
		if want != "" && count != 1 {
			t.Fatalf("%v: recorded %d exclusions, want one %q", candidates, count, want)
		}
	}
	check("", a)
	r.config.HistoryEnabled = false
	check("", a, short)
	r.config.HistoryEnabled = true
	check("only_one", a, a)
	check("short_runway", a, short)
	r.config.Accounts["a"] = rule{Limit: ptr(0)}
	r.config.Accounts["b"] = rule{Limit: ptr(0)}
	check("none_available", a, b)
	delete(r.config.Accounts, "a")
	check("only_one", b, a)
	delete(r.config.Accounts, "b")
	valid := r.readings["b"]
	delete(r.readings, "b")
	check("missing_reset", a, b)
	check("short_runway", b, short, a)
	check("short_runway", a, short, b)
	r.readings["b"] = observation{Current: valid.Current}
	check("five_hour_unknown", b, a)
	r.readings["b"] = valid
	valid.Current.At = now.Add(-sampleTTL)
	check("weekly_stale", a, b)
	valid.Current.At = now
	delete(r.trends.series, seriesKey{accountKey(r.inventory["b"]), "weekly"})
	check("missing_pace", b, a)
}

func TestResetComparisonConcurrentPicksAndRestores(t *testing.T) {
	r, meta := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	now := time.Now().UTC()
	a, b, short := resetCandidates(r, now)
	key := meta.key()
	r.restore.points = map[[32]byte]bindingPoint{key: {Key: key, At: now.Add(-time.Minute), Account: accountKey(r.inventory["b"])}}
	req := bindingRestoreRequest{Key: selectorDigest, TTL: 3600, Candidates: []affinityCandidate{a, short, b}}
	const picks = 16
	var wg sync.WaitGroup
	for range picks {
		wg.Go(func() {
			if got := r.preferBinding(req.Candidates, now); got != (affinityReply{Handled: true, AuthID: "a"}) {
				t.Errorf("unexpected preference %+v", got)
			}
			if got := r.restoreBinding(req, now); got != (affinityReply{Handled: true, AuthID: "b"}) {
				t.Errorf("unexpected restore %+v", got)
			}
		})
	}
	wg.Wait()
	batch := r.trends.usage.nextBatch(now, true)
	for range 2 {
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if n := usageValue(t, s, "SELECT sum(events) FROM routing_5m WHERE kind='reset_comparison' AND detail='different'"); n != picks {
		t.Fatalf("recorded %d comparisons, want %d", n, picks)
	}
}

func BenchmarkConcurrentAdvisorWithHistory(b *testing.B) {
	now := time.Now().UTC()
	r := testUsageRouter(b.TempDir(), now)
	r.inventoryReady = true
	r.config.ClaudeRouting = true
	late, early, short := resetCandidates(r, now)
	candidates := []affinityCandidate{late, early, short}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r.preferBinding(candidates, now)
		}
	})
}
