package main

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestTrafficDefersAutoRefreshWithoutShorteningBackoff(t *testing.T) {
	r := newRouter()
	now := time.Now().UTC().Truncate(time.Second)
	r.config = settings{Enabled: true, AutoRefresh: true}
	r.inventoryReady = true
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	record := func(at time.Time) {
		r.recordUsage(usageRecord{AuthID: "a", RequestedAt: at, ResponseHeaders: http.Header{
			"anthropic-ratelimit-unified-5h-utilization": {"0.15"},
			"anthropic-ratelimit-unified-5h-reset":       {strconv.FormatInt(now.Add(fiveHours).Unix(), 10)},
			"anthropic-ratelimit-unified-7d-utilization": {"0.2"},
			"anthropic-ratelimit-unified-7d-reset":       {strconv.FormatInt(now.Add(week).Unix(), 10)},
		}}, at)
	}
	record(now)
	first := r.readings["a"].NextAutoRefresh
	record(first.Add(-time.Minute))
	if !r.readings["a"].NextAutoRefresh.After(first) || len(r.dueRefreshes(first)) != 0 {
		t.Fatal("fresh traffic did not postpone the scheduled read")
	}
	r.record(t.Context(), "a", "manual", nil, &quotaBackoff{2 * time.Hour}, first)
	record(first.Add(time.Minute))
	if !r.readings["a"].NextAutoRefresh.Equal(first.Add(2 * time.Hour)) {
		t.Fatal("traffic reset the provider backoff")
	}
}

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
		s := responseQuotaWindows(tc.provider, tc.headers, now, now).Weekly
		if s == nil || s.Used != tc.used || !s.Reset.Equal(reset) || !s.At.Equal(now) {
			t.Errorf("%s returned %+v", tc.provider, s)
		}
	}
	codex.Set("X-Codex-Primary-Window-Minutes", "10080")
	if s := responseQuotaWindows("codex", codex, now, now).Weekly; s == nil || s.Used != 5.5 {
		t.Fatal("an incomplete primary slot hid the measured weekly secondary slot")
	}
	ambiguous := claude.Clone()
	ambiguous["Anthropic-Ratelimit-Unified-7d-Utilization"] = []string{"0.01"}
	if s := responseQuotaWindows("claude", ambiguous, now, now).Weekly; s != nil {
		t.Fatal("accepted conflicting duplicate usage headers")
	}
	claude["anthropic-ratelimit-unified-7d-utilization"] = []string{"1.02"}
	if s := responseQuotaWindows("claude", claude, now, now).Weekly; s == nil || s.Used != 100 {
		t.Fatal("over-cap utilization must exhaust the reserve")
	}
	for _, invalid := range []string{"NaN", "Inf", "-0.29", "unavailable"} {
		claude["anthropic-ratelimit-unified-7d-utilization"] = []string{invalid}
		if s := responseQuotaWindows("claude", claude, now, now).Weekly; s != nil {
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
		if s := responseQuotaWindows(tc.provider, tc.headers, now, now).Weekly; s != nil {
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

func TestFiveHourTrafficOnFailedAndPartialResponses(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	epoch := strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)
	weeklyReset := now.Add(3 * 24 * time.Hour)
	for _, tc := range []struct {
		provider string
		headers  http.Header
	}{
		{"claude", http.Header{
			"anthropic-ratelimit-unified-5h-utilization": {"1"},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {epoch},
		}},
		{"codex", http.Header{
			"x-codex-secondary-window-minutes": {"300"},
			"x-codex-secondary-used-percent":   {"100"},
			"x-codex-secondary-reset-at":       {epoch},
		}},
		{"codex", http.Header{
			"x-codex-primary-window-minutes": {"300"},
			"x-codex-primary-used-percent":   {"100"},
			"x-codex-primary-reset-at":       {epoch},
		}},
	} {
		r := newRouter()
		r.inventory["account"] = account{ID: "account", Provider: tc.provider}
		weekly := &sample{Used: 26, At: now.Add(-time.Minute), Reset: weeklyReset}
		r.readings["account"] = observation{Current: weekly, SampleSource: "manual"}
		r.recordUsage(usageRecord{AuthID: "account", Failed: true, RequestedAt: now, ResponseHeaders: tc.headers}, now)
		o := r.readings["account"]
		if o.FiveHour == nil || o.FiveHour.Used == nil || *o.FiveHour.Used != 100 || !o.FiveHour.Reset.Equal(now.Add(2*time.Hour)) || o.FiveHourSource != "passive" || o.Current != weekly || o.SampleSource != "manual" {
			t.Fatalf("%s mixed the weekly and five-hour windows: %+v", tc.provider, o)
		}
		if gate, _ := decision(rule{Limit: ptr(80)}, o.Current, now); gate != "" {
			t.Fatal("five-hour usage triggered a weekly reserve")
		}
	}
	// A weekly reset accidentally paired with a session percentage is unusable.
	bad := http.Header{
		"anthropic-ratelimit-unified-5h-utilization": {"1"},
		"anthropic-ratelimit-unified-5h-reset":       {strconv.FormatInt(weeklyReset.Unix(), 10)},
	}
	if got := responseQuotaWindows("claude", bad, now, now); got.FiveHour != nil {
		t.Fatalf("accepted out-of-range five-hour reset: %+v", got)
	}
}

func TestFiveHourSamplesRespectOmissionAndObservationOrder(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	reset := now.Add(time.Hour)
	original := &sessionSample{Used: ptr(98), At: now, Reset: reset}
	o := observation{FiveHour: original, FiveHourSource: "manual"}
	applyQuotaWindows(&o, quotaWindows{Weekly: &sample{Used: 20, Reset: now.Add(week), At: now.Add(time.Minute)}}, "passive")
	applyQuotaWindows(&o, quotaWindows{FiveHour: &sessionSample{Used: ptr(40), At: now, Reset: reset}}, "passive")
	applyQuotaWindows(&o, quotaWindows{FiveHourAbsentAt: now.Add(-time.Second)}, "manual")
	if o.FiveHour != original || o.FiveHourSource != "manual" {
		t.Fatal("partial, older or less conservative reading replaced five-hour window", o)
	}
	absent := reset
	applyQuotaWindows(&o, quotaWindows{FiveHourAbsentAt: absent}, "manual")
	applyQuotaWindows(&o, quotaWindows{FiveHour: original}, "passive")
	if o.FiveHour != nil || o.FiveHourSource != "" || !o.FiveHourAbsentAt.Equal(absent) {
		t.Fatal("old traffic resurrected a window the manual read no longer reported", o)
	}
	current := &sessionSample{Used: ptr(0), At: absent.Add(time.Minute), Reset: reset.Add(time.Hour)}
	applyQuotaWindows(&o, quotaWindows{FiveHour: current}, "passive")
	if o.FiveHour != current || !o.FiveHourAbsentAt.IsZero() {
		t.Fatal("ignored new session after explicit absence", o)
	}
}

func TestPassiveFiveHourDiagnostics(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	reset := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	expired := strconv.FormatInt(now.Unix(), 10)
	const used = "anthropic-ratelimit-unified-5h-utilization"
	const until = "anthropic-ratelimit-unified-5h-reset"
	for _, tc := range []struct {
		name, provider, detail string
		headers                http.Header
	}{
		{"weekly only", "claude", "unknown", http.Header{unified + "7d-utilization": {"0.23"}, unified + "7d-reset": {reset}}},
		{"partial", "claude", "unknown", http.Header{used: {"0.6"}}},
		{"bad fraction", "claude", "invalid", http.Header{used: {"NaN"}, until: {reset}}},
		{"bad reset", "claude", "invalid", http.Header{used: {"0.2"}, until: {"bad"}}},
		{"elapsed", "claude", "stale", http.Header{used: {"0.2"}, until: {expired}}},
		{"bad Codex percentage", "codex", "invalid", http.Header{
			"X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Used-Percent": {"-1"}, "X-Codex-Primary-Reset-At": {reset}}},
		{"expired Codex relative", "codex", "stale", http.Header{
			"X-Codex-Secondary-Window-Minutes": {"300"}, "X-Codex-Secondary-Used-Percent": {"9"}, "X-Codex-Secondary-Reset-After-Seconds": {"0"}}},
		{"old callback", "claude", "stale", http.Header{
			used: {"0.2"}, until: {reset}, "Date": {now.Add(-sampleTTL).Format(http.TimeFormat)}, unified + "7d-utilization": {"0.23"}, unified + "7d-reset": {reset}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRouter()
			r.inventory["a"] = account{ID: "a", Provider: tc.provider}
			due := now.Add(time.Hour)
			r.readings["a"] = observation{NextAutoRefresh: due}
			r.recordUsage(usageRecord{AuthID: "a", RequestedAt: now, ResponseHeaders: tc.headers}, now)
			o := r.readings["a"]
			if got := fiveHourReading(o, now); got != tc.detail || !o.NextAutoRefresh.Equal(due) || fiveHourCoverage(o, now) != "unknown" {
				t.Fatalf("got %s, want %s without refresh or forecast changes: %+v", got, tc.detail, o)
			}
			if tc.name == "old callback" && (o.Current != nil || !o.FiveHourStaleAt.Equal(now.Add(-sampleTTL))) {
				t.Fatalf("old response revived quota or lost timestamp: %+v", o)
			}
		})
	}
}

func TestFiveHourDiagnosticOrdering(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	diagnostic := at.Add(time.Minute)
	var o observation
	applyQuotaWindows(&o, quotaWindows{FiveHourInvalidAt: diagnostic}, "automatic")
	applyQuotaWindows(&o, quotaWindows{FiveHourInvalidAt: at}, "passive")
	applyQuotaWindows(&o, quotaWindows{FiveHourMissingAt: at}, "manual")
	if !o.FiveHourInvalidAt.Equal(diagnostic) || fiveHourReading(o, diagnostic) != "invalid" {
		t.Fatalf("older callback replaced a newer diagnostic: %+v", o)
	}
	live := &sessionSample{At: at, Used: ptr(60), Reset: at.Add(time.Hour)}
	applyQuotaWindows(&o, quotaWindows{FiveHour: live}, "passive")
	if o.FiveHour != live || fiveHourReading(o, diagnostic) != "measured" || fiveHourReading(o, at.Add(sampleTTL)) != "invalid" {
		t.Fatalf("a newer failure hid a valid reading or renewed its age: %+v", o)
	}
	next := &sessionSample{At: diagnostic.Add(time.Minute), Used: ptr(70), Reset: live.Reset}
	applyQuotaWindows(&o, quotaWindows{FiveHour: next}, "automatic")
	applyQuotaWindows(&o, quotaWindows{FiveHourInvalidAt: diagnostic}, "passive")
	if o.FiveHour != next || !o.FiveHourInvalidAt.IsZero() || !o.FiveHourMissingAt.IsZero() || fiveHourReading(o, next.At.Add(sampleTTL)) != "stale" {
		t.Fatalf("superseded diagnostic survived a new measurement: %+v", o)
	}
}

func TestRejectedSessionWithoutUtilizationAndCodexRelativeReset(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	at := now.Add(-time.Minute)
	reset := now.Add(time.Hour)
	claude := http.Header{
		"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Reset":  {strconv.FormatInt(reset.Unix(), 10)},
	}
	got := responseQuotaWindows("claude", claude, at, now)
	if got.FiveHour == nil || got.FiveHour.Used != nil || !got.FiveHour.Rejected || !got.FiveHour.Reset.Equal(reset) || got.Weekly != nil {
		t.Fatalf("rejection should have a deadline without invented percentages: %+v", got)
	}
	claude.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.99")
	if s := responseQuotaWindows("claude", claude, at, now).FiveHour; s == nil || !s.Rejected || s.Used == nil || *s.Used != 99 {
		t.Fatalf("model request rejected before its window was fully consumed: %+v", s)
	}
	codex := http.Header{"X-Codex-Primary-Window-Minutes": {"300"}, "X-Codex-Primary-Used-Percent": {"0"}, "X-Codex-Primary-Reset-After-Seconds": {"3600"}}
	if s := responseQuotaWindows("codex", codex, at, now).FiveHour; s == nil || s.Used == nil || *s.Used != 0 || !s.Reset.Equal(at.Add(time.Hour)) {
		t.Fatalf("Codex reset_after_seconds must start at observed time: %+v", s)
	}
}

func TestSimultaneousSessionRejectionAndPercentage(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	reset := at.Add(time.Hour)
	measured := &sessionSample{Used: ptr(99), At: at, Reset: reset}
	for _, rejected := range []*sessionSample{
		{Rejected: true, At: at, Reset: reset},
		{Used: ptr(98), Rejected: true, At: at, Reset: reset},
	} {
		for _, pair := range [][2]*sessionSample{{measured, rejected}, {rejected, measured}} {
			o := observation{FiveHour: pair[0]}
			applyQuotaWindows(&o, quotaWindows{FiveHour: pair[1]}, "passive")
			if !o.FiveHour.Rejected || o.FiveHour.Used == nil || *o.FiveHour.Used != 99 || measured.Rejected {
				t.Fatalf("lost percentage or rejection, or mutated a published sample: merged=%+v measured=%+v", o.FiveHour, measured)
			}
		}
	}
}
