package main

import (
	"errors"
	"math"
	"math/rand/v2"
	"time"
)

const quotaWaitLimit = 10 * time.Second

// One deadline survives credential changes. The host can complete a cancelled
// request while the original synchronous plugin callback is still running.
type quotaWait struct {
	until time.Time
	done  chan struct{}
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
func (r *router) awaitQuota(requestID, id string, now time.Time) (checkedAt time.Time, abort bool) {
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
		b = quotaWait{until: now.Add(quotaWaitLimit), done: make(chan struct{})}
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
		gate, _ := decision(r.config.Accounts[id], r.readings[id].Current, now)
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
		return r.starting && r.config.AutoRefresh && r.inventoryError == ""
	}
	a, ok := r.inventory[id]
	if !ok || a.Disabled {
		return false
	}
	o := r.readings[id]
	if o.Refreshing {
		return true
	}
	if !r.config.AutoRefresh {
		return false
	}
	// A weekly reset can happen before the next hourly check. Only advance
	// that check if we have not already tried to read the new window.
	if o.Current != nil && !now.Before(o.Current.Reset) && o.LastCheckError.Before(o.Current.Reset) &&
		o.NextAutoRefresh.After(now) && !o.RefreshAfter.After(now) {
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
	if !errors.Is(err, quotaUnreachable) && !errors.As(err, &temporary) {
		o.retryStep = 0
		o.NextAutoRefresh = nextRefresh(now, o.RefreshAfter)
		return
	}
	if temporary != nil && temporary.delay > manualRefreshInterval {
		o.RefreshAfter = now.Add(temporary.delay)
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
