package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// These are the selector's actual routing dimensions, before any upstream
// model aliasing. Keep only the digest beyond the interceptor call.
type bindingMetadata struct {
	reserveKeep int
	ID          string `json:"selected_auth_id"`
	Provider    string `json:"session_affinity_provider"`
	Model       string `json:"session_affinity_model"`
	Scope       string `json:"caller_scope"`
	Session     string `json:"canonical_session_id"`
	Pin         string `json:"pinned_auth_id"`
	Prefix      string `json:"lcp_affinity_session_id"`
	Count       bool   `json:"_count_tokens_operation"`
	Failover    bool   `json:"cross_account_failover"`
	Bound       *bool  `json:"local_affinity_bound"`
	Restored    bool   `json:"local_affinity_restored"`
}

func (m bindingMetadata) key() [32]byte {
	provider := strings.ToLower(strings.TrimSpace(m.Provider))
	model := strings.TrimSpace(m.Model)
	if i := strings.LastIndex(model, "("); i > 0 && strings.HasSuffix(model, ")") {
		if base := strings.TrimSpace(model[:i]); base != "" {
			model = base
		}
	}
	scope := strings.TrimSpace(m.Scope)
	return sha256.Sum256([]byte("weekly-quota-router:v1\x00" + scope + "\x00" + provider + "\x00" + model + "\x00" + m.Session))
}

func (s settings) saveBindings() bool {
	return s.Enabled && s.HistoryEnabled && s.HistoryPath != ""
}

func (s settings) supportsRestore() bool {
	return s.NativeRestore || s.BindingRestoreStart > 0
}

// Called under r.mu. A transient failover can use another account without
// moving the binding. Older hosts cannot disambiguate these cases.
func (r *router) bindingForAttempt(m bindingMetadata, id string, now time.Time) bindingPoint {
	if r.config.NativeRestore || !r.config.saveBindings() || m.Pin != "" || m.Prefix != "" || m.Count || m.Session == "" || len(m.Session) > 256 ||
		strings.TrimSpace(m.Model) == "" || strings.ContainsRune(m.Session+m.Scope+m.Provider+m.Model, 0) {
		return bindingPoint{}
	}
	k := m.key()
	restored := m.Restored && m.Bound != nil && *m.Bound && r.config.BindingRestoreStart > 0
	a, ok := r.inventory[id]
	if !ok && !r.inventoryReady && restored {
		// The first native pick can beat the asynchronous inventory scan.
		// Accept only the account and provider already matched in restoreBinding.
		hint := r.restore.points[k]
		a = account{ID: id, Provider: hint.restoreProvider}
		ok = a.Provider != "" && hint.Account == accountKey(a)
	}
	if !ok || a.Disabled || (m.Provider != "mixed" && m.Provider != a.Provider) || !r.config.routingEnabled(a.Provider) {
		return bindingPoint{}
	}
	if m.Failover && (m.Bound == nil || !*m.Bound) {
		return bindingPoint{}
	}
	delete(r.restore.points, k)
	if m.Bound != nil && !*m.Bound {
		return bindingPoint{}
	}
	point := bindingPoint{Key: k, Account: accountKey(a), At: now, Restored: restored}
	if restored {
		point.restoreProvider = a.Provider
	}
	return point
}

// Order by selection time. Long streams may finish after a later rebind.
func (r *router) saveBinding(p bindingPoint, accepted bool) {
	if p.At.IsZero() || !r.config.saveBindings() || p.At.Before(r.trends.resumedAt) {
		return
	}
	if !accepted {
		p.Account = ""
		p.Restored = false
	}
	r.trends.bindings.put(p)
}

func (r *router) countRestore(p bindingPoint, now time.Time) {
	if p.Restored && r.restore.matches != nil {
		r.restore.matches[p.restoreProvider]++
		if r.config.saveBindings() && !p.At.Before(r.trends.resumedAt) {
			r.trends.usage.recordRestore(p.Account, now)
		}
	}
}

type bindingRestore struct {
	hostStart   time.Time
	sequence    uint64
	before      map[[32]byte]bindingPoint
	initialized bool
	failed      bool
	points      map[[32]byte]bindingPoint
	matches     map[string]uint64
}

// Schema 16 supplies the host start at lookup time. The older local patch
// supplies it at registration. Never restore this host's own decisions.
func (r *router) prepareRestore(s settings) {
	r.mu.Lock()
	enabled := s.saveBindings() && s.supportsRestore()
	if enabled && r.restore.matches == nil {
		r.restore.matches = make(map[string]uint64)
	}
	if !enabled || r.restore.initialized {
		if !enabled || r.config.HistoryPath != s.HistoryPath {
			r.restore.points = nil
			r.restore.before = nil
		}
		r.restore.initialized = true
		r.mu.Unlock()
		return
	}
	r.restore.initialized = true
	r.mu.Unlock()

	points, err := loadSessionBindings(s.HistoryPath, time.Now())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restore.failed = err != nil
	r.restore.points = make(map[[32]byte]bindingPoint, len(points))
	r.restore.before = make(map[[32]byte]bindingPoint, len(points))
	for _, p := range points {
		if s.NativeRestore != (p.Native != nil) || !s.NativeRestore && p.At.UnixNano() >= s.BindingRestoreStart {
			continue
		}
		r.restore.points[p.Key] = p
		r.restore.before[p.Key] = p
	}
}

type bindingRestoreRequest struct {
	Key        string              `json:"key"`
	TTL        int64               `json:"ttl_seconds"`
	Candidates []affinityCandidate `json:"candidates"`
}

// Only the native selector can establish a binding. A miss or an ineligible
// candidate falls through to the normal selection path.
func (r *router) restoreBinding(req bindingRestoreRequest, now time.Time) affinityReply {
	var key [32]byte
	if req.TTL <= 0 || len(req.Key) != hex.EncodedLen(len(key)) {
		return affinityReply{}
	}
	if _, err := hex.Decode(key[:], []byte(req.Key)); err != nil {
		return affinityReply{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.restore.points[key]
	if !ok || !r.config.saveBindings() || r.config.BindingRestoreStart == 0 {
		return affinityReply{}
	}
	ttl := time.Duration(min(req.TTL, int64(bindingTTL/time.Second))) * time.Second
	return r.eligibleBinding(p, req.Candidates, now, p.At.Add(ttl))
}

func (r *router) eligibleBinding(p bindingPoint, candidates []affinityCandidate, now, expires time.Time) affinityReply {
	key := p.Key
	if now.Before(p.At) || !now.Before(expires) {
		delete(r.restore.before, key)
		r.restoreEvent(now, p, "expired")
		delete(r.restore.points, key)
		return affinityReply{}
	}
	reason := "ineligible"
	for _, c := range candidates {
		if c.ID == "" || !r.config.routingEnabled(c.Provider) {
			continue
		}
		a := account{ID: c.ID, Provider: c.Provider}
		if accountKey(a) != p.Account {
			continue
		}
		if current, known := r.inventory[c.ID]; known {
			if current.Provider != c.Provider {
				break
			}
			a = current
		} else if r.inventoryReady {
			break
		}
		r.recoverQuotaState(a, now)
		row := r.forecastRowLocked(a, now)
		missing := row.Gate == "unknown"
		if missing {
			// Check every independent blocker before considering the hint.
			row.Gate = ""
		}
		if !row.canStart(now) {
			reason = "blocked"
			break
		}
		// A native restore lookup has a short host deadline. Suggest only
		// the saved candidate, then verify its reserve in intercept_after
		// where one request-scoped wait is shared across all candidates.
		if missing && (p.Native == nil || !r.awaitingStartupReading(c.ID, now)) {
			r.restoreEvent(now, p, "missing_quota")
			return affinityReply{}
		}
		// Concurrent cold picks must see the same hint until the selected
		// binding is confirmed. The host resolves competing writes.
		p.restoreProvider = a.Provider
		r.restore.points[key] = p
		r.restoreEvent(now, p, "suggested")
		return affinityReply{Handled: true, AuthID: c.ID}
	}
	r.restoreEvent(now, p, reason)
	delete(r.restore.points, key)
	return affinityReply{}
}

func (r *router) restoreEvent(now time.Time, p bindingPoint, detail string) {
	if p.restoreProvider != "" {
		r.routeEvent(now, p.restoreProvider, p.Account, "", "", "lookup", detail)
		return
	}
	for _, a := range r.inventory {
		if accountKey(a) == p.Account {
			r.routeEvent(now, a.Provider, p.Account, "", "", "lookup", detail)
			return
		}
	}
}
