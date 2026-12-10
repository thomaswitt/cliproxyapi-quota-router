package main

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Host callbacks can contain lowercase websocket header names alongside canonical HTTP names.
func quotaHeader(headers http.Header, name string) string {
	var value string
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		if value != "" || len(values) != 1 {
			return ""
		}
		value = strings.TrimSpace(values[0])
		if value == "" {
			return ""
		}
	}
	return value
}

func weeklyResponseSample(provider string, headers http.Header, requestedAt, now time.Time) *sample {
	if len(headers) == 0 {
		return nil
	}
	var window *sample
	switch provider {
	case "claude":
		window = weeklyHeaderWindow(
			quotaHeader(headers, "anthropic-ratelimit-unified-7d-utilization"),
			quotaHeader(headers, "anthropic-ratelimit-unified-7d-reset"), true, now,
		)
	case "codex":
		for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
			if quotaHeader(headers, prefix+"window-minutes") != "10080" {
				continue
			}
			window = weeklyHeaderWindow(quotaHeader(headers, prefix+"used-percent"), quotaHeader(headers, prefix+"reset-at"), false, now)
			if window != nil {
				break
			}
		}
	}
	if window == nil {
		return nil
	}
	// Usage can arrive after a long stream or a host replay. Its arrival time
	// would make an old header look fresh and could undo a newer reserve decision.
	at := requestedAt
	if date, err := http.ParseTime(quotaHeader(headers, "date")); err == nil && !date.After(now) {
		at = date
	}
	if at.IsZero() || at.After(now) || !now.Before(at.Add(sampleTTL)) {
		return nil
	}
	window.At = at.UTC()
	return window
}

func weeklyHeaderWindow(utilization, reset string, fractional bool, now time.Time) *sample {
	if utilization == "" || reset == "" {
		return nil
	}
	used, err := strconv.ParseFloat(utilization, 64)
	if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
		return nil
	}
	if fractional {
		// 0.29 is a 29% cutoff even when binary floating-point rounds the
		// product just below 29. Provider precision is coarser than this.
		used = math.Round(min(1, used)*1e12) / 1e10
	}
	seconds, err := strconv.ParseInt(reset, 10, 64)
	if err != nil || seconds <= now.Unix() || seconds > now.Add(week+time.Minute).Unix() {
		return nil
	}

	// Providers can report utilization over 100% once an allowance is exhausted.
	return &sample{Used: min(100, used), Reset: time.Unix(seconds, 0).UTC()}
}
