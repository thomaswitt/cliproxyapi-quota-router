package main

import (
	"crypto/rand"
	"crypto/sha256"
	"regexp"
	"strings"
	"time"
)

// Keep individual deltas only until SQLite can discard replays and aggregate
// the accepted attempts. There is at most one additional batch in flight.
const maxPendingUsage = 8192

type usageKey struct {
	bucket                   int64
	provider, account, model string
}

type usageDelta struct {
	key    usageKey
	digest [sha256.Size]byte
	event  usageEvent
}

type restoreKey struct {
	bucket  int64
	account string
}

type usageBatch struct {
	retries          []retryEvent
	projects         map[[32]byte]projectRegistration
	projectsResolved bool
	projectDir       string
	outcomes         bool
	routing          map[routingKey]int64
	resumedAt        time.Time
	run              [16]byte
	seq, dropped     int64
	start, through   time.Time
	deltas           []usageDelta
	restores         map[restoreKey]int64
	restoreTracking  bool
}

type usageHistory struct {
	refusals        map[string]int64
	retryPending    map[[32]byte]retryObservation
	retries         []retryEvent
	hints           map[[32]byte]pendingHint
	requests        map[[32]byte]*requestObservation
	failures        map[[32]byte]retryFailure
	outcomes        bool
	routing         map[routingKey]int64
	selections      map[[32]byte]selectionReport
	resumedAt       time.Time
	pending         []usageDelta
	waiting         []usageDelta
	writing         *usageBatch
	run             [16]byte
	start, through  time.Time
	seq, dropped    int64
	restores        map[restoreKey]int64
	restoreTracking bool
}

// Record completed restores independently of the expiring binding snapshot.
// A late stream can finish after a subsequent selection has replaced its row.
func (h *usageHistory) recordRestore(account string, at time.Time) {
	k := restoreKey{historyBucket(at), account}
	if h.restores == nil {
		h.restores = make(map[restoreKey]int64)
	}
	if len(h.restores) >= maxPendingUsage && h.restores[k] == 0 {
		h.dropped++
		return
	}
	h.restores[k]++
}

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+-]{0,127}$`)

// Called under r.mu. Never queue a raw request, session ID or response header.
func (r *router) enqueueUsage(a account, model, requestID string, at, now time.Time, event usageEvent) {
	if !r.config.Enabled || !r.config.HistoryEnabled || r.config.HistoryPath == "" || at.Before(r.trends.resumedAt) {
		return
	}
	h := &r.trends.usage
	if at.Unix() <= now.Unix()-usageWindowSeconds || len(h.pending)+len(h.waiting) >= maxPendingUsage {
		h.dropped++
		return
	}
	if !modelName.MatchString(model) {
		model = otherModels
	}
	// Late delivery from the previous plugin must not seed a new run's
	// comparison, even if this execution was never committed to SQLite.
	if event.resume.start.Before(r.startedAt) || event.resume.end.After(at) {
		event.resume = resumeSample{}
	}
	event.completedAt = at.Unix()
	d := usageDelta{
		key:   usageKey{historyBucket(at), a.Provider, accountKey(a), strings.Clone(model)},
		event: event,
	}
	if requestID != "" {
		d.digest = sha256.Sum256([]byte(requestID))
	}
	if a.Provider == "" {
		h.waiting = append(h.waiting, d)
		return
	}
	h.pending = append(h.pending, d)
}

func inventoryByDigest(inventory map[string]account) map[string]account {
	byKey := make(map[string]account, len(inventory))
	for _, a := range inventory {
		byKey[accountKey(account{ID: a.ID})] = a
	}
	return byKey
}

// A hot reload may replay callbacks before the host's first inventory is
// ready. Only persist them once the account is confirmed to be monitored.
func (h *usageHistory) resolve(inventory map[string]account) {
	if len(h.waiting) == 0 {
		return
	}
	byKey := inventoryByDigest(inventory)
	for _, d := range h.waiting {
		if a, ok := byKey[d.key.account]; ok {
			d.key.provider, d.key.account = a.Provider, accountKey(a)
			if a.Provider == "claude" && d.event.ErrorClass == "policy_refusal" {
				h.noteRefusal(d.key.account, d.event.completedAt)
			}
			h.pending = append(h.pending, d)
		}
	}
	h.waiting = nil
}

// The writer keeps the exact same batch until commit acknowledgement. Later
// arrivals queue separately, including late reports for a bucket already saved.
func (h *usageHistory) nextBatch(now time.Time, stopping bool) *usageBatch {
	if h.writing != nil {
		return h.writing
	}
	if !stopping && len(h.pending) == 0 && len(h.retries) == 0 && len(h.restores) == 0 && len(h.routing) == 0 && !h.through.IsZero() && now.Sub(h.through) < time.Minute {
		return nil
	}
	if h.start.IsZero() {
		rand.Read(h.run[:])
		h.start = now
	}
	h.seq++
	h.writing = &usageBatch{run: h.run, seq: h.seq, start: h.start, through: now, dropped: h.dropped,
		routing: h.routing, retries: h.retries, resumedAt: h.resumedAt, outcomes: h.outcomes,
		deltas: h.pending, restores: h.restores, restoreTracking: h.restoreTracking}
	h.routing = nil
	h.retries = nil
	h.pending = nil
	h.restores = nil
	return h.writing
}
