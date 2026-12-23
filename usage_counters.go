package main

import (
	"math"
	"strings"
	"time"
)

// One generation attempt, with no request, session or account identifiers.
type usageEvent struct {
	projectRoot                               [32]byte
	projectDir                                string
	completedAt                               int64
	resume                                    resumeSample
	retryAfter                                string
	fiveHourHeaders                           string
	Visit                                     *visitSample
	visitGap                                  time.Duration
	cacheContext                              cacheContext
	PreviousAccount, SwitchReason, ErrorClass string
	Totals                                    usageTotals
	TTFTBin, LatencyBin                       int
}

// Keep native counters separate. Cached tokens can overlap input, reasoning
// overlaps output, and a provider may omit the cache lifetime breakdown.
type usageTotals struct {
	Success, Failed, Streams, MissingTokens                            int64
	Input, Output, Reasoning, Cached, CacheRead, CacheCreation, Total  int64
	CacheCreation5m, CacheCreation1h, Cache5mReported, Cache1hReported int64
	Tracked, Continuations, Switches, SwitchCacheCreation              int64
	ExtraRead, ExtraWrite, Unitemized                                  int64
}

// Fill in missing billable categories before grouping. Another attempt in
// the same bucket may have reported explicit cache counters.
func (t *usageTotals) classifyUsage(provider string) {
	if provider == "codex" && t.CacheRead == 0 {
		t.ExtraRead = t.Cached
	}
	if t.CacheCreation == 0 {
		t.ExtraWrite = t.CacheCreation5m + min(t.CacheCreation1h, math.MaxInt64-t.CacheCreation5m)
	}
	if t.MissingTokens == 0 && max(t.Total, t.Reasoning, t.Cached) > 0 &&
		max(t.Input, t.Output, t.CacheRead, t.CacheCreation, t.ExtraRead, t.ExtraWrite) == 0 {
		t.Unitemized = 1
	}
}

func (t *usageTotals) add(other usageTotals) {
	add := func(n *int64, v int64) { *n += min(max(v, 0), math.MaxInt64-*n) }
	add(&t.Success, other.Success)
	add(&t.Failed, other.Failed)
	add(&t.Streams, other.Streams)
	add(&t.MissingTokens, other.MissingTokens)
	add(&t.Input, other.Input)
	add(&t.Output, other.Output)
	add(&t.Reasoning, other.Reasoning)
	add(&t.Cached, other.Cached)
	add(&t.CacheRead, other.CacheRead)
	add(&t.CacheCreation, other.CacheCreation)
	add(&t.Total, other.Total)
	add(&t.CacheCreation5m, other.CacheCreation5m)
	add(&t.CacheCreation1h, other.CacheCreation1h)
	add(&t.Cache5mReported, other.Cache5mReported)
	add(&t.Cache1hReported, other.Cache1hReported)
	add(&t.Tracked, other.Tracked)
	add(&t.Continuations, other.Continuations)
	add(&t.Switches, other.Switches)
	add(&t.SwitchCacheCreation, other.SwitchCacheCreation)
	add(&t.ExtraRead, other.ExtraRead)
	add(&t.ExtraWrite, other.ExtraWrite)
	add(&t.Unitemized, other.Unitemized)
}

func (u *usageRecord) historyModel() string {
	if model := strings.TrimSpace(u.ResponseModel); model != "" {
		return model
	}
	return strings.TrimSpace(u.Model)
}

// Use the live chart's 16 bins per doubling, with a 1 ms floor.
func durationBin(d time.Duration) int {
	if d <= 0 {
		return -1
	}
	return max(0, int(math.Ceil(16*math.Log2(float64(d)/float64(time.Millisecond)))))
}

func (u *usageRecord) event() usageEvent {
	e := usageEvent{TTFTBin: -1, LatencyBin: -1, resume: u.resumeSample()}
	t := &e.Totals
	if u.Stream {
		t.Streams = 1
	}
	if u.Failed {
		t.Failed = 1
		e.ErrorClass = failureClass(u.Failure.StatusCode)
		if u.policyRefusal() {
			e.ErrorClass = "policy_refusal"
		}
	} else {
		t.Success = 1
		e.LatencyBin = durationBin(u.Latency)
		if u.Stream {
			e.TTFTBin = durationBin(u.TTFT)
		}
	}

	// A failed execution may already have consumed tokens.
	d := &u.Detail
	t.Input = max(0, d.InputTokens)
	t.Output = max(0, d.OutputTokens)
	t.Reasoning = max(0, d.ReasoningTokens)
	t.Cached = max(0, d.CachedTokens)
	t.CacheRead = max(0, d.CacheReadTokens)
	t.CacheCreation = max(0, d.CacheCreationTokens)
	t.Total = max(0, d.TotalTokens)
	if v := d.CacheCreation5mTokens; v != nil && *v >= 0 {
		t.CacheCreation5m, t.Cache5mReported = *v, 1
	}
	if v := d.CacheCreation1hTokens; v != nil && *v >= 0 {
		t.CacheCreation1h, t.Cache1hReported = *v, 1
	}
	if max(t.Input, t.Output, t.Reasoning, t.Cached, t.CacheRead, t.CacheCreation,
		t.Total, t.CacheCreation5m, t.CacheCreation1h) == 0 {
		t.MissingTokens = 1
	}
	return e
}
