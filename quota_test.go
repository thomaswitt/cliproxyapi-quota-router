package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestClaudeAndCodexWindows(t *testing.T) {
	now := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		provider, data string
		used           float64
		err            error
	}{
		{"claude", `{"seven_day":{"utilization":1,"resets_at":"2026-12-10T00:00:00Z"},"seven_day_sonnet":{"utilization":99}}`, 1, nil},
		{"claude", `{"seven_day":{"utilization":101,"resets_at":"2026-12-10T00:00:00Z"}}`, 0, invalidQuota},
		{"claude", `{"seven_day":{"resets_at":"2026-12-10T00:00:00Z"}}`, 0, invalidQuota},
		{"codex", `{"rate_limit":{"primary_window":{"used_percent":90,"limit_window_seconds":18000},"secondary_window":{"limit_window_seconds":604800,"used_percent":2,"reset_at":1797200000}}}`, 2, nil},
		{"codex", `{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":34,"reset_after_seconds":1000}}}`, 34, nil},
		{"codex", `{"rate_limit":{"secondary_window":{"used_percent":90,"limit_window_seconds":2592000}}}`, 0, noWindow},
	} {
		s, e := parseQuota(tc.provider, []byte(tc.data), now)
		if !errors.Is(e, tc.err) || (e == nil && s.Weekly.Used != tc.used) {
			t.Fatalf("%s: sample=%v err=%v", tc.data, s, e)
		}
	}
}
func TestOfficialUsageRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("ChatGPT-Account-Id") != "fixture-workspace" {
			t.Error("wrong quota identity")
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":10,"reset_at":%d}}}`, time.Now().Add(time.Hour).Unix())
	}))
	defer server.Close()
	s, err := readProvider(context.Background(), "codex", credential{AccessToken: "synthetic", AccountID: "fixture-workspace", Proxy: "direct"}, server.URL, "", "manual")
	if err != nil || s.Weekly.Used != 10 {
		t.Fatal(s, err)
	}
}
func TestQuotaDoesNotFollowRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer target.Close()
	origin := httptest.NewServer(http.RedirectHandler(target.URL, 302))
	defer origin.Close()
	if _, err := readProvider(context.Background(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, origin.URL, "", "manual"); err == nil {
		t.Fatal("expected error")
	}
}

func TestQuotaProxyPrecedence(t *testing.T) {
	server := func(used int) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"seven_day":{"utilization":%d,"resets_at":%q}}`, used, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		}))
		t.Cleanup(s.Close)
		return s
	}
	origin, global, override, env := server(1), server(2), server(3), server(4)
	// Install a deterministic stand-in for the default transport's environment lookup.
	original := http.DefaultTransport
	tr := original.(*http.Transport).Clone()
	envURL, err := url.Parse(env.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr.Proxy = http.ProxyURL(envURL)
	http.DefaultTransport = tr
	t.Cleanup(func() { http.DefaultTransport = original; tr.CloseIdleConnections() })
	for _, tc := range []struct {
		name, account, global string
		want                  float64
	}{
		{"account", override.URL, global.URL, 3},
		{"global", "  ", global.URL, 2},
		{"account direct", " DiReCt ", global.URL, 1},
		{"global none", "", " NoNe ", 1},
		{"environment", "", "", 4},
		{"account overrides broken global", override.URL, "bad://fixture", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: tc.account}, origin.URL, tc.global, "manual")
			if err != nil || s.Weekly.Used != tc.want {
				t.Fatalf("sample %v, error %v", s, err)
			}
		})
	}
}

func TestBrokenQuotaProxyFailsClosed(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("attempted direct access after proxy failure")
	}))
	t.Cleanup(origin.Close)
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	sensitive := "ftp://fixture-user:fixture-password@example.invalid"
	for _, tc := range []struct{ account, global, want string }{
		{"", sensitive, "Invalid quota proxy URL"},
		{sensitive, origin.URL, "Invalid quota proxy URL"},
		{"", unreachable.URL, "Quota service is unreachable"},
	} {
		_, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: tc.account}, origin.URL, tc.global, "manual")
		if err == nil || err.Error() != tc.want {
			t.Fatal("proxy failure did not return the expected sanitized error")
		}
	}
}

func TestQuotaEndpointRetryAfter(t *testing.T) {
	when := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for _, tc := range []struct {
		header string
		delay  time.Duration
	}{
		{"", 15 * time.Minute}, {"invalid", 15 * time.Minute}, {"300", 5 * time.Minute},
		{when.Format(http.TimeFormat), time.Until(when)},
	} {
		t.Run(tc.header, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()
			_, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, server.URL, "", "manual")
			var backoff *quotaBackoff
			if !errors.As(err, &backoff) || backoff.delay > tc.delay || backoff.delay < tc.delay-time.Second {
				t.Fatalf("wrong retry interval for %q: %v", tc.header, err)
			}
		})
	}
}

func TestManualFiveHourWindows(t *testing.T) {
	now := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, provider, data string
		fiveHour, weekly     float64 // -1 when no usable window was observed
		confirmedAbsent      bool
		weeklyErr            error
	}{
		{"both Claude windows", "claude", `{"five_hour":{"utilization":100,"resets_at":"2026-12-08T09:00:00Z"},"seven_day":{"utilization":26,"resets_at":"2026-12-10T00:00:00Z"}}`, 100, 26, false, nil},
		{"Claude without a session limit", "claude", `{"five_hour":null,"seven_day":{"utilization":26,"resets_at":"2026-12-10T00:00:00Z"}}`, -1, 26, true, nil},
		{"expired Claude session", "claude", `{"five_hour":{"utilization":100,"resets_at":"2026-12-08T07:00:00Z"}}`, -1, -1, false, noWindow},
		{"invalid weekly cannot hide session", "claude", `{"five_hour":{"utilization":0,"resets_at":"2026-12-08T09:00:00Z"},"seven_day":{"utilization":"bad"}}`, 0, -1, false, invalidQuota},
		{"invalid session cannot hide weekly", "claude", `{"five_hour":{"utilization":"bad"},"seven_day":{"utilization":5,"resets_at":"2026-12-10T00:00:00Z"}}`, -1, 5, false, nil},
		{"incomplete response cannot clear session", "claude", `{}`, -1, -1, false, noWindow},
		{"incomplete Codex response cannot clear session", "codex", `{"rate_limit":{}}`, -1, -1, false, noWindow},
		{"Codex classified by length in either slot", "codex", `{"rate_limit":{"primary_window":{"used_percent":55,"limit_window_seconds":604800,"reset_after_seconds":150000},"secondary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_after_seconds":7200}}}`, 100, 55, false, nil},
		{"Codex unsupported monthly slot", "codex", `{"rate_limit":{"primary_window":{"used_percent":90,"limit_window_seconds":2592000},"secondary_window":{"used_percent":1,"limit_window_seconds":604800,"reset_after_seconds":1000}}}`, -1, 1, true, nil},
		{"malformed Codex session slot", "codex", `{"rate_limit":{"primary_window":{"used_percent":"bad","limit_window_seconds":18000},"secondary_window":{"used_percent":1,"limit_window_seconds":604800,"reset_after_seconds":1000}}}`, -1, 1, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseQuota(tc.provider, []byte(tc.data), now)
			if !errors.Is(err, tc.weeklyErr) || got == nil || !got.FiveHourAbsentAt.IsZero() != tc.confirmedAbsent {
				t.Fatalf("windows=%+v err=%v", got, err)
			}
			if tc.weekly < 0 && got.Weekly != nil || tc.weekly >= 0 && (got.Weekly == nil || got.Weekly.Used != tc.weekly) {
				t.Fatalf("weekly=%+v want used=%v", got.Weekly, tc.weekly)
			}
			if tc.fiveHour < 0 && got.FiveHour != nil || tc.fiveHour >= 0 && (got.FiveHour == nil || got.FiveHour.Used == nil || *got.FiveHour.Used != tc.fiveHour || !got.FiveHour.At.Equal(now)) {
				t.Fatalf("fiveHour=%+v want used=%v", got.FiveHour, tc.fiveHour)
			}
		})
	}
}

func TestFullQuotaFiveHourDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 8, 7, 0, 0, 0, time.UTC)
	const claudeWeek = `"seven_day":{"utilization":12,"resets_at":"2026-12-10T00:00:00Z"}`
	const codexWeek = `"primary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_after_seconds":1000}`
	for _, tc := range []struct{ provider, raw, detail string }{
		{"claude", `{` + claudeWeek + `}`, "missing"},
		{"claude", `{` + claudeWeek + `,"five_hour":null}`, "absent"},
		{"claude", `{` + claudeWeek + `,"five_hour":{"utilization":"bad"}}`, "invalid"},
		{"claude", `{` + claudeWeek + `,"five_hour":{"utilization":50,"resets_at":"2026-12-08T07:00:00Z"}}`, "stale"},
		{"codex", `{"rate_limit":{` + codexWeek + `}}`, "missing"},
		{"codex", `{"rate_limit":{` + codexWeek + `,"secondary_window":null}}`, "absent"},
		{"codex", `{"rate_limit":{` + codexWeek + `,"secondary_window":{"limit_window_seconds":18000,"used_percent":"bad"}}}`, "invalid"},
		{"codex", `{"rate_limit":{` + codexWeek + `,"secondary_window":{"limit_window_seconds":18000,"used_percent":0,"reset_after_seconds":0}}}`, "stale"},
	} {
		t.Run(tc.provider+"/"+tc.detail, func(t *testing.T) {
			w, err := parseQuota(tc.provider, []byte(tc.raw), now)
			if err != nil || w.Weekly == nil || w.Weekly.Used != 12 {
				t.Fatalf("weekly reading lost: %+v, %v", w, err)
			}
			var o observation
			applyQuotaWindows(&o, *w, "automatic")
			if got := fiveHourReading(o, now); got != tc.detail {
				t.Fatalf("got %s, want %s: %+v", got, tc.detail, o)
			}
			if tc.detail != "absent" && fiveHourCoverage(o, now) != "unknown" {
				t.Fatalf("diagnostic became a usable balance: %+v", o)
			}
			for _, prior := range []*sessionSample{
				{At: now.Add(-time.Minute), Reset: now.Add(time.Hour), Used: ptr(99)},
				{At: now.Add(-time.Hour), Reset: now.Add(time.Hour), Used: ptr(100)},
				{At: now.Add(-time.Hour), Reset: now.Add(time.Hour), Rejected: true},
			} {
				o := observation{FiveHour: prior, FiveHourSource: "passive"}
				applyQuotaWindows(&o, *w, "automatic")
				if o.FiveHour != prior || o.FiveHourSource != "passive" || !o.FiveHourAbsentAt.IsZero() {
					t.Fatalf("lost unexpired window: %+v", o)
				}
				if !confirmedFiveHour(prior, now) && fiveHourReading(o, now) != "measured" {
					t.Fatalf("diagnostic masked a fresh measurement: %+v", o)
				}
				if tc.detail == "absent" && confirmedFiveHour(prior, now) && fiveHourReading(o, now) != "absent" {
					t.Fatal("an old hold hid the latest explicit null from the diagnostic counters")
				}
			}
		})
	}
}

func TestTemporaryQuotaResponse(t *testing.T) {
	for _, tc := range []struct {
		name, retryAfter string
		status           int
		wantMin, wantMax time.Duration
	}{
		{"truncated", "", 200, 30 * time.Second, 33 * time.Second},
		{"bad hint", "later", 503, 30 * time.Second, 33 * time.Second},
		{"unavailable", "600", 503, 10 * time.Minute, 10 * time.Minute},
		{"timeout", "", 408, 30 * time.Second, 33 * time.Second},
		{"unauthorized", "", 401, 45 * time.Minute, 75 * time.Minute},
		{"rate limit", "invalid", 429, 45 * time.Minute, 75 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 200 {
					w.Header().Set("Content-Length", "1000")
				}
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, "{")
			}))
			defer server.Close()
			_, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, server.URL, "", "automatic")
			if err == nil || tc.status == 200 && !errors.Is(err, quotaUnreachable) {
				t.Fatalf("unexpected error %v", err)
			}
			r := waitingRouter("a")
			now := time.Now()
			r.record(t.Context(), "a", "automatic", nil, err, now)
			o := r.readings["a"]
			if delay := o.NextAutoRefresh.Sub(now); delay < tc.wantMin || delay > tc.wantMax {
				t.Fatalf("unexpected delay %v", delay)
			}
			if tc.status == 429 && o.RefreshAfter.Sub(now) != 15*time.Minute {
				t.Fatal("lost 429 fallback")
			}
		})
	}
}
