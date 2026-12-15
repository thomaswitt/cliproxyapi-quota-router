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
	series    map[seriesKey][]quotaPoint
	pending   map[pointKey]quotaPoint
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
	pathChanged := r.config.HistoryPath != s.HistoryPath
	resuming := r.config.Enabled && !r.config.HistoryEnabled && s.HistoryEnabled
	if r.stopHistory != nil && (pathChanged || !s.HistoryEnabled || !s.Enabled) {
		if !s.HistoryEnabled {
			r.mu.Lock()
			r.config.HistoryEnabled = false
			clear(r.trends.pending)
			r.mu.Unlock()
		}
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
	if !s.HistoryEnabled {
		r.trends.storage = "memory"
		clear(r.trends.pending)
	} else if s.HistoryPath == "" {
		r.trends.storage = "unavailable"
	}
	r.config = s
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

// A full quota check and a response header can differ by one percentage
// point in the same week. Keep the actual readings for the pool's net change.
func sameTrend(prev, next quotaPoint) bool {
	return sameWindow(prev.Reset, next.Reset, next.At) &&
		(next.Used >= prev.Used || next.Window == "weekly" && prev.Used-next.Used <= 1+1e-10)
}

func (h *quotaHistory) add(p quotaPoint) {
	k := seriesKey{p.Account, p.Window}
	s := h.series[k]
	if n := len(s); n > 0 {
		prev := s[n-1]
		if p.At.Before(prev.At) || (p.At.Equal(prev.At) && p.Reset.Equal(prev.Reset) && p.Used <= prev.Used) {
			return
		}
		if !sameTrend(prev, p) {
			// Pool demand still includes earlier, separate weekly runs.
			if p.Window != "weekly" {
				s = nil
			}
		} else if historyBucket(p.At) == historyBucket(prev.At) {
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
	now := time.Now()
	points, err := store.load(now.Add(-poolHistory))
	if err != nil {
		return err
	}
	restored := newQuotaHistory()
	for _, p := range points {
		if !p.At.After(now) && (p.Window == "weekly" || p.Reset.After(now) && now.Sub(p.At) <= paceWindow) {
			restored.add(p)
		}
	}
	r.mu.Lock()
	for _, series := range r.trends.series {
		for _, p := range series {
			restored.add(p)
		}
	}
	r.trends.series = restored.series
	r.mu.Unlock()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var nextPrune time.Time
	for {
		stopping := ctx.Err() != nil
		r.mu.Lock()
		if !r.config.HistoryEnabled {
			r.mu.Unlock()
			return nil
		}
		batch := r.trends.pending
		r.trends.pending = make(map[pointKey]quotaPoint)
		r.mu.Unlock()
		now = time.Now()
		if len(batch) > 0 || !now.Before(nextPrune) {
			points := make([]quotaPoint, 0, len(batch))
			for _, p := range batch {
				points = append(points, p)
			}
			err := store.save(points, now)
			r.mu.Lock()
			if err != nil {
				for k, p := range batch {
					if _, updated := r.trends.pending[k]; !updated && len(r.trends.pending) < maxPendingPoints {
						r.trends.pending[k] = p
					}
				}
				r.mu.Unlock()
				return err
			}
			r.trends.storage = "sqlite"
			r.mu.Unlock()
			nextPrune = now.Add(time.Hour)
		}
		if stopping {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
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
