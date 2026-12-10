package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const week = 7 * 24 * time.Hour
const sampleTTL = 5 * time.Minute

var noWindow = errors.New("No weekly quota window")
var invalidQuota = errors.New("Invalid quota reading")

const quotaRateLimited = "Quota service returned HTTP 429"

type sample struct {
	Used  float64   `json:"used"`
	Reset time.Time `json:"reset"`
	At    time.Time `json:"at"`
}

func (s *sample) fresh(now time.Time) bool {
	return s != nil && now.Before(s.At.Add(sampleTTL)) && now.Before(s.Reset)
}

type credential struct {
	AccessToken string `json:"access_token"`
	AccountID   string `json:"account_id"`
	IDToken     string `json:"id_token"`
	Proxy       string `json:"proxy_url"`
}

func parseQuota(provider string, raw []byte, now time.Time) (*sample, error) {
	var used *float64
	var reset time.Time
	switch provider {
	case "claude":
		var payload struct {
			Weekly *struct {
				Used  *float64  `json:"utilization"`
				Reset time.Time `json:"resets_at"`
			} `json:"seven_day"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, invalidQuota
		}
		if payload.Weekly == nil {
			return nil, noWindow
		}
		used, reset = payload.Weekly.Used, payload.Weekly.Reset
	case "codex":
		type window struct {
			Seconds int      `json:"limit_window_seconds"`
			Used    *float64 `json:"used_percent"`
			Reset   int64    `json:"reset_at"`
			After   *int64   `json:"reset_after_seconds"`
		}
		// Codex can expose the weekly window in either slot.
		var wire struct {
			Rate *struct {
				Primary   *window `json:"primary_window"`
				Secondary *window `json:"secondary_window"`
			} `json:"rate_limit"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, invalidQuota
		}
		if wire.Rate == nil {
			return nil, noWindow
		}
		for _, w := range []*window{wire.Rate.Primary, wire.Rate.Secondary} {
			if w == nil || w.Seconds != 604800 {
				continue
			}
			used = w.Used
			if w.Reset > 0 {
				reset = time.Unix(w.Reset, 0)
			} else if w.After != nil && *w.After >= 0 && *w.After <= 604800 {
				reset = now.Truncate(time.Second).Add(time.Duration(*w.After) * time.Second)
			}
			break
		}
		if reset.IsZero() && used == nil {
			return nil, noWindow
		}
	default:
		return nil, noWindow
	}
	if used == nil || *used < 0 || *used > 100 || !reset.After(now) {
		return nil, invalidQuota
	}
	return &sample{Used: *used, Reset: reset.UTC().Truncate(time.Second), At: now.UTC()}, nil
}

// Only fixed provider URLs receive credentials. Redirects never carry bearer tokens.
func quotaURL(provider string) string {
	if provider == "claude" {
		return "https://api.anthropic.com/api/oauth/usage"
	}
	return "https://chatgpt.com/backend-api/wham/usage"
}
func fetchQuota(ctx context.Context, a account, hostProxy string) (*sample, error) {
	var stored struct {
		JSON credential `json:"json"`
	}
	if err := hostCall("host.auth.get", map[string]string{"auth_index": a.Index}, &stored); err != nil {
		return nil, err
	}
	return readProvider(ctx, a.Provider, stored.JSON, quotaURL(a.Provider), hostProxy)
}

func workspaceID(c credential) string {
	if c.AccountID != "" {
		return c.AccountID
	}
	parts := strings.Split(c.IDToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			ID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Auth.ID
}

func readProvider(ctx context.Context, provider string, c credential, endpoint, hostProxy string) (*sample, error) {
	if c.AccessToken == "" {
		return nil, errors.New("Missing OAuth token")
	}
	if provider == "codex" {
		c.AccountID = workspaceID(c)
	}
	if provider == "codex" && c.AccountID == "" {
		return nil, errors.New("Missing Codex account ID")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	req.Header.Set("Accept", "application/json")
	if provider == "claude" {
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else {
		req.Header.Set("ChatGPT-Account-Id", c.AccountID)
	}
	client := http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	proxySetting := strings.TrimSpace(c.Proxy)
	if proxySetting == "" {
		proxySetting = strings.TrimSpace(hostProxy)
	}
	if proxySetting != "" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		defer tr.CloseIdleConnections()
		if strings.EqualFold(proxySetting, "direct") || strings.EqualFold(proxySetting, "none") {
			tr.Proxy = nil
		} else {
			proxy, err := url.Parse(proxySetting)
			if err != nil || proxy.Hostname() == "" || !strings.Contains("|http|https|socks5|socks5h|", "|"+proxy.Scheme+"|") {
				return nil, errors.New("Invalid quota proxy URL")
			}
			tr.Proxy = http.ProxyURL(proxy)
		}
		client.Transport = tr
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Quota service is unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode == 429 {
			return nil, &quotaBackoff{quotaRetryDelay(resp.Header.Get("Retry-After"), time.Now())}
		}
		return nil, fmt.Errorf("Quota service returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1048577))
	if err != nil || len(raw) > 1048576 {
		return nil, invalidQuota
	}
	return parseQuota(provider, raw, time.Now())
}

func quotaRetryDelay(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(now))
	}
	return 15 * time.Minute
}

type quotaBackoff struct{ delay time.Duration }

func (*quotaBackoff) Error() string { return quotaRateLimited }
