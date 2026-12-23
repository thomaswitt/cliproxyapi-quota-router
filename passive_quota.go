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

// Partial traffic headers explain missing measurements, but have no effect on
// the stored window. A failed request with no headers had no response to inspect.
func (u usageRecord) fiveHourHeaders(w quotaWindows) string {
	if nonQuotaFailure(u) {
		return "failed"
	}
	if detail := w.fiveHourResult(nil); detail != "" {
		return detail
	}
	if u.Failed && len(u.ResponseHeaders) == 0 {
		return "failed"
	}
	const prefix = unified + "5h-"
	detail := "missing"
	for name := range u.ResponseHeaders {
		if strings.EqualFold(name, prefix+"utilization") || strings.EqualFold(name, prefix+"reset") || strings.EqualFold(name, prefix+"status") {
			if quotaHeader(u.ResponseHeaders, name) == "" {
				return "invalid"
			}
			detail = "partial"
		}
	}
	return detail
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
	if at.IsZero() || at.After(now) {
		return quotaWindows{}
	}
	var windows quotaWindows
	switch provider {
	case "claude":
		const weekly = "anthropic-ratelimit-unified-7d-"
		windows.Weekly = headerWindow(quotaHeader(headers, weekly+"utilization"), quotaHeader(headers, weekly+"reset"), true, week, at, now)
		const session = unified + "5h-"
		rejected := strings.EqualFold(quotaHeader(headers, session+"status"), "rejected")
		windows.readSessionHeaders(quotaHeader(headers, session+"utilization"), quotaHeader(headers, session+"reset"), true, rejected, at, now)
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
					windows.readSessionHeaders(used, reset, false, false, at, now)
				}
			}
		}
	}
	if !now.Before(at.Add(sampleTTL)) {
		if windows.FiveHour != nil || !windows.FiveHourStaleAt.IsZero() {
			return quotaWindows{FiveHourStaleAt: at.UTC()}
		}
		return quotaWindows{}
	}
	return windows
}

func (w *quotaWindows) readSessionHeaders(used, reset string, fractional, rejected bool, at, now time.Time) {
	// Traffic often carries only part of the window. It cannot establish
	// absence or an omitted field in a full quota response.
	if reset == "" || used == "" && !rejected {
		return
	}
	w.FiveHour = measuredSession(headerWindow(used, reset, fractional, fiveHours, at, now))
	if rejected {
		if until := headerReset(reset, fiveHours, now); !until.IsZero() {
			if w.FiveHour == nil {
				w.FiveHour = &sessionSample{Reset: until, At: at.UTC()}
			}
			w.FiveHour.Rejected = true
		}
	}
	if w.FiveHour == nil {
		if seconds, err := strconv.ParseInt(reset, 10, 64); err == nil && seconds > 0 && seconds <= now.Unix() {
			w.FiveHourStaleAt = at.UTC()
		} else {
			w.FiveHourInvalidAt = at.UTC()
		}
	}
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
