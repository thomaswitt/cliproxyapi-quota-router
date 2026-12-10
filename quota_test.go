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
		if !errors.Is(e, tc.err) || (e == nil && s.Used != tc.used) {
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
	s, err := readProvider(context.Background(), "codex", credential{AccessToken: "synthetic", AccountID: "fixture-workspace", Proxy: "direct"}, server.URL, "")
	if err != nil || s.Used != 10 {
		t.Fatal(s, err)
	}
}
func TestQuotaDoesNotFollowRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer target.Close()
	origin := httptest.NewServer(http.RedirectHandler(target.URL, 302))
	defer origin.Close()
	if _, err := readProvider(context.Background(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, origin.URL, ""); err == nil {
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
			s, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: tc.account}, origin.URL, tc.global)
			if err != nil || s.Used != tc.want {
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
		_, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: tc.account}, origin.URL, tc.global)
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
			_, err := readProvider(t.Context(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, server.URL, "")
			var backoff *quotaBackoff
			if !errors.As(err, &backoff) || backoff.delay > tc.delay || backoff.delay < tc.delay-time.Second {
				t.Fatalf("wrong retry interval for %q: %v", tc.header, err)
			}
		})
	}
}
