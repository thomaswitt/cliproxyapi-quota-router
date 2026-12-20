package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"
)

func TestClaudePolicyRefusalIsNotRetryEvidence(t *testing.T) {
	now := time.Now().UTC()
	var h usageHistory
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{400, "claude refusal (reasoning_extraction): private explanation", "policy_refusal"},
		{400, "claude refusal (reasoning_extraction)", "policy_refusal"},
		{400, "unrelated text quoting claude refusal (reasoning_extraction)", "other_client"},
		{429, "claude refusal (reasoning_extraction)", "rate_limit"},
	} {
		var u usageRecord
		raw := fmt.Sprintf(`{"Generate":true,"Failed":true,"Failure":{"StatusCode":%d,"Body":%q}}`, tc.status, tc.body)
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			t.Fatal(err)
		}
		if got := u.event().ErrorClass; got != tc.want {
			t.Fatal(got)
		}
		if wire, err := json.Marshal(u); err != nil || bytes.Contains(wire, []byte(tc.body)) {
			t.Fatal("retained error content")
		}
		if tc.want == "policy_refusal" {
			u.TraceID, u.RequestID, u.Model, u.RequestedAt = "trace", "request", holdModel, now
			h.retryEvidence("claude", u, now)
			if len(h.failures) > 0 {
				t.Fatal("recorded a refusal as retry evidence")
			}
		}
	}
}

func TestUsageRPCFiltersAndCountsProviderAttempts(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a"}}
	// Field names and nanosecond durations match pluginapi.UsageRecord.
	for _, wire := range []string{
		`{"RequestID":"capability","AuthID":"a","Generate":false}`,
		`{"RequestID":"unmonitored","AuthID":"other","Generate":true}`,
		`{"RequestID":"failed","AuthID":"a","Generate":true,"Failed":true,"Stream":true,"TTFT":100,"Model":"opus","Detail":{"InputTokens":2}}`,
		`{"RequestID":"retried","AuthID":"a","Generate":true,"Stream":true,"TTFT":200000000,"Model":"opus","Detail":{"InputTokens":18,"OutputTokens":10,"CachedTokens":4,"ReasoningTokens":2}}`,
		`{"RequestID":"synchronous","AuthID":"a","Generate":true,"TTFT":45,"Model":"sonnet"}`,
		`{"RequestID":"untimed","AuthID":"a","Generate":true,"Stream":true,"TTFT":0,"Model":"sonnet"}`,
	} {
		if _, err := r.handle("usage.handle", []byte(wire)); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.usage) != 1 {
		t.Fatal("allocated stats for an unmonitored connection")
	}
	stats := r.usage["a"].stats(time.Now())
	if stats.Success != 3 || stats.Failed != 1 || stats.TTFTSamples != 1 || stats.P95TTFT != nil {
		t.Fatal(stats)
	}
	if stats.tokenCounts != (tokenCounts{20, 10, 4, 2}) || len(stats.Models) != 2 ||
		stats.Models[0] != (modelUsage{"opus", outcomes{1, 1}}) || stats.Models[1].Model != "sonnet" {
		t.Fatal(stats)
	}
}

func TestUsagePercentileUsesTimedSuccessfulStreams(t *testing.T) {
	u := usageRecord{AuthID: "a", Model: "opus", Generate: true, Stream: true}
	var a accountUsage
	now := time.Unix(1000, 0)
	for range 18 {
		u.TTFT = 250 * time.Millisecond
		a.add(u, now.Unix(), 101)
	}
	u.TTFT = 512 * time.Millisecond
	a.add(u, now.Unix(), 101)
	if stats := a.stats(now); stats.TTFTSamples != 19 || stats.P95TTFT != nil {
		t.Fatal(stats)
	}
	u.TTFT = time.Duration(math.MaxInt64)
	a.add(u, now.Unix(), 101)
	stats := a.stats(now)
	if stats.TTFTSamples != 20 || stats.P95TTFT == nil || *stats.P95TTFT != 512 {
		t.Fatal(stats)
	}
}

func TestUsageWindowRolloverAndLateDelivery(t *testing.T) {
	r := newRouter()
	start := time.Unix(1000, 0)
	r.startedAt = start
	r.inventory = map[string]account{"a": {ID: "a"}}
	u := usageRecord{AuthID: "a", RequestID: "first", Model: "m", Generate: true, RequestedAt: start}
	r.recordUsage(u, start)
	r.recordUsage(u, start.Add(time.Second))
	if stats := r.usage["a"].stats(start.Add(899 * time.Second)); stats.Success != 1 {
		t.Fatal(stats)
	}
	now := start.Add(900 * time.Second)
	u.RequestID = "current"
	u.RequestedAt = now
	r.recordUsage(u, now)
	u.RequestID = "late"
	u.RequestedAt = start.Add(time.Second)
	r.recordUsage(u, now)
	u.RequestID = "expired"
	u.RequestedAt = start
	r.recordUsage(u, now)
	if stats := r.usage["a"].stats(now); stats.Success != 2 {
		t.Fatal(stats)
	}
	if stats := r.usage["a"].stats(now.Add(time.Second)); stats.Success != 1 {
		t.Fatal(stats)
	}
	if got := r.overview(start.Add(time.Second * 10)).(map[string]any)["usage_seconds"]; got != float64(10) {
		t.Fatal(got)
	}
	if got := r.overview(now.Add(time.Hour)).(map[string]any)["usage_seconds"]; got != float64(900) {
		t.Fatal(got)
	}
	r.replaceInventory(map[string]account{}, now)
	if len(r.usage) != 0 {
		t.Fatal("removed connection retained usage")
	}
}

func TestUsageBoundsModelCardinalityAndExpiresOldNames(t *testing.T) {
	now := time.Unix(1000, 0)
	var a accountUsage
	for i := range 1000 {
		a.add(usageRecord{Model: fmt.Sprintf("model-%d", i)}, now.Unix(), 101)
	}
	stats := a.stats(now)
	if len(a.lastSeenModel) != 32 || len(stats.Models) != 33 || stats.Success != 1000 || stats.Models[0].Model != otherModels {
		t.Fatal(stats)
	}
	a.add(usageRecord{Model: "new"}, 1900, 1001)
	stats = a.stats(time.Unix(1900, 0))
	if len(stats.Models) != 1 || stats.Models[0].Model != "new" {
		t.Fatal(stats)
	}
}

func TestUsageWireFormatForAnIdleConnection(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a"}}
	body, err := json.Marshal(r.overview(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Accounts []struct{ Usage map[string]any }
	}
	if err = json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	usage := status.Accounts[0].Usage
	for _, key := range []string{"success", "failed", "ttft_samples", "input_tokens", "output_tokens", "cached_tokens", "reasoning_tokens"} {
		if n, ok := usage[key].(float64); !ok || n != 0 {
			t.Fatal(key, usage)
		}
	}
	if n, ok := usage["p95_ttft_ms"]; !ok || n != nil {
		t.Fatal(usage)
	}
	if models, ok := usage["models"].([]any); !ok || len(models) != 0 {
		t.Fatal(usage)
	}
}
