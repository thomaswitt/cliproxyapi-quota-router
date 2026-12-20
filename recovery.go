package main

import (
	"crypto/sha256"
	"strings"
	"time"
)

// Only the diagnostic counters distinguish why a current reading is missing.
// The forecast and routing continue to use measured / absent / unknown.
func fiveHourReading(o observation, now time.Time) string {
	if coverage := fiveHourCoverage(o, now); coverage != "unknown" {
		return coverage
	}
	var latest time.Time
	reason := "unknown"
	check := func(at time.Time, detail string) {
		if at.After(latest) && !at.After(now) {
			latest, reason = at, detail
		}
	}
	if h := o.FiveHour; h != nil {
		check(h.At, "stale")
	}
	check(o.FiveHourAbsentAt, "stale")
	if now.Before(o.FiveHourNullAt.Add(sampleTTL)) {
		check(o.FiveHourNullAt, "absent")
	} else {
		check(o.FiveHourNullAt, "stale")
	}
	check(o.FiveHourInvalidAt, "invalid")
	check(o.FiveHourMissingAt, "missing")
	check(o.FiveHourStaleAt, "stale")
	return reason
}

// Capture evidence at the first gate, before an on-demand check can make the
// reading look fresher than it was. A host retry is another candidate attempt.
func (r *router) recordCoverage(id, model string, now time.Time) {
	a, ok := r.inventory[id]
	if !ok {
		return
	}
	o, key := r.readings[id], accountKey(a)
	r.routeEvent(now, a.Provider, key, model, "", "five_hour_reading", fiveHourReading(o, now))
	p := r.config.Accounts[id]
	if p.Limit == nil || *p.Limit <= 0 || *p.Limit >= 100 {
		return
	}
	s := o.Current
	age := "missing"
	switch {
	case s == nil || s.At.IsZero() || s.At.After(now) || !now.Before(s.Reset):
	case s.fresh(now):
		age = "under_5m"
	case now.Sub(s.At) < time.Hour:
		age = "5m_to_1h"
	default:
		age = "at_least_1h"
	}
	r.routeEvent(now, a.Provider, key, model, "", "reserve_reading", age)
}

// Only the final host callback establishes success. A later fallback after
// an unresolved wait is not evidence that waiting rescued the request.
func (r *router) recordWait(w quotaWait, a attempt, outcome, model string, now time.Time) {
	if !w.tracked || w.until.Add(-quotaWaitLimit).Before(r.trends.resumedAt) {
		return
	}
	account := r.inventory[w.first]
	if a.ID != "" {
		account, model = r.inventory[a.ID], a.Model
	}
	detail := "unknown"
	switch outcome {
	case "succeeded":
		if a.afterWait {
			detail = "succeeded"
		} else if a.ID != "" && a.ID != w.first {
			detail = "fallback_succeeded"
		}
	case "failed", "rejected":
		detail = outcome
	case "canceled", "cancelled":
		detail = "canceled"
	}
	r.routeEvent(now, account.Provider, accountKey(account), model, "", "quota_wait", detail)
}

type retryFailure struct {
	completed time.Time
	class     string
	attempt   [32]byte
}

// A trace identifies one inbound request, not the session's next turn.
// Only correlate successive executions with a known ordering. Keep the
// digest in this recording run and store only the previous error class.
func (h *usageHistory) retryEvidence(provider string, u usageRecord, at time.Time) string {
	if u.TraceID == "" || len(u.TraceID) > 64 || u.RequestID == "" || u.Model == "" ||
		u.RequestedAt.IsZero() || u.RequestedAt.After(at) || u.RequestedAt.Before(h.resumedAt) ||
		len(u.Model) > 256 || len(u.SessionID) > 1024 || strings.ContainsRune(u.TraceID+u.Model, 0) {
		return ""
	}
	key := sha256.Sum256([]byte(provider + "\x00" + u.TraceID + "\x00" + u.Model + "\x00" + u.SessionID))
	last, ok := h.failures[key]
	if u.Failed {
		if ok && !at.After(last.completed) {
			return ""
		}
		if u.policyRefusal() {
			delete(h.failures, key)
			return ""
		}
		if h.failures == nil {
			h.failures = make(map[[32]byte]retryFailure)
		}
		if len(h.failures) >= maxPendingUsage && !ok {
			return ""
		}
		h.failures[key] = retryFailure{at, failureClass(u.Failure.StatusCode), sha256.Sum256([]byte(u.RequestID))}
		return ""
	}
	if !ok || u.RequestedAt.Before(last.completed) || last.attempt == sha256.Sum256([]byte(u.RequestID)) {
		return ""
	}
	delete(h.failures, key)
	if u.RequestedAt.Sub(last.completed) > time.Minute {
		return ""
	}
	return last.class
}
