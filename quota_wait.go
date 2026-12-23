package main

import (
	"errors"
	"math"
	"math/rand/v2"
	"time"
)

const quotaWaitLimit = 10 * time.Second

// Limit the restart exception to the first inventory and quota checks. This
// is a window for selecting a policy, not an additional wait budget.
const startupQuotaWindow = 30 * time.Second

func (r *router) quotaStartup(now time.Time) bool {
	return r.config.NativeRestore && r.config.Enabled && r.config.AutoRefresh &&
		!now.Before(r.startedAt) && now.Before(r.startedAt.Add(startupQuotaWindow))
}

func (r *router) awaitingStartupReading(id string, now time.Time) bool {
	a, known := r.inventory[id]
	o := r.readings[id]
	return r.quotaStartup(now) && (known || !r.inventoryReady) && !a.Disabled && o.Current == nil &&
		!o.authPaused() && o.LastCheckSuccess.Before(r.startedAt)
}

func (o *observation) authPaused() bool {
	return !o.AuthPausedAt.IsZero()
}

func (o *observation) lastCheckDenied() bool {
	return o.LastCheckErrorClass == "authentication" && o.LastCheckError.After(o.LastCheckSuccess)
}

func (a account) renewedSince(denied, now time.Time) bool {
	return a.LastRefresh.After(denied) && !a.LastRefresh.After(now)
}

// Only the host reports a renewed login. A failed manual check can change
// LastCheckError without changing the denial that paused automatic checks.
func (o *observation) resumeAfterRenewal(a account, now time.Time) bool {
	denied := o.AuthPausedAt
	if !o.authPaused() {
		if !o.lastCheckDenied() || !o.NextAutoRefresh.After(now) || (o.Current != nil && o.Current.At.After(o.LastCheckError)) {
			return false
		}
		denied = o.LastCheckError
	}
	if !a.renewedSince(denied, now) {
		return false
	}
	o.AuthPausedAt = time.Time{}
	o.NextAutoRefresh = now
	if o.RefreshAfter.After(now) {
		o.NextAutoRefresh = o.RefreshAfter
	}
	return true
}

func nearReserve(p rule, s *sample, now time.Time) bool {
	if p.Limit == nil || *p.Limit >= 100 || s == nil || s.At.IsZero() || s.At.After(now) || !now.Before(s.Reset) ||
		p.Until != nil && sameWindow(*p.Until, s.Reset, now) {
		return false
	}
	gap := *p.Limit - s.Used
	return gap > 0 && gap <= 10
}

// Keep the earlier deadline when weekly-only traffic continues. Neither
// a near-limit reading nor a pending request can shorten provider backoff.
func (o *observation) advanceNearReserve(p rule, now time.Time) {
	if nearReserve(p, o.Current, now) && o.NextAutoRefresh.After(now.Add(30*time.Minute)) {
		o.NextAutoRefresh = now.Add(20*time.Minute + rand.N(10*time.Minute+1))
		if o.NextAutoRefresh.Before(o.RefreshAfter) {
			o.NextAutoRefresh = o.RefreshAfter
		}
	}
}

// One deadline survives credential changes. The host can complete a cancelled
// request while the original synchronous plugin callback is still running.
type quotaWait struct {
	until   time.Time
	done    chan struct{}
	first   string
	tracked bool
}

type quotaWaits struct {
	starting     bool
	quotaChanged chan struct{}
	waiting      int
	budgets      map[string]quotaWait
}

// All methods on quotaWaits run under router.mu. Wakeups only ask the caller
// to re-evaluate admission, they never grant it.
func (w *quotaWaits) notifyQuotaWaiters() {
	if w.quotaChanged != nil {
		close(w.quotaChanged)
		w.quotaChanged = nil
	}
}

func (w *quotaWaits) completeQuotaWait(requestID string) {
	if budget, ok := w.budgets[requestID]; ok {
		close(budget.done)
		delete(w.budgets, requestID)
	}
}

func (w *quotaWaits) pruneQuotaWaits(now time.Time) {
	// Normally request.complete removes these. Bound retention on a lost callback.
	for id, b := range w.budgets {
		if now.Sub(b.until) > time.Hour {
			w.completeQuotaWait(id)
		}
	}
}

// Called with r.mu held. Release it for record and traffic headers. Abort if
// the request or the selected account disappeared before admission.
func (r *router) awaitQuota(requestID, id string, meta bindingMetadata, now time.Time) (checkedAt time.Time, abort bool) {
	// Each waiting callback occupies a host thread. Refuse excess work promptly.
	if requestID == "" || id == "" || r.waiting >= 128 || !r.quotaPending(id, now) {
		return now, false
	}
	b, ok := r.budgets[requestID]
	if !ok {
		if len(r.budgets) >= 4096 {
			return now, false
		}
		if r.budgets == nil {
			r.budgets = make(map[string]quotaWait)
		}
		b = quotaWait{until: now.Add(quotaWaitLimit), done: make(chan struct{}), first: id,
			tracked: !meta.Count && r.config.saveBindings()}
		r.budgets[requestID] = b
	}
	if !now.Before(b.until) {
		return now, false
	}
	timer := time.NewTimer(time.Until(b.until))
	defer timer.Stop()
	for {
		if r.quotaChanged == nil {
			r.quotaChanged = make(chan struct{})
		}
		changed := r.quotaChanged
		r.waiting++
		r.mu.Unlock()
		select {
		case <-changed:
		case <-b.done:
		case <-timer.C:
		}
		r.mu.Lock()
		r.waiting--
		now = time.Now()
		a, exists := r.inventory[id]
		if r.budgets[requestID].done != b.done || !r.config.Enabled || a.Disabled || (r.inventoryReady && !exists) {
			return now, true
		}
		gate, _, _ := r.admission(id, meta, now)
		if gate != "unknown" || !now.Before(b.until) || !r.quotaPending(id, now) {
			return now, false
		}
	}
}

func (r *router) quotaPending(id string, now time.Time) bool {
	if !r.config.Enabled {
		return false
	}
	if !r.inventoryReady || r.hostProxy == nil {
		// During boot the first host.auth.list may race host initialization.
		// The next scan still shares the request's original deadline.
		return (r.starting && r.config.AutoRefresh && r.inventoryError == "") || r.awaitingStartupReading(id, now)
	}
	a, ok := r.inventory[id]
	if !ok || a.Disabled {
		return false
	}
	o := r.readings[id]
	if o.Refreshing {
		return true
	}
	if !r.config.AutoRefresh || o.authPaused() {
		return false
	}
	// Recheck a reset or a stale, narrow balance once. Repeated attempts
	// share the same check and must observe any scheduled retry.
	s := o.Current
	p := r.config.Accounts[id]
	if s != nil && o.NextAutoRefresh.After(now) && !o.RefreshAfter.After(now) &&
		(!now.Before(s.Reset) && o.LastCheckError.Before(s.Reset) ||
			nearReserve(p, s, now) && *p.Limit-s.Used < 5 && !s.fresh(now) && o.LastCheckError.Before(s.At)) {
		o.NextAutoRefresh = now
		r.readings[id] = o
	}
	if o.RefreshAfter.After(now) || o.NextAutoRefresh.After(now) {
		// A retrying client may arrive just before the jittered check is due.
		return o.retryStep > 0 && o.NextAutoRefresh.Sub(now) <= 5*time.Second && o.RefreshAfter.Sub(now) <= 5*time.Second
	}
	r.signalRefresh()
	return true
}

func (r *router) retrySeconds(id string, now time.Time) int {
	o := r.readings[id]
	if !r.config.AutoRefresh || o.Refreshing {
		return 5
	}
	wait := max(o.RefreshAfter.Sub(now), o.NextAutoRefresh.Sub(now))
	return min(30, max(5, int(math.Ceil(wait.Seconds()))))
}

func (o *observation) scheduleRefresh(err error, now time.Time) {
	var temporary *temporaryQuotaError
	if errors.As(err, &temporary) && temporary.delay > manualRefreshInterval {
		o.RefreshAfter = now.Add(temporary.delay)
	}
	if o.authPaused() {
		o.retryStep = 0
		o.NextAutoRefresh = time.Time{}
		return
	}
	if !errors.Is(err, quotaUnreachable) && temporary == nil {
		o.retryStep = 0
		o.NextAutoRefresh = nextRefresh(now, o.RefreshAfter)
		return
	}
	delays := [...]time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}
	delay := delays[o.retryStep]
	o.retryStep = min(o.retryStep+1, len(delays)-1)
	// Spread retries without shortening the manual cooldown or exceeding
	// five minutes. A longer provider Retry-After always wins.
	low := max(manualRefreshInterval, delay-delay/10)
	high := min(5*time.Minute, delay+delay/10)
	o.NextAutoRefresh = now.Add(low + rand.N(high-low))
	if o.NextAutoRefresh.Before(o.RefreshAfter) {
		o.NextAutoRefresh = o.RefreshAfter
	}
}
