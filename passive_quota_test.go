package main

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestPassiveWeeklyMeasurements(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	reset := now.Add(24 * time.Hour)
	epoch := strconv.FormatInt(reset.Unix(), 10)
	claude := http.Header{
		"anthropic-ratelimit-unified-7d-utilization":    {"0.29"},
		"Anthropic-Ratelimit-Unified-7d-Reset":          {epoch},
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"1"},
	}
	codex := http.Header{
		"X-Codex-Primary-Window-Minutes":   {"300"},
		"X-Codex-Primary-Used-Percent":     {"99"},
		"X-Codex-Secondary-Window-Minutes": {"10080"},
		"X-Codex-Secondary-Used-Percent":   {"5.5"},
		"X-Codex-Secondary-Reset-At":       {epoch},
	}
	for _, tc := range []struct {
		provider string
		headers  http.Header
		used     float64
	}{
		{"claude", claude, 29},
		{"codex", codex, 5.5},
		{"codex", http.Header{"x-codex-primary-window-minutes": {"10080"}, "x-codex-primary-used-percent": {"0"}, "x-codex-primary-reset-at": {epoch}}, 0},
	} {
		s := weeklyResponseSample(tc.provider, tc.headers, now, now)
		if s == nil || s.Used != tc.used || !s.Reset.Equal(reset) || !s.At.Equal(now) {
			t.Errorf("%s returned %+v", tc.provider, s)
		}
	}
	codex.Set("X-Codex-Primary-Window-Minutes", "10080")
	if s := weeklyResponseSample("codex", codex, now, now); s == nil || s.Used != 5.5 {
		t.Fatal("an incomplete primary slot hid the measured weekly secondary slot")
	}
	ambiguous := claude.Clone()
	ambiguous["Anthropic-Ratelimit-Unified-7d-Utilization"] = []string{"0.01"}
	if s := weeklyResponseSample("claude", ambiguous, now, now); s != nil {
		t.Fatal("accepted conflicting duplicate usage headers")
	}
	claude["anthropic-ratelimit-unified-7d-utilization"] = []string{"1.02"}
	if s := weeklyResponseSample("claude", claude, now, now); s == nil || s.Used != 100 {
		t.Fatal("over-cap utilization must exhaust the reserve")
	}
	for _, invalid := range []string{"NaN", "Inf", "-0.29", "unavailable"} {
		claude["anthropic-ratelimit-unified-7d-utilization"] = []string{invalid}
		if s := weeklyResponseSample("claude", claude, now, now); s != nil {
			t.Errorf("accepted invalid utilization %q", invalid)
		}
	}
	for _, tc := range []struct {
		provider string
		headers  http.Header
	}{
		{"claude", http.Header{"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"0.7"}, "Anthropic-Ratelimit-Unified-7d_oi-Reset": {epoch}}},
		{"claude", http.Header{"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.7"}, "Anthropic-Ratelimit-Unified-7d-Reset": {"1800000000000"}}},
		{"codex", http.Header{"X-Codex-Secondary-Used-Percent": {"90"}, "X-Codex-Secondary-Reset-At": {epoch}}},
		{"codex", http.Header{"X-Codex-Secondary-Window-Minutes": {"10080"}, "X-Codex-Secondary-Used-Percent": {"90"}, "X-Codex-Secondary-Reset-After-Seconds": {"600"}}},
		{"codex", http.Header{"X-Codex-Bengalfox-Secondary-Window-Minutes": {"10080"}, "X-Codex-Bengalfox-Secondary-Used-Percent": {"90"}, "X-Codex-Bengalfox-Secondary-Reset-At": {epoch}}},
	} {
		if s := weeklyResponseSample(tc.provider, tc.headers, now, now); s != nil {
			t.Error("accepted incomplete or unrelated weekly headers", tc.headers)
		}
	}
}

func TestDelayedPassiveQuotaDoesNotOverwriteManualReadingOrCancelBackoff(t *testing.T) {
	r := newRouter()
	now := time.Now().UTC().Truncate(time.Second)
	r.inventory["account"] = account{ID: "account", Provider: "claude"}
	reset := now.Add(24 * time.Hour)
	backoff := now.Add(time.Hour)
	manual := &sample{Used: 80, Reset: reset, At: now.Add(-time.Minute)}
	r.readings["account"] = observation{Current: manual, SampleSource: "manual", RefreshAfter: backoff}
	u := usageRecord{AuthID: "account", Generate: true, RequestedAt: now.Add(-4 * time.Minute), Latency: 4 * time.Minute, ResponseHeaders: http.Header{
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.10"},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {strconv.FormatInt(reset.Unix(), 10)},
	}}
	r.recordUsage(u, now)
	if got := r.readings["account"]; got.Current != manual || got.SampleSource != "manual" {
		t.Fatal("a completed stream overwrote the newer manual reading", got)
	}
	u.ResponseHeaders.Set("Date", now.Format(http.TimeFormat))
	u.ResponseHeaders.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.85")
	r.recordUsage(u, now)
	got := r.readings["account"]
	if got.Current.Used != 85 || !got.Current.At.Equal(now) || got.SampleSource != "passive" || !got.RefreshAfter.Equal(backoff) {
		t.Fatal("passive update did not preserve the manual cooldown", got)
	}
}
