package main

import (
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestWeeklyOnlyTrafficDoesNotPostponeFiveHourCheck(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := waitingRouter("a")
	reset := now.Add(week)
	r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{40, reset, now}, FiveHourAbsentAt: now}, nil, now)
	due := r.readings["a"].NextAutoRefresh
	for at := now.Add(time.Minute); at.Before(due); at = at.Add(time.Minute) {
		r.recordUsage(usageRecord{AuthID: "a", RequestedAt: at, ResponseHeaders: http.Header{
			"anthropic-ratelimit-unified-7d-utilization": {"0.41"},
			"anthropic-ratelimit-unified-7d-reset":       {strconv.FormatInt(reset.Unix(), 10)},
		}}, at)
	}
	o := r.readings["a"]
	if o.Current.Used != 41 || !o.FiveHourAbsentAt.Equal(now) || !due.Equal(o.NextAutoRefresh) || len(r.dueRefreshes(due)) != 1 {
		t.Fatal("weekly traffic deferred the full check or fabricated a five-hour reading", o)
	}
}

func TestReserveCheckBands(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		used  float64
		early bool
		gate  string
	}{{69.9, false, ""}, {70, true, ""}, {75, true, ""}, {75.1, true, "unknown"}, {79.99, true, "unknown"}, {80, false, "limit"}, {100, false, "limit"}} {
		r := waitingRouter("a")
		o := &sample{tc.used, now.Add(week), now}
		r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: o}, nil, now)
		delay := r.readings["a"].NextAutoRefresh.Sub(now)
		if tc.early && (delay < 20*time.Minute || delay > 30*time.Minute) || !tc.early && (delay < 45*time.Minute || delay > 75*time.Minute) {
			t.Fatal(tc, delay)
		}
		p := r.config.Accounts["a"]
		if gate, _ := decision(p, o, now.Add(sampleTTL)); gate != tc.gate {
			t.Fatal(tc, gate)
		}
		if gate, _ := decision(p, o, now.Add(sampleTTL-time.Nanosecond)); gate == "unknown" {
			t.Fatal(tc, "fresh reading blocked")
		}
		if tc.gate == "unknown" && quotaStateAt(r.inventory["a"], r.readings["a"], p, now.Add(sampleTTL)).availability != "unknown" {
			t.Fatal("stale quota still counted as available")
		}
	}
}

func TestQuotaStateRequiresWeeklyEvidence(t *testing.T) {
	now := time.Now().UTC()
	a := account{ID: "a", Provider: "claude"}
	p := rule{Limit: ptr(80)}
	o := observation{Current: &sample{Used: 50, At: now, Reset: now.Add(week)}}
	later := now.Add(poolSampleTTL + time.Minute)
	if gate, _ := decision(p, o.Current, later); gate != "" || quotaStateAt(a, o, p, later).availability != "unknown" {
		t.Fatal("an inventory heartbeat cannot renew the forecast's evidence")
	}
	o.FiveHour = &sessionSample{Rejected: true, At: now, Reset: now.Add(time.Hour)}
	if quotaStateAt(a, o, p, now).availability != "five_hour" {
		t.Fatal("five-hour exhaustion alone is not a weekly outage")
	}
	o.Current.Used = 80
	if state := quotaStateAt(a, o, p, now); state.availability != "reserve" || state.rejectedReset == 0 {
		t.Fatal("simultaneous exhaustion must preserve both limits", state)
	}
}

func TestNearReserveSharedGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		now := time.Now()
		reset := now.Add(week)
		r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{79, reset, now}}, nil, now)
		time.Sleep(sampleTTL)
		const n = 15
		var wg sync.WaitGroup
		results := make(chan any, n)
		for i := range n {
			wg.Go(func() { results <- r.intercept(strconv.Itoa(i), "a", "m", time.Now()) })
		}
		synctest.Wait()
		waiting, jobs := r.waiting, len(r.dueRefreshes(time.Now()))
		r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{84, reset, time.Now()}}, nil, time.Now())
		wg.Wait()
		if waiting != n || jobs != 1 {
			t.Fatalf("check was not shared: %d waiters, %d jobs", waiting, jobs)
		}
		for range n {
			if (<-results).(map[string]any)["StatusCode"] != 429 {
				t.Fatal("stale admission")
			}
		}
	})
}

func TestNearReserveHonorsBackoffAndOptOut(t *testing.T) {
	now := time.Now()
	r := waitingRouter("a")
	r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{79, now.Add(week), now}}, nil, now)
	at := now.Add(6 * time.Minute)
	r.config.AutoRefresh = false
	assertRetryResponse(t, r.intercept("off", "a", "opus", at))
	if len(r.wake) > 0 {
		t.Fatal("ignored opt-out")
	}
	r.config.AutoRefresh = true
	r.record(t.Context(), "a", "automatic", nil, &quotaBackoff{time.Hour}, at)
	assertRetryResponse(t, r.intercept("backoff", "a", "opus", at.Add(time.Minute)))
	if r.readings["a"].NextAutoRefresh.Before(at.Add(time.Hour)) || len(r.wake) > 0 {
		t.Fatal("ignored backoff")
	}
}
