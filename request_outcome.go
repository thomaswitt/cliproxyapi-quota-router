package main

import (
	"crypto/sha256"
	"net/http"
	"time"
)

// A credential denial ends an attempt, not necessarily the request. Keep
// the last monitored candidate even after the gate removes it from r.active.
// Consume the digest once on the host's asynchronous terminal callback.
type requestObservation struct {
	at                         time.Time
	provider, account, model   string
	firstDenial, deniedAccount string
	unresolvedDenial           bool
	rejection, final           string
}

func (r *router) observeRequest(requestID, id, model string, at time.Time) *requestObservation {
	if requestID == "" || !r.config.saveBindings() || at.Before(r.trends.resumedAt) {
		return nil
	}
	key := sha256.Sum256([]byte(requestID))
	h := &r.trends.usage
	a, ok := r.inventory[id]
	// session_affinity_provider can be "mixed" and does not establish
	// whether this is a monitored OAuth connection. Await the inventory.
	if !ok && !r.inventoryReady && id != "" {
		a = account{ID: id}
	} else if !ok || (a.Provider != "claude" && a.Provider != "codex") {
		delete(h.requests, key)
		return nil
	}
	if h.requests == nil {
		h.requests = make(map[[32]byte]*requestObservation)
	}
	previous := h.requests[key]
	if previous == nil && len(h.requests) >= maxPendingUsage {
		h.dropped++
		return nil
	}
	if !modelName.MatchString(model) {
		model = otherModels
	}
	next := &requestObservation{at: at, provider: a.Provider, account: accountKey(a), model: model}
	// A later candidate can also be rejected. Attribute the recovery once,
	// to the first veto on this request, never to a session's history flag.
	if previous != nil {
		next.firstDenial, next.deniedAccount, next.unresolvedDenial = previous.firstDenial, previous.deniedAccount, previous.unresolvedDenial
		if next.firstDenial == "" && previous.rejection != "" {
			next.firstDenial, next.deniedAccount = previous.rejection, previous.account
			next.unresolvedDenial = previous.provider == ""
		}
	}
	h.requests[key] = next
	return next
}

// A provider failure can take precedence over a later gate. Attribute a
// denial to this plugin only for a matching terminal rejection and status.
func (o *requestObservation) detail(outcome string, code int) string {
	switch outcome {
	case "succeeded":
		if o.firstDenial != "" {
			return "succeeded_after_gate"
		}
		return "succeeded"
	case "canceled", "cancelled":
		return "canceled"
	case "failed", "rejected":
		switch code {
		case http.StatusTooManyRequests:
			if outcome == "rejected" && (o.rejection == "weekly_reserve_429" || o.rejection == "weekly_exhausted_429" || o.rejection == "five_hour_429") {
				return o.rejection
			}
			return "other_429"
		case http.StatusServiceUnavailable:
			if outcome == "rejected" && o.rejection == "quota_unknown_503" {
				return o.rejection
			}
			return "other_503"
		}
		return outcome
	}
	return "unknown"
}

func (r *router) recordRequestOutcome(requestID, outcome string, code int, now time.Time) {
	key := sha256.Sum256([]byte(requestID))
	h := &r.trends.usage
	if hint, ok := h.hints[key]; ok {
		delete(h.hints, key)
		r.finishPacingHintLocked(hint, outcome, code, now)
		if outcome == "rejected" && code == http.StatusTooManyRequests {
			r.finishRetryLocked(key, hint.model, "pacing_429", now)
		} else {
			delete(h.retryPending, key)
		}
		return
	}
	o := h.requests[key]
	if o == nil {
		delete(h.retryPending, key)
		return
	}
	if o.final != "" {
		return
	}
	if !r.config.saveBindings() || o.at.Before(r.trends.resumedAt) {
		delete(h.requests, key)
		delete(h.retryPending, key)
		return
	}
	o.at, o.final = now, o.detail(outcome, code)
	if o.provider != "" {
		r.finishRequest(key, o)
	}
}

func (r *router) finishRequest(key [32]byte, o *requestObservation) {
	delete(r.trends.usage.requests, key)
	if o.provider == "claude" {
		r.finishRetryLocked(key, o.model, o.final, o.at)
	} else {
		delete(r.trends.usage.retryPending, key)
	}
	r.routeEvent(o.at, o.provider, o.account, o.model, "", "request_outcome", o.final)
	if o.final == "succeeded_after_gate" {
		if o.unresolvedDenial {
			o.deniedAccount = ""
		}
		r.routeEvent(o.at, o.provider, o.account, o.model, o.deniedAccount, "quota_recovery", o.firstDenial)
	}
}

// The first inventory can arrive during a wait or after a terminal 503.
// Resolve only confirmed accounts, preserving the original completion bucket.
func (r *router) resolveRequests(inventory map[string]account, now time.Time) {
	for key, o := range r.trends.usage.retryPending {
		if now.Sub(o.started) >= time.Hour || o.started.Before(r.trends.resumedAt) {
			delete(r.trends.usage.retryPending, key)
		}
	}
	for key, hint := range r.trends.usage.hints {
		if now.Sub(hint.at) >= time.Hour {
			delete(r.trends.usage.hints, key)
		}
	}
	var byKey map[string]account
	for key, o := range r.trends.usage.requests {
		if now.Sub(o.at) >= time.Hour {
			delete(r.trends.usage.requests, key)
			continue
		}
		if inventory == nil || o.provider != "" && !o.unresolvedDenial {
			continue
		}
		if byKey == nil {
			byKey = inventoryByDigest(inventory)
		}
		if o.unresolvedDenial {
			a, ok := byKey[o.deniedAccount]
			o.deniedAccount, o.unresolvedDenial = "", false
			if ok && (a.Provider == "claude" || a.Provider == "codex") {
				o.deniedAccount = accountKey(a)
			}
		}
		if o.provider != "" {
			continue
		}
		a, ok := byKey[o.account]
		if !ok || (a.Provider != "claude" && a.Provider != "codex") {
			delete(r.trends.usage.requests, key)
			delete(r.trends.usage.retryPending, key)
			continue
		}
		o.provider, o.account = a.Provider, accountKey(a)
		if o.final != "" {
			r.finishRequest(key, o)
		}
	}
}
