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
const fiveHours = 5 * time.Hour
const sampleTTL = 5 * time.Minute

var noWindow = errors.New("No weekly quota window")
var invalidQuota = errors.New("Invalid quota reading")
var incompleteFiveHour = fmt.Errorf("Incomplete five-hour window: %w", invalidQuota)
var expiredFiveHour = errors.New("Expired five-hour quota window")
var quotaUnreachable = errors.New("Quota service is unreachable")

type temporaryQuotaError struct {
	status int
	delay  time.Duration
}

func (e *temporaryQuotaError) Error() string {
	return fmt.Sprintf("Quota service returned HTTP %d", e.status)
}

const quotaRateLimited = "Quota service returned HTTP 429"

type sample struct {
	Used  float64   `json:"used"`
	Reset time.Time `json:"reset"`
	At    time.Time `json:"at"`
}

func (s *sample) fresh(now time.Time) bool {
	return s != nil && now.Before(s.At.Add(sampleTTL)) && now.Before(s.Reset)
}

// Traffic headers and quota checks can round the same reset one second apart.
// Neither deadline may be extended by treating them as the same window.
func sameWindow(a, b, at time.Time) bool {
	return at.Before(a) && at.Before(b) && a.Sub(b).Abs() <= time.Second
}

type credential struct {
	OrganizationType string `json:"organization_type"`
	RateLimitTier    string `json:"rate_limit_tier"`
	AccessToken      string `json:"access_token"`
	AccountID        string `json:"account_id"`
	IDToken          string `json:"id_token"`
	Proxy            string `json:"proxy_url"`
}

// A rejected session can carry its reset deadline without reporting a percentage.
type sessionSample struct {
	Used     *float64  `json:"used"`
	Reset    time.Time `json:"reset"`
	At       time.Time `json:"at"`
	Rejected bool      `json:"rejected,omitempty"`
}

func measuredSession(s *sample) *sessionSample {
	if s == nil {
		return nil
	}
	return &sessionSample{Used: &s.Used, Reset: s.Reset, At: s.At}
}

type quotaWindows struct {
	Plan              *quotaPlan
	Weekly            *sample
	FiveHour          *sessionSample
	FiveHourAbsentAt  time.Time // Only a full quota response can establish absence.
	FiveHourInvalidAt time.Time
	FiveHourMissingAt time.Time
	FiveHourStaleAt   time.Time
	fiveHourIssue     string // Diagnostics only, never merged into an observation.
}

// Count the received window before merging it with a previous reading. A
// weekly failure can accompany a perfectly usable five-hour measurement.
func (w *quotaWindows) fiveHourResult(err error) string {
	if w == nil {
		w = &quotaWindows{}
	}
	switch {
	case w.fiveHourIssue != "":
		return w.fiveHourIssue
	case w.FiveHour != nil && w.FiveHour.Rejected:
		return "rejected"
	case w.FiveHour != nil:
		return "measured"
	case !w.FiveHourAbsentAt.IsZero():
		return "absent"
	case !w.FiveHourMissingAt.IsZero():
		return "missing"
	case !w.FiveHourStaleAt.IsZero():
		return "stale"
	case !w.FiveHourInvalidAt.IsZero() || errors.Is(err, invalidQuota):
		return "invalid"
	case err != nil:
		return "failed"
	}
	return ""
}

func parseQuota(provider string, raw []byte, now time.Time) (*quotaWindows, error) {
	var weekly, session *sample
	var weeklyErr, sessionErr error
	var omitted bool
	switch provider {
	case "claude":
		// Decode windows separately: an invalid optional window must not hide a valid sibling.
		var payload struct {
			Weekly  json.RawMessage `json:"seven_day"`
			Session json.RawMessage `json:"five_hour"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, invalidQuota
		}
		weekly, weeklyErr = claudeQuotaWindow(payload.Weekly, week, now)
		session, sessionErr = claudeQuotaWindow(payload.Session, fiveHours, now)
		omitted = len(payload.Session) == 0
	case "codex":
		var payload struct {
			Rate *struct {
				Primary   json.RawMessage `json:"primary_window"`
				Secondary json.RawMessage `json:"secondary_window"`
			} `json:"rate_limit"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, invalidQuota
		}
		if payload.Rate == nil {
			return nil, noWindow
		}
		if len(payload.Rate.Primary) == 0 && len(payload.Rate.Secondary) == 0 {
			return &quotaWindows{}, noWindow
		}
		slots := []json.RawMessage{payload.Rate.Primary, payload.Rate.Secondary}
		weekly, weeklyErr = codexQuotaWindow(slots, week, now)
		session, sessionErr = codexQuotaWindow(slots, fiveHours, now)
		// Codex can put either duration in either slot. Two reported non-5h
		// slots or an explicit null establish absence; a lone weekly slot cannot.
		omitted = (len(slots[0]) == 0 || len(slots[1]) == 0) && string(slots[0]) != "null" && string(slots[1]) != "null"
	default:
		return nil, noWindow
	}
	windows := &quotaWindows{Weekly: weekly, FiveHour: measuredSession(session)}
	switch {
	case errors.Is(sessionErr, invalidQuota):
		windows.FiveHourInvalidAt = now.UTC()
		if errors.Is(sessionErr, incompleteFiveHour) {
			windows.fiveHourIssue = "partial"
		}
	case errors.Is(sessionErr, expiredFiveHour):
		windows.FiveHourStaleAt = now.UTC()
	case omitted && weeklyErr == nil:
		windows.FiveHourMissingAt = now.UTC()
	case omitted:
		windows.fiveHourIssue = "missing"
	case !omitted && errors.Is(sessionErr, noWindow):
		windows.FiveHourAbsentAt = now.UTC()
	}
	return windows, weeklyErr
}

func claudeQuotaWindow(raw json.RawMessage, length time.Duration, now time.Time) (*sample, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, noWindow
	}
	var w struct {
		Used  *float64  `json:"utilization"`
		Reset time.Time `json:"resets_at"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, invalidQuota
	}
	if length == fiveHours && (w.Used == nil) != w.Reset.IsZero() {
		return nil, incompleteFiveHour
	}
	return manualWindow(w.Used, w.Reset, length, now)
}

func codexQuotaWindow(slots []json.RawMessage, length time.Duration, now time.Time) (*sample, error) {
	resultErr := noWindow
	for _, raw := range slots {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var w struct {
			Seconds int      `json:"limit_window_seconds"`
			Used    *float64 `json:"used_percent"`
			Reset   int64    `json:"reset_at"`
			After   *int64   `json:"reset_after_seconds"`
		}
		err := json.Unmarshal(raw, &w)
		if w.Seconds > 0 && w.Seconds != int(length.Seconds()) {
			continue
		}
		if err != nil || w.Seconds <= 0 {
			resultErr = invalidQuota
			continue
		}
		var reset time.Time
		if w.Reset > 0 {
			reset = time.Unix(w.Reset, 0)
		} else if w.After != nil && *w.After >= 0 && *w.After <= int64(w.Seconds) {
			reset = now.Truncate(time.Second).Add(time.Duration(*w.After) * time.Second)
		}
		s, err := manualWindow(w.Used, reset, length, now)
		if err == nil {
			return s, nil
		}
		resultErr = err
	}
	return nil, resultErr
}

func manualWindow(used *float64, reset time.Time, length time.Duration, now time.Time) (*sample, error) {
	if used == nil || *used < 0 || *used > 100 || reset.IsZero() {
		return nil, invalidQuota
	}
	reset = reset.UTC().Truncate(time.Second)
	if length == fiveHours && !reset.After(now) {
		return nil, expiredFiveHour
	}
	if !reset.After(now) || reset.After(now.Add(length+time.Minute)) {
		return nil, invalidQuota
	}
	return &sample{Used: *used, Reset: reset, At: now.UTC()}, nil
}

// Only fixed provider URLs receive credentials. Redirects never carry bearer tokens.
func quotaURL(provider string) string {
	if provider == "claude" {
		return "https://api.anthropic.com/api/oauth/usage"
	}
	return "https://chatgpt.com/backend-api/wham/usage"
}
func fetchQuota(ctx context.Context, a refreshJob, hostProxy string) (*quotaWindows, error) {
	var stored struct {
		JSON credential `json:"json"`
	}
	if err := hostCall("host.auth.get", map[string]string{"auth_index": a.Index}, &stored); err != nil {
		return nil, err
	}
	windows, err := readProvider(ctx, a.Provider, stored.JSON, quotaURL(a.Provider), hostProxy, a.source)
	if a.Provider == "claude" {
		if windows == nil {
			windows = &quotaWindows{}
		}
		plan := claudeQuotaPlan(stored.JSON.OrganizationType, stored.JSON.RateLimitTier)
		windows.Plan = &plan
	}
	return windows, err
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

func readProvider(ctx context.Context, provider string, c credential, endpoint, hostProxy, source string) (*quotaWindows, error) {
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
	req.Header.Set("User-Agent", pluginID+"/"+pluginVersion+" ("+source+" quota refresh)")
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
		return nil, quotaUnreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode == 429 {
			return nil, &quotaBackoff{quotaRetryDelay(resp.Header.Get("Retry-After"), time.Now(), 15*time.Minute)}
		}
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
			return nil, &temporaryQuotaError{
				status: resp.StatusCode,
				delay:  quotaRetryDelay(resp.Header.Get("Retry-After"), time.Now(), 0),
			}
		}
		return nil, fmt.Errorf("Quota service returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1048577))
	if err != nil {
		return nil, quotaUnreachable
	}
	if len(raw) > 1048576 {
		return nil, invalidQuota
	}
	return parseQuota(provider, raw, time.Now())
}

func quotaRetryDelay(header string, now time.Time, fallback time.Duration) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(math.MaxInt64/int64(time.Second)))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return max(0, date.Sub(now))
	}
	return fallback
}

type quotaBackoff struct{ delay time.Duration }

func (*quotaBackoff) Error() string { return quotaRateLimited }
