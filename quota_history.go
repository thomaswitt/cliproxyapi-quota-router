package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const paceWindow = 24 * time.Hour

// Retain the observation just before the rolling cutoff for interpolation.
// Idle accounts are normally checked every 45–75 minutes.
const poolMaxGap = 90 * time.Minute
const poolHistory = week + poolMaxGap
const defaultHistoryPath = "~/.local/share/cliproxyapi/weekly-quota-router/history.db"

type seriesKey struct{ account, window string }

type pointKey struct {
	seriesKey
	bucket, reset int64
}

// Bound the backlog if the disk is unavailable.
const maxPendingPoints = 4096

type quotaHistory struct {
	team      teamCalibration
	states    quotaStateLog
	policies  map[string][]capacityPolicy
	series    map[seriesKey][]quotaPoint
	pending   map[pointKey]quotaPoint
	usage     usageHistory
	bindings  bindingHistory
	storage   string
	resumedAt time.Time
}

func newQuotaHistory() quotaHistory {
	return quotaHistory{series: make(map[seriesKey][]quotaPoint), pending: make(map[pointKey]quotaPoint), storage: "memory"}
}

func accountKey(a account) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(a.Provider+"\x00"+a.ID)))
}

// Configuration changes are serialized by lifecycle. Stop only the database
// worker on a history toggle. A pause must never interrupt the inventory loop.
func (r *router) applySettings(s settings) {
	var startup map[string]quotaState
	if s.Enabled && s.HistoryEnabled && s.HistoryPath != "" && r.config.HistoryPath == "" {
		startup = loadQuotaStates(s.HistoryPath, time.Now())
	}
	pathChanged := r.config.HistoryPath != s.HistoryPath
	resuming := r.config.HistoryPath != "" && s.Enabled && s.HistoryEnabled &&
		(pathChanged || !r.config.Enabled || !r.config.HistoryEnabled)
	if r.stopHistory != nil && (pathChanged || !s.HistoryEnabled || !s.Enabled) {
		r.mu.Lock()
		// Freeze admissions before draining the old database. The live
		// statistics and the reserve continue to use the current inventory.
		r.config.HistoryPath = ""
		if !s.HistoryEnabled {
			r.config.HistoryEnabled = false
			clear(r.trends.pending)
		}
		r.mu.Unlock()
		r.stopHistory()
		r.stopHistory = nil
	}
	r.mu.Lock()
	if pathChanged {
		r.trends = newQuotaHistory()
	}
	if resuming {
		r.trends.resumedAt = time.Now()
	}
	if !s.Enabled || !s.HistoryEnabled {
		r.trends.storage = "memory"
		clear(r.trends.pending)
		r.trends.usage = usageHistory{}
		r.trends.team = teamCalibration{}
		r.trends.bindings = bindingHistory{}
		// Keep the last in-memory checkpoint to distinguish a pre-pause
		// Retry-After from a new observation made while storage was off.
		r.trends.states.pending = nil
	} else if s.HistoryPath == "" {
		r.trends.storage = "unavailable"
	}
	now := time.Now()
	r.starting = s.Enabled && !r.config.Enabled
	r.notifyQuotaWaiters()
	r.reconfigureGrants(s)
	if !s.saveBindings() || !s.PacingObserve {
		r.pacing = pacingMonitor{}
	} else if pathChanged || !r.config.saveBindings() || !r.config.PacingObserve {
		// The coordinator publishes rolling totals. A restart or a period
		// with recording disabled must not backfill unobserved work.
		r.pacing = pacingMonitor{since: now}
	}
	r.config = s
	for id, o := range r.readings {
		o.advanceNearReserve(s.Accounts[id], now)
		r.readings[id] = o
	}
	if startup != nil {
		r.trends.states.startup = startup
		for _, a := range r.inventory {
			r.recoverQuotaState(a, now)
		}
	}
	r.noteInventoryStates(now)
	r.trends.usage.restoreTracking = s.supportsRestore()
	r.trends.usage.resumedAt = r.trends.resumedAt
	r.trends.usage.outcomes = s.BindingOutcomesSupported
	r.setHostProxyLocked(nil)
	r.mu.Unlock()
	if s.Enabled && s.HistoryEnabled && s.HistoryPath != "" && r.stopHistory == nil {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		r.stopHistory = func() { cancel(); <-done }
		go func() { defer close(done); r.persistHistory(ctx, s.HistoryPath) }()
	}
}

// Only genuine readings advance the series. Polling the dashboard and repeating
// the last observation on a timer would make missing usage look like idle time.
func (r *router) observeQuota(id string, before, after observation) {
	a, ok := r.inventory[id]
	if !ok || (before.Current == after.Current && before.FiveHour == after.FiveHour) {
		return
	}
	key := accountKey(a)
	remember := func(p quotaPoint) {
		if !p.At.Before(p.Reset) {
			return
		}
		r.trends.add(p)
		if r.config.HistoryEnabled && r.config.HistoryPath != "" && !p.At.Before(r.trends.resumedAt) {
			k := pointKey{seriesKey{key, p.Window}, historyBucket(p.At), p.Reset.UnixNano()}
			if _, exists := r.trends.pending[k]; exists || len(r.trends.pending) < maxPendingPoints {
				r.trends.pending[k] = p
			}
		}
	}
	if w := after.Current; w != nil && before.Current != w {
		remember(quotaPoint{key, "weekly", w.At, w.Reset, w.Used})
	}
	if w := after.FiveHour; w != nil && before.FiveHour != w && w.Used != nil {
		remember(quotaPoint{key, "five_hour", w.At, w.Reset, *w.Used})
	}
}

// A quota check and a response header can differ by one percentage
// point. Both pools measure net consumption across these corrections.
func sameTrend(prev, next quotaPoint) bool {
	return sameWindow(prev.Reset, next.Reset, next.At) && prev.Used-next.Used <= 1+1e-10
}

func (h *quotaHistory) add(p quotaPoint) {
	k := seriesKey{p.Account, p.Window}
	s := h.series[k]
	if n := len(s); n > 0 {
		prev := s[n-1]
		if p.At.Before(prev.At) || (p.At.Equal(prev.At) && p.Reset.Equal(prev.Reset) && p.Used <= prev.Used) {
			return
		}
		// Keep both sides of a reset. Pool measurements include prior runs
		// even though account forecasts stop at the most recent discontinuity.
		if historyBucket(p.At) == historyBucket(prev.At) &&
			(sameTrend(prev, p) || p.Window == "five_hour" && sameWindow(prev.Reset, p.Reset, p.At)) {
			s[n-1] = p
			return
		}
	}
	keep := paceWindow
	if p.Window == "weekly" {
		keep = poolHistory
	}
	for len(s) > 0 && p.At.Sub(s[0].At) > keep {
		s = s[1:]
	}
	h.series[k] = append(s, p)
}

// The writer owns SQLite. No disk I/O runs under the routing lock. Restored
// samples never populate r.readings, which is authoritative for hard reserves.
func (r *router) persistHistory(ctx context.Context, path string) {
	for {
		if err := r.writeHistory(ctx, path); err == nil {
			return
		}
		r.mu.Lock()
		r.trends.storage = "unavailable"
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (r *router) writeHistory(ctx context.Context, path string) error {
	store, err := openHistory(path)
	if err != nil {
		return err
	}
	defer store.close()
	// No writes or release tracking while paused. Discard pre-pause hints
	// on resume before a later restart can resurrect a released binding.
	r.mu.RLock()
	resumed := r.trends.resumedAt
	r.mu.RUnlock()
	if !resumed.IsZero() {
		if _, err := store.db.Exec("DELETE FROM session_bindings WHERE native IS NOT NULL AND observed_ns < ?", resumed.UnixNano()); err != nil {
			return err
		}
	}
	now := time.Now()
	points, err := store.load(now.Add(-poolHistory))
	if err != nil {
		return err
	}
	restored := newQuotaHistory()
	if err := store.loadPolicies(&restored, now); err != nil {
		return err
	}
	for _, p := range points {
		if !p.At.After(now) && (p.Window == "weekly" || now.Sub(p.At) <= paceWindow) {
			restored.add(p)
		}
	}
	refusals := store.recentRefusals(now)
	r.mu.Lock()
	for key, at := range refusals {
		r.trends.usage.noteRefusal(key, at)
	}
	for _, series := range r.trends.series {
		for _, p := range series {
			restored.add(p)
		}
	}
	r.trends.series = restored.series
	restored.mergePolicies(r.trends.policies)
	r.trends.policies = restored.policies
	r.mu.Unlock()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	bindings := time.NewTicker(2 * time.Second)
	defer bindings.Stop()
	var nextPrune time.Time
	var nextForecast time.Time
	var nextCalibration time.Time
	pacing := newPacingWriter(path)
	defer pacing.clear()
	for {
		stopping := ctx.Err() != nil
		if err := r.flushBindings(store, true); err != nil {
			return err
		}
		r.mu.Lock()
		if !r.config.HistoryEnabled {
			r.mu.Unlock()
			return nil
		}
		now = time.Now()
		r.noteInventoryStates(now)
		var forecasts []poolReading
		due := !now.Before(nextForecast)
		if due {
			forecasts = r.poolReadings(now)
		}
		states := r.trends.states.pending
		r.trends.states.pending = nil
		batch := r.trends.pending
		r.trends.pending = make(map[pointKey]quotaPoint)
		usage := r.trends.usage.nextBatch(time.Now(), stopping)
		r.mu.Unlock()
		now = time.Now()
		if len(batch) > 0 || len(states) > 0 || !now.Before(nextPrune) {
			points := make([]quotaPoint, 0, len(batch))
			for _, p := range batch {
				points = append(points, p)
			}
			if err := store.saveSnapshot(points, states, now); err != nil {
				r.mu.Lock()
				if r.trends.states.pending == nil {
					r.trends.states.pending = states
				} else {
					for k, s := range states {
						if _, ok := r.trends.states.pending[k]; !ok && len(r.trends.states.pending) < maxPendingPoints {
							r.trends.states.pending[k] = s
						}
					}
				}
				for k, p := range batch {
					if _, updated := r.trends.pending[k]; !updated && len(r.trends.pending) < maxPendingPoints {
						r.trends.pending[k] = p
					}
				}
				r.mu.Unlock()
				return err
			}
			nextPrune = now.Add(time.Hour)
		}
		if due {
			if err := store.savePools(forecasts, now); err != nil {
				return err
			}
			nextForecast = now.Truncate(5 * time.Minute).Add(5 * time.Minute)
		}
		if usage != nil {
			r.mu.RLock()
			enabled := r.config.HistoryEnabled
			registry := r.config.ProjectRegistryDir
			r.mu.RUnlock()
			if !enabled {
				return nil
			}
			usage.resolveProjects(registry, now)
			if err := store.saveUsage(usage, now); err != nil {
				return err
			}
		}
		if !stopping && !now.Before(nextCalibration) {
			// A failed estimate must not interrupt history or binding persistence.
			check, cancel := context.WithTimeout(ctx, time.Second)
			team, err := readTeamCalibration(check, store.db, now)
			cancel()
			if err == nil {
				r.mu.Lock()
				r.trends.team = team
				r.mu.Unlock()
			}
			nextCalibration = now.Truncate(15 * time.Minute).Add(15 * time.Minute)
		}
		if !stopping {
			pacing.sample(r, store, time.Now())
		}
		r.mu.Lock()
		if usage != nil {
			r.trends.usage.writing = nil
			r.trends.usage.through = usage.through
		}
		r.trends.storage = "sqlite"
		more := len(r.trends.usage.pending) > 0 || len(r.trends.usage.restores) > 0 || len(r.trends.usage.routing) > 0
		r.mu.Unlock()
		if stopping {
			if more {
				continue
			}
			return nil
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				break wait
			case <-ticker.C:
				break wait
			case <-bindings.C:
				if err := r.flushBindings(store, false); err != nil {
					return err
				}
			}
		}
	}
}

func historyPath(path string) (string, error) {
	if path == "" {
		path = defaultHistoryPath
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			// A service without a home directory can still forecast in memory.
			return "", nil
		}
		path = filepath.Join(home, path[2:])
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("history_path must be absolute or start with ~/")
	}
	return path, nil
}
