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

func responseQuotaWindows(provider string, headers http.Header, requestedAt, now time.Time) quotaWindows {
	if len(headers) == 0 {
		return quotaWindows{}
	}
	// Usage can arrive after a long stream or a host replay. Its arrival time
	// would make an old header look fresh and could undo a newer reserve decision.
	at := requestedAt
	if date, err := http.ParseTime(quotaHeader(headers, "date")); err == nil && !date.After(now) {
		at = date
	}
	if at.IsZero() || at.After(now) || !now.Before(at.Add(sampleTTL)) {
		return quotaWindows{}
	}
	var windows quotaWindows
	switch provider {
	case "claude":
		claudeWindow := func(prefix string, length time.Duration) *sample {
			return headerWindow(quotaHeader(headers, prefix+"utilization"), quotaHeader(headers, prefix+"reset"), true, length, at, now)
		}
		windows.Weekly = claudeWindow("anthropic-ratelimit-unified-7d-", week)
		const session = "anthropic-ratelimit-unified-5h-"
		windows.FiveHour = measuredSession(claudeWindow(session, fiveHours))
		if strings.EqualFold(quotaHeader(headers, session+"status"), "rejected") {
			reset := headerReset(quotaHeader(headers, session+"reset"), fiveHours, now)
			if !reset.IsZero() {
				if windows.FiveHour == nil {
					windows.FiveHour = &sessionSample{Reset: reset, At: at.UTC()}
				}
				windows.FiveHour.Rejected = true
			}
		}
	case "codex":
		for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
			used, reset := quotaHeader(headers, prefix+"used-percent"), quotaHeader(headers, prefix+"reset-at")
			switch quotaHeader(headers, prefix+"window-minutes") {
			case "10080":
				if windows.Weekly == nil {
					windows.Weekly = headerWindow(used, reset, false, week, at, now)
				}
			case "300":
				if windows.FiveHour == nil {
					if reset == "" {
						// Relative deadlines start at the upstream response, not callback delivery.
						seconds, err := strconv.ParseUint(quotaHeader(headers, prefix+"reset-after-seconds"), 10, 32)
						if err == nil && seconds <= uint64(fiveHours.Seconds()) {
							reset = strconv.FormatInt(at.Unix()+int64(seconds), 10)
						}
					}
					windows.FiveHour = measuredSession(headerWindow(used, reset, false, fiveHours, at, now))
				}
			}
		}
	}
	return windows
}

func headerWindow(utilization, reset string, fractional bool, length time.Duration, at, now time.Time) *sample {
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
	until := headerReset(reset, length, now)
	if until.IsZero() {
		return nil
	}
	// Providers can report utilization over 100% once an allowance is exhausted.
	return &sample{Used: min(100, used), Reset: until, At: at.UTC()}
}

func headerReset(value string, length time.Duration, now time.Time) time.Time {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds <= now.Unix() || seconds > now.Add(length+time.Minute).Unix() {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}
