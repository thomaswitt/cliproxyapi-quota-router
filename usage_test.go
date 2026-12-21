package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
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

func TestDashboardRefusalWithoutHistory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := testUsageRouter("", now)
	r.config.HistoryEnabled = false
	r.inventory["codex"] = account{ID: "codex", Provider: "codex"}
	u := usageRecord{AuthID: "example.json", RequestedAt: now, Failed: true, Model: "opus", RequestID: "private-id"}
	u.Failure.StatusCode, u.Failure.Body = 400, true
	r.recordUsage(u, now) // Non-generation.
	u.Generate, u.AuthID = true, "codex"
	r.recordUsage(u, now)
	u.AuthID, u.Failure.StatusCode = "example.json", 429
	r.recordUsage(u, now)
	status := func(at time.Time) string {
		t.Helper()
		wire, err := json.Marshal(r.overview(at))
		if err != nil {
			t.Fatal(err)
		}
		return string(wire)
	}
	if strings.Contains(status(now), "last_refusal_at") {
		t.Fatal("unrelated failure reported as a refusal")
	}
	u.Failure.StatusCode, u.RequestID = 400, "private-refusal"
	r.recordUsage(u, now)
	u.RequestedAt = now.Add(-time.Minute)
	r.recordUsage(u, now)
	wire := status(now.Add(23 * time.Hour))
	if strings.Count(wire, "last_refusal_at") != 1 || !strings.Contains(wire, `"last_refusal_at":"`+now.Format(time.RFC3339)+`"`) ||
		strings.Contains(wire, "private-refusal") || len(r.trends.usage.pending) != 0 {
		t.Fatal("expected only the latest timestamp on the affected account")
	}
	if strings.Contains(status(now.Add(24*time.Hour)), "last_refusal_at") {
		t.Fatal("refusal notice never expired")
	}
}

func TestDashboardRefusalHistoryRestore(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "history.db")
	r := testUsageRouter(path, now)
	inventory := r.inventory
	r.inventory = nil
	u := usageRecord{AuthID: "example.json", Generate: true, Failed: true, Model: "opus", RequestedAt: now}
	u.Failure.StatusCode, u.Failure.Body = 400, true
	r.recordUsage(u, now)
	r.replaceInventory(inventory, now)
	last := func(r *router) time.Time {
		return r.overview(now).(map[string]any)["accounts"].([]row)[0].LastRefusalAt
	}
	if !last(r).Equal(now) {
		t.Fatal("missed a refusal before inventory was ready")
	}
	store := testHistoryStore(t, path)
	if err := store.saveUsage(r.trends.usage.nextBatch(now, false), now); err != nil {
		t.Fatal(err)
	}
	next := testUsageRouter(path, now)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := next.writeHistory(ctx, path); err != nil {
		t.Fatal(err)
	}
	if !last(next).Equal(now) {
		t.Fatal("lost recent refusal after restart")
	}
	cfg := next.config
	cfg.HistoryEnabled = false
	next.applySettings(cfg)
	if !last(next).IsZero() {
		t.Fatal("restored refusal visible with history disabled")
	}
	next.recordUsage(u, now)
	cfg.HistoryEnabled = true
	cfg.HistoryPath = filepath.Join(t.TempDir(), "other.db")
	next.applySettings(cfg)
	defer next.stop()
	next.recordUsage(u, now) // Delayed callback from the previous history path.
	if !last(next).IsZero() {
		t.Fatal("old notice leaked across history paths")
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
