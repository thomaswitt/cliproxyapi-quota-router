package main

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

type pacingAlias struct{ Name, Alias string }

type pacingHold struct {
	Model   string    `json:"model"`
	Reason  string    `json:"reason"`
	RetryAt time.Time `json:"retry_at"`
}

type pacingSignal struct {
	pacingHold
	index   string
	started time.Time
}

type pacingKey struct{ account, model string }

type pacingHolds struct {
	ready   bool
	aliases map[string]bool
	scanned time.Time
	catalog []account
	signals map[pacingKey]pacingSignal
}

type pacingPool struct {
	Known, Blocked, Conflict bool
	RetryAt                  time.Time
	Reason                   string
	canHint                  bool
	hintAt                   time.Time
}

func (h *pacingHolds) observeAliases(aliases map[string][]pacingAlias, prefixed, valid bool) {
	h.ready = valid && !prefixed
	h.aliases = make(map[string]bool)
	for _, entries := range aliases {
		for _, entry := range entries {
			h.aliases[strings.ToLower(entry.Name)] = true
			h.aliases[strings.ToLower(entry.Alias)] = true
		}
	}
}

// Include unmonitored credentials in the proof. A matching API key or another
// provider could still serve the request, even if every OAuth account is blocked.
func (r *router) observePacingInventoryLocked(list []account, models map[string][]string, now time.Time) {
	h := &r.holds
	for key, s := range h.signals {
		a, ok := r.inventory[key.account]
		if !ok || a.Disabled || a.Index != s.index || !slices.Contains(a.Models, key.model) ||
			(!s.RetryAt.Add(time.Minute).After(now) && now.Sub(s.started) > sampleTTL) {
			delete(h.signals, key)
		}
	}
	h.scanned, h.catalog = time.Time{}, nil
	if len(list) != len(models) || len(list) > 256 {
		return
	}
	seen := make(map[string]bool)
	for _, a := range list {
		names, ok := models[a.ID]
		if !ok || a.ID == "" || seen[a.ID] || !a.Disabled && len(names) == 0 {
			return
		}
		seen[a.ID] = true
		h.catalog = append(h.catalog, account{ID: a.ID, Index: a.Index, Provider: a.Provider, Disabled: a.Disabled, Models: names})
	}
	h.scanned = now
}

const unified = "anthropic-ratelimit-unified-"

// A rejected window on a login, validation or spending error is not
// evidence for delaying other requests, even on a different model.
func nonQuotaFailure(u usageRecord) bool {
	if status := u.Failure.StatusCode; status >= 400 && status != http.StatusTooManyRequests {
		return true
	}
	if !u.Failed && u.Failure.StatusCode == 0 {
		return false
	}
	headers := u.ResponseHeaders
	for k := range headers {
		if strings.EqualFold(k, "x-should-retry") && !strings.EqualFold(quotaHeader(headers, k), "true") {
			return true
		}
	}
	claim := strings.ToLower(quotaHeader(headers, unified+"representative-claim"))
	return strings.Contains(claim, "overage") || strings.EqualFold(quotaHeader(headers, unified+"overage-status"), "rejected")
}

// A 429 alone can indicate spending, authorization or other non-retryable
// errors. Only explicit provider rejections with bounded resets establish a hold.
func rejectedModel(u usageRecord, now time.Time) pacingHold {
	headers := u.ResponseHeaders
	var hold pacingHold
	if u.Failure.StatusCode != http.StatusTooManyRequests || !now.Before(u.RequestedAt.Add(sampleTTL)) {
		return hold
	}
	window := func(prefix, reason string, length time.Duration) {
		if !strings.EqualFold(quotaHeader(headers, unified+prefix+"status"), "rejected") {
			return
		}
		reset := headerReset(quotaHeader(headers, unified+prefix+"reset"), length, now)
		if reset.After(hold.RetryAt) {
			hold = pacingHold{Model: u.Model, Reason: reason, RetryAt: reset}
		}
	}
	window("5h-", "five_hour", fiveHours)
	window("7d-", "weekly", week)
	switch quotaHeader(headers, unified+"overage-disabled-reason") {
	case "team_daily_limit_reached":
		window("", "team_daily", 24*time.Hour)
	case "":
		window("", "model", week)
	}
	// Match the host's latest-deadline rule, even before its next inventory
	// refresh. Retry-After alone does not establish a quota rejection.
	if hold.Reason != "" {
		for name := range headers {
			if !strings.EqualFold(name, "Retry-After") {
				continue
			}
			at := u.RequestedAt.Add(u.Latency)
			if at.After(now) || u.Latency < 0 {
				at = now
			}
			until := providerRetryAt(quotaHeader(headers, name), at)
			if until.IsZero() || until.Sub(now) > week+time.Hour {
				return pacingHold{}
			}
			hold.extend("model", until)
			break
		}
	}
	return hold
}

func providerRetryAt(value string, at time.Time) time.Time {
	if delay := quotaRetryDelay(value, at, -1); delay >= 0 {
		return at.Add(delay)
	}
	// CLIProxyAPI also accepts fractional seconds and RFC 3339 dates.
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 && seconds <= (week+time.Hour).Seconds() {
		return at.Add(time.Duration(seconds * float64(time.Second)))
	}
	deadline, _ := time.Parse(time.RFC3339, value)
	return deadline
}

// Order each model by request start. The Date of an earlier successful stream
// can be later than a rejection already received for that same window.
func (r *router) observePacingUsageLocked(a account, u usageRecord, now time.Time) quotaWindows {
	if a.Provider == "claude" && nonQuotaFailure(u) {
		return quotaWindows{}
	}
	w := responseQuotaWindows(a.Provider, u.ResponseHeaders, u.RequestedAt, now)
	if a.Provider != "claude" {
		return w
	}
	o := r.readings[a.ID]
	if h := o.FiveHour; confirmedFiveHour(h, now) && w.FiveHour != nil &&
		!u.RequestedAt.After(h.At) && sameWindow(h.Reset, w.FiveHour.Reset, now) && !confirmedFiveHour(w.FiveHour, now) {
		w.FiveHour = nil
	}
	if !u.Generate || !pacingModel(u.Model) || !slices.Contains(a.Models, u.Model) ||
		u.RequestedAt.IsZero() || u.RequestedAt.After(now) || u.RequestedAt.Before(r.startedAt) {
		return w
	}
	key := pacingKey{a.ID, u.Model}
	last := r.holds.signals[key]
	if u.RequestedAt.Before(last.started) || (u.RequestedAt.Equal(last.started) && !u.Failed) {
		if last.Reason == "five_hour" && w.FiveHour != nil && sameWindow(w.FiveHour.Reset, last.RetryAt, now) {
			w.FiveHour = nil
		}
		return w
	}
	// Keep a short watermark for a successful start to prevent a delayed
	// failed callback from reinstating its superseded model hold.
	next := pacingSignal{index: a.Index, started: u.RequestedAt}
	if u.Failed {
		next.pacingHold = rejectedModel(u, now)
	}
	if u.Alias != "" && u.Alias != u.Model || u.Failed && next.Reason == "" {
		until := u.RequestedAt.Add(sampleTTL)
		if last.RetryAt.After(until) {
			until = last.RetryAt
		}
		next.pacingHold = pacingHold{Model: u.Model, Reason: "unknown", RetryAt: until}
	}
	if r.holds.signals == nil {
		r.holds.signals = make(map[pacingKey]pacingSignal)
	}
	r.holds.signals[key] = next
	return w
}

// CLIProxyAPI adds jitter to the provider's deadline. A matching host
// timestamp can extend a live hold, never establish or revive one.
func (a account) retryWithGrace(reset, now time.Time) time.Time {
	if reset.After(now) && a.NextRetry.After(reset) && a.NextRetry.Sub(reset) <= time.Minute {
		return a.NextRetry
	}
	return reset
}

func (r *router) modelHoldLocked(a account, model string, now time.Time) pacingHold {
	s := r.holds.signals[pacingKey{a.ID, model}]
	h := s.pacingHold
	if !h.RetryAt.After(now) {
		return pacingHold{}
	}
	// An authoritative reading can establish a new window before an
	// older estimated deadline. A daily hold is independent of both.
	o := r.readings[a.ID]
	if h.Reason == "five_hour" && (o.FiveHourAbsentAt.After(s.started) ||
		o.FiveHour != nil && o.FiveHour.At.After(s.started) && o.FiveHour.Reset.Sub(h.RetryAt).Abs() > time.Second) ||
		h.Reason == "weekly" && o.Current != nil && o.Current.At.After(s.started) && o.Current.Reset.Sub(h.RetryAt).Abs() > time.Second {
		return pacingHold{}
	}
	h.RetryAt = a.retryWithGrace(h.RetryAt, now)
	return h
}

func (r *router) modelHoldsLocked(id string, now time.Time) []pacingHold {
	a := r.inventory[id]
	var holds []pacingHold
	for _, model := range a.Models {
		if h := r.modelHoldLocked(a, model, now); h.Reason != "" && h.Reason != "unknown" {
			holds = append(holds, h)
		}
	}
	return holds
}

func (r *router) pacingPoolLocked(model string, now time.Time) pacingPool {
	h := &r.holds
	if !r.config.Enabled || !r.inventoryReady || r.inventoryError != "" || r.hostProxy == nil ||
		!pacingModel(model) || !h.ready || h.aliases[strings.ToLower(model)] ||
		h.scanned.After(now) || now.Sub(h.scanned) > 12*time.Second {
		return pacingPool{}
	}
	p := pacingPool{Blocked: true, canHint: true}
	for _, entry := range h.catalog {
		if entry.Disabled {
			continue
		}
		// The host's ClientSupportsModel trims and folds case. A different
		// spelling could serve the request, but has no exact hold evidence.
		exact := false
		for _, id := range entry.Models {
			if strings.EqualFold(strings.TrimSpace(id), model) {
				if id != model {
					return pacingPool{}
				}
				exact = true
			}
		}
		if entry.Provider != "claude" {
			if exact {
				return pacingPool{}
			}
			continue
		}
		a, ok := r.inventory[entry.ID]
		if !ok || a.Index != entry.Index || a.Disabled || a.Provider != "claude" {
			return pacingPool{}
		}
		policy, o := r.config.Accounts[a.ID], r.readings[a.ID]
		gate, override := decision(policy, o.Current, now)
		if !(row{account: a, Policy: policy, Override: override}).inPool() {
			continue
		}
		if !exact {
			p.Conflict = true
			continue
		}
		hold := r.modelHoldLocked(a, model, now)
		if hold.Reason == "unknown" || gate == "unknown" {
			return pacingPool{}
		}
		// A full balance from another model can inform the coordinator,
		// but must never extend this worker's sleep. Only an enforced
		// reserve or a rejection of this exact model proves a deadline.
		proven := hold
		if gate == "limit" && o.Current != nil {
			proven.extend("reserve", o.Current.Reset)
		}
		if override || !proven.RetryAt.After(now) {
			p.canHint = false
		} else if p.hintAt.IsZero() || proven.RetryAt.Before(p.hintAt) {
			p.hintAt = proven.RetryAt
		}
		var covered pacingHold
		if full := o.Current; full != nil && !full.At.After(now) && full.Reset.After(now) {
			if full.Used >= 100 || gate == "limit" {
				reason := "reserve"
				if full.Used >= 100 {
					reason = "weekly"
				}
				covered.extend(reason, full.Reset)
			}
		}
		if o.WeeklyBlockedUntil.After(now) {
			covered.extend("weekly", o.WeeklyBlockedUntil)
		}
		if confirmedFiveHour(o.FiveHour, now) {
			covered.extend("five_hour", o.FiveHour.Reset)
		}
		covered.RetryAt = a.retryWithGrace(covered.RetryAt, now)
		if hold.RetryAt.After(covered.RetryAt) || a.NextRetry.After(now) && a.NextRetry.After(covered.RetryAt) ||
			a.Unavailable && !covered.RetryAt.After(now) {
			p.Conflict = true
		}
		hold.extend(covered.Reason, covered.RetryAt)
		if hold.Reason != "" && a.NextRetry.After(hold.RetryAt) {
			return pacingPool{}
		}
		p.Known = true
		if hold.Reason == "" {
			p.Blocked = false
			continue
		}
		if p.RetryAt.IsZero() || hold.RetryAt.Before(p.RetryAt) {
			p.RetryAt, p.Reason = hold.RetryAt, hold.Reason
		}
	}
	if !p.Known || !p.Blocked {
		return pacingPool{Known: p.Known, Conflict: p.Conflict}
	}
	return p
}

func (h *pacingHold) extend(reason string, until time.Time) {
	if until.After(h.RetryAt) {
		h.Reason, h.RetryAt = reason, until
	}
}
