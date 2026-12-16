package main

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestUsageEventPreservesNativeTotalsAndCacheLifetimes(t *testing.T) {
	var u usageRecord
	err := json.Unmarshal([]byte(`{
		"Model":"alias","ResponseModel":" claude-opus ","Generate":true,
		"Latency":8000000,"Stream":true,"TTFT":2000000,
		"Detail":{"InputTokens":30,"OutputTokens":15,"ReasoningTokens":5,
			"CachedTokens":60,"CacheReadTokens":60,"CacheCreationTokens":10,
			"CacheCreation5mTokens":0,"CacheCreation1hTokens":7,"TotalTokens":115}
	}`), &u)
	if err != nil {
		t.Fatal(err)
	}
	var a accountUsage
	b, event := a.add(u, 1000, 101)
	want := usageTotals{
		Success: 1, Streams: 1, Input: 30, Output: 15, Reasoning: 5, Cached: 60,
		CacheRead: 60, CacheCreation: 10, Total: 115, CacheCreation1h: 7,
		Cache5mReported: 1, Cache1hReported: 1,
	}
	if u.historyModel() != "claude-opus" || event.Totals != want {
		t.Fatal(u.historyModel(), event)
	}
	if event.LatencyBin != 48 || event.TTFTBin != 16 || b.ttft[16] != 1 || b.models["alias"].Success != 1 {
		t.Fatal("live model or duration bins diverged", event, b)
	}

	// Codex includes the read tokens in its input count.
	u = usageRecord{Model: "codex", Latency: time.Microsecond, TTFT: time.Second}
	u.Detail.InputTokens, u.Detail.CacheReadTokens, u.Detail.CachedTokens = 100, 40, 40
	u.Detail.OutputTokens, u.Detail.ReasoningTokens, u.Detail.TotalTokens = 20, 4, 120
	ev := u.event()
	want = usageTotals{Success: 1, Input: 100, Output: 20, Reasoning: 4, CacheRead: 40, Cached: 40, Total: 120}
	if u.historyModel() != "codex" || ev.Totals != want || ev.TTFTBin != -1 || ev.LatencyBin != 0 {
		t.Fatal(u.historyModel(), ev)
	}
}

func TestUsageEventFailuresAndUnknownTokens(t *testing.T) {
	u := usageRecord{Failed: true, Stream: true, TTFT: time.Second, Latency: time.Second}
	u.Detail.InputTokens = 13
	u.Detail.OutputTokens = -2
	u.Detail.CacheCreation5mTokens = &u.Detail.OutputTokens
	ev := u.event()
	if ev.Totals != (usageTotals{Failed: 1, Streams: 1, Input: 13}) || ev.TTFTBin != -1 || ev.LatencyBin != -1 {
		t.Fatal(ev)
	}
	u.Detail.InputTokens = 0
	if ev = u.event(); ev.Totals.MissingTokens != 1 {
		t.Fatal(ev)
	}
	u = usageRecord{}
	if ev = u.event(); ev.Totals.MissingTokens != 1 || ev.TTFTBin != -1 || ev.LatencyBin != -1 {
		t.Fatal(ev)
	}
	u.Detail.TotalTokens = 17
	if ev = u.event(); ev.Totals != (usageTotals{Success: 1, Total: 17}) {
		t.Fatal(ev)
	}
}

func TestUsageTotalsSaturateIndependently(t *testing.T) {
	var got, delta usageTotals
	v := reflect.ValueOf(&delta).Elem()
	for i := 0; i < v.NumField(); i++ {
		v.Field(i).SetInt(int64(i + 1))
	}
	got.add(delta)
	if got != delta {
		t.Fatal(got)
	}
	for i := 0; i < v.NumField(); i++ {
		v.Field(i).SetInt(math.MaxInt64)
	}
	got.add(delta)
	if got != delta {
		t.Fatal("counter overflow", got)
	}
}

func TestUsageCategoryFallbacks(t *testing.T) {
	for _, test := range []struct {
		provider string
		totals   usageTotals
		want     [3]int64
	}{
		{"codex", usageTotals{Cached: 11}, [3]int64{11, 0, 0}},
		{"codex", usageTotals{Cached: 11, CacheRead: 4}, [3]int64{}},
		{"claude", usageTotals{Cached: 11, CacheCreation: 11}, [3]int64{}},
		{"claude", usageTotals{Cached: 11}, [3]int64{0, 0, 1}},
		{"claude", usageTotals{Reasoning: 14}, [3]int64{0, 0, 1}},
		{"codex", usageTotals{CacheCreation1h: 16, CacheCreation5m: 4}, [3]int64{0, 20, 0}},
		{"claude", usageTotals{CacheCreation1h: 16, CacheCreation: 10}, [3]int64{}},
		{"claude", usageTotals{CacheCreation1h: math.MaxInt64, CacheCreation5m: 9}, [3]int64{0, math.MaxInt64, 0}},
		{"codex", usageTotals{MissingTokens: 1}, [3]int64{}},
	} {
		v := test.totals
		v.classifyUsage(test.provider)
		if got := [3]int64{v.ExtraRead, v.ExtraWrite, v.Unitemized}; got != test.want {
			t.Errorf("%s %+v got %v, want %v", test.provider, test.totals, got, test.want)
		}
	}
}

func TestUsageSwitchesCountComparableContinuations(t *testing.T) {
	r := newRouter()
	at := time.Now().UTC()
	var live usageBucket
	visit := func(id string, offset time.Duration) usageTotals {
		u := usageRecord{AuthID: id, Model: "opus", SessionID: "test", RequestedAt: at.Add(offset)}
		u.Detail.CacheCreationTokens = 45
		ev := u.event()
		r.trackSession(&live, &ev.Totals, "claude", u, u.RequestedAt)
		return ev.Totals
	}
	if first := visit("a", 0); first.Tracked != 1 || first.Continuations != 0 {
		t.Fatal(first)
	}
	if stay := visit("a", time.Second); stay.Continuations != 1 || stay.Switches != 0 || stay.SwitchCacheCreation != 0 {
		t.Fatal(stay)
	}
	if move := visit("b", 2*time.Second); move.Continuations != 1 || move.Switches != 1 || move.SwitchCacheCreation != 45 {
		t.Fatal(move)
	}
	if late := visit("a", time.Second); late.Tracked != 0 || late.Continuations != 0 || late.Switches != 0 {
		t.Fatal(late)
	}
	r.trends.resumedAt = at.Add(3 * time.Second)
	if resumed := visit("a", 4*time.Second); resumed.Tracked != 1 || resumed.Continuations != 0 ||
		resumed.Switches != 0 || resumed.SwitchCacheCreation != 0 || live.Switches != 2 {
		t.Fatal("paused interval crossed", resumed, live)
	}
	if expired := visit("b", time.Hour+4*time.Second); expired.Continuations != 0 || expired.Switches != 0 {
		t.Fatal(expired)
	}
}
