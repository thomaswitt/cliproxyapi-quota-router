package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// Schema 16 uses different hashes for scoped lookups and session-wide releases.
// Store only validated opaque keys and digests, never host credential IDs.
type nativeDetails struct {
	Sessions     map[string]bool `json:"sessions"`
	Model        string          `json:"model"`
	ExpiresNS    int64           `json:"expires_ns"`
	CrossAccount bool            `json:"cross_account"`
}

type nativeLookup struct {
	Key        string              `json:"binding_key"`
	TTL        time.Duration       `json:"affinity_ttl"`
	HostStart  time.Time           `json:"host_started_at"`
	Candidates []affinityCandidate `json:"candidates"`
}

type nativeReply struct {
	Handled      bool      `json:"handled"`
	AuthID       string    `json:"auth_id,omitempty"`
	LastActiveAt time.Time `json:"last_active_at,omitzero"`
	ExpiresAt    time.Time `json:"expires_at,omitzero"`
	CrossAccount bool      `json:"cross_account,omitempty"`
}

type nativeEvent struct {
	Kind         string        `json:"kind"`
	Key          string        `json:"binding_key"`
	Session      string        `json:"session_key"`
	Aliases      []string      `json:"alias_session_keys"`
	Provider     string        `json:"provider"`
	Model        string        `json:"model"`
	AuthID       string        `json:"auth_id"`
	TTL          time.Duration `json:"affinity_ttl"`
	Observed     time.Time     `json:"observed_at"`
	Expires      time.Time     `json:"expires_at"`
	HostStart    time.Time     `json:"host_started_at"`
	CrossAccount bool          `json:"cross_account"`
	Committed    bool          `json:"committed"`
	Sequence     uint64        `json:"sequence"`
}

type nativeRelease struct {
	Sessions []string  `json:"session_keys"`
	Bindings []string  `json:"binding_keys"`
	AuthID   string    `json:"auth_id"`
	Exclude  []string  `json:"exclude_models"`
	At       time.Time `json:"released_at"`
	Sequence uint64    `json:"sequence"`
}

func opaqueDigest(value, prefix string) ([32]byte, bool) {
	var key [32]byte
	raw, ok := strings.CutPrefix(value, prefix)
	if !ok || len(raw) != 64 {
		return key, false
	}
	_, err := hex.Decode(key[:], []byte(raw))
	return key, err == nil && key != [32]byte{}
}

func modelDigest(model string) string {
	digest := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(model))))
	return hex.EncodeToString(digest[:])
}

func (r *router) lookupNative(req nativeLookup, now time.Time) nativeReply {
	key, valid := opaqueDigest(req.Key, "sbr1:")
	if !valid || req.TTL <= 0 || req.HostStart.IsZero() || req.HostStart.After(now) {
		return nativeReply{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.config.NativeRestore || !r.config.saveBindings() {
		return nativeReply{}
	}
	r.restore.hostStart = req.HostStart
	p := r.restore.points[key]
	if p.Native == nil || !p.At.Before(req.HostStart) {
		return nativeReply{}
	}
	expires := time.Unix(0, p.Native.ExpiresNS).UTC()
	if limit := p.At.Add(min(req.TTL, bindingTTL)); limit.Before(expires) {
		expires = limit
	}
	reply := r.eligibleBinding(p, req.Candidates, now, expires)
	if !reply.Handled {
		return nativeReply{}
	}
	return nativeReply{Handled: true, AuthID: reply.AuthID, LastActiveAt: p.At, ExpiresAt: expires, CrossAccount: p.Native.CrossAccount}
}

// The host publishes a restore confirmation before inference, then refreshes
// the binding on successful requests. Only the former increments the counter.
func (r *router) observeNative(ev nativeEvent, now time.Time) {
	key, valid := opaqueDigest(ev.Key, "sbr1:")
	_, sessionOK := opaqueDigest(ev.Session, "sbs1:")
	if !valid || !sessionOK || !ev.Committed || (ev.Kind != "committed" && ev.Kind != "restored") ||
		ev.AuthID == "" || ev.HostStart.IsZero() || ev.Observed.Before(ev.HostStart) || ev.Observed.After(now) || ev.TTL <= 0 {
		return
	}
	expires := ev.Observed.Add(min(ev.TTL, bindingTTL))
	if !ev.Expires.IsZero() && ev.Expires.Before(expires) {
		expires = ev.Expires
	}
	if !now.Before(expires) {
		return
	}
	sessions := map[string]bool{ev.Session: true}
	for _, alias := range ev.Aliases {
		if _, ok := opaqueDigest(alias, "sbs1:"); ok {
			sessions[alias] = true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.config.NativeRestore || !r.config.saveBindings() || ev.Observed.Before(r.trends.resumedAt) ||
		ev.Sequence != 0 && ev.Sequence <= r.restore.sequence {
		return
	}
	r.restore.sequence = max(ev.Sequence, r.restore.sequence)
	r.restore.hostStart = ev.HostStart
	old := r.restore.points[key]
	delete(r.restore.points, key)
	a, known := r.inventory[ev.AuthID]
	if !known && !r.inventoryReady {
		a = account{ID: ev.AuthID, Provider: ev.Provider}
		if ev.Provider == "mixed" {
			a.Provider = old.restoreProvider
		}
	}
	if a.Disabled || a.ID == "" || ev.Provider != "mixed" && ev.Provider != a.Provider || !r.config.routingEnabled(a.Provider) {
		return
	}
	p := bindingPoint{Key: key, Account: accountKey(a), At: ev.Observed, Restored: ev.Kind == "restored", restoreProvider: a.Provider,
		Native: &nativeDetails{Sessions: sessions, Model: modelDigest(ev.Model), ExpiresNS: expires.UnixNano(), CrossAccount: ev.CrossAccount}}
	if !r.restore.before[key].At.Before(ev.HostStart) {
		delete(r.restore.before, key)
	}
	r.recordReturn(p, a.Provider, now)
	r.saveBinding(p, true)
	r.countRestore(p, now)
}

func (ev nativeRelease) matches(p bindingPoint) bool {
	if p.Native == nil || p.At.After(ev.At) {
		return false
	}
	for _, raw := range ev.Bindings {
		if key, ok := opaqueDigest(raw, "sbr1:"); ok && key == p.Key {
			return true
		}
	}
	for _, session := range ev.Sessions {
		if p.Native.Sessions[session] {
			return true
		}
	}
	if ev.AuthID == "" {
		return false
	}
	for _, model := range ev.Exclude {
		if modelDigest(model) == p.Native.Model {
			return false
		}
	}
	return p.Account == accountKey(account{Provider: "claude", ID: ev.AuthID}) ||
		p.Account == accountKey(account{Provider: "codex", ID: ev.AuthID})
}

// Releases can arrive with an empty host cache. Serialize them with the
// two-second writer and acknowledge only after SQLite has been updated.
func (r *router) releaseNative(ev nativeRelease) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.bindingIO.Lock()
	defer r.bindingIO.Unlock()
	r.mu.Lock()
	if !r.config.NativeRestore || !r.config.saveBindings() || ev.At.IsZero() {
		r.mu.Unlock()
		return nil
	}
	path := r.config.HistoryPath
	r.restore.sequence = max(ev.Sequence, r.restore.sequence)
	for k, p := range r.restore.before {
		if ev.matches(p) {
			delete(r.restore.before, k)
			delete(r.restore.points, k)
		}
	}
	r.mu.Unlock()
	store, err := openHistory(path)
	if err != nil {
		return err
	}
	defer store.db.Close()
	if err := r.flushBindingBatch(store, false); err != nil {
		return err
	}
	now := time.Now()
	points, err := readSessionBindings(store.db, now, -1)
	if err != nil {
		return err
	}
	batch := make(map[[32]byte]bindingPoint)
	for _, p := range points {
		if ev.matches(p) {
			batch[p.Key] = bindingPoint{Key: p.Key, At: ev.At}
		}
	}
	if len(batch) == 0 {
		return nil
	}
	return store.saveBindings(batch, now)
}
