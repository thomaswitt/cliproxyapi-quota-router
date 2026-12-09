package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	s, err := readProvider(context.Background(), "codex", credential{AccessToken: "synthetic", AccountID: "fixture-workspace", Proxy: "direct"}, server.URL)
	if err != nil || s.Used != 10 {
		t.Fatal(s, err)
	}
}
func TestQuotaDoesNotFollowRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer target.Close()
	origin := httptest.NewServer(http.RedirectHandler(target.URL, 302))
	defer origin.Close()
	if _, err := readProvider(context.Background(), "claude", credential{AccessToken: "fixture", Proxy: "direct"}, origin.URL); err == nil {
		t.Fatal("expected error")
	}
}
