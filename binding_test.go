package main

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Shared test vector with CLIProxyAPI's TestLocalBindingRestore.
const selectorDigest = "c3da65b56aa5df6c9e4603b52f9d45687b80cb151ffcc7bee77262b31cf7dd5b"

func bindingFixture(t *testing.T) (*router, bindingMetadata) {
	r := newRouter()
	r.config = settings{
		Enabled: true, ClaudeRouting: true, HistoryEnabled: true,
		HistoryPath:         filepath.Join(t.TempDir(), "history.db"),
		BindingRestoreStart: time.Now().Add(-time.Minute).UnixNano(),
		Accounts:            map[string]rule{},
	}
	r.inventoryReady = true
	r.inventory["b"] = account{ID: "b", Provider: "claude"}
	return r, bindingMetadata{Provider: "claude", Scope: " scope ", Session: "claude:private", Model: "Sonnet(high)"}
}

func TestBindingCapture(t *testing.T) {
	r, m := bindingFixture(t)
	now := time.Now()
	key := m.key()
	if hex.EncodeToString(key[:]) != selectorDigest {
		t.Fatal("plugin and host disagree on the canonical session key")
	}
	for _, field := range []*string{&m.Scope, &m.Provider, &m.Session, &m.Model} {
		old := *field
		*field = "other"
		if m.key() == key {
			t.Fatal("different routing dimensions shared a session key")
		}
		*field = old
	}
	for name, change := range map[string]func(*bindingMetadata){
		"pinned":          func(m *bindingMetadata) { m.Pin = "b" },
		"prefix":          func(m *bindingMetadata) { m.Prefix = "inferred" },
		"count":           func(m *bindingMetadata) { m.Count = true },
		"missing":         func(m *bindingMetadata) { m.Session = "" },
		"oversized":       func(m *bindingMetadata) { m.Session = strings.Repeat("x", 257) },
		"ambiguous":       func(m *bindingMetadata) { m.Scope = "a\x00b" },
		"wrong provider":  func(m *bindingMetadata) { m.Provider = "codex" },
		"legacy failover": func(m *bindingMetadata) { m.Failover = true },
		"unbound":         func(m *bindingMetadata) { m.Bound = new(false) },
	} {
		meta := m
		change(&meta)
		if got := r.bindingForAttempt(meta, "b", now); got != (bindingPoint{}) {
			t.Errorf("%s unexpectedly persisted a binding", name)
		}
	}
	m.Restored = true
	want := bindingPoint{Key: key, Account: accountKey(r.inventory["b"]), At: now}
	if got := r.bindingForAttempt(m, "b", now); got != want {
		t.Fatal("legacy capture must not confirm a restoration", got)
	}
	m.Failover, m.Bound = true, new(true)
	want.Restored = true
	want.restoreProvider = "claude"
	if got := r.bindingForAttempt(m, "b", now); got != want {
		t.Fatal("missed native rebind", got)
	}
	for _, flag := range []*bool{&r.config.ClaudeRouting, &r.config.HistoryEnabled, &r.config.Enabled} {
		*flag = false
		if got := r.bindingForAttempt(m, "b", now); got != (bindingPoint{}) {
			t.Fatal("captured a binding while disabled")
		}
		*flag = true
	}
}

func TestBindingRestoreEligibility(t *testing.T) {
	r, m := bindingFixture(t)
	now := time.Now()
	a := r.inventory["b"]
	key := m.key()
	r.restore.points = make(map[[32]byte]bindingPoint)
	check := func(age time.Duration, ttl int64, want bool, ids ...string) {
		t.Helper()
		r.restore.points[key] = bindingPoint{Key: key, Account: accountKey(a), At: now.Add(-age)}
		req := bindingRestoreRequest{Key: selectorDigest, TTL: ttl}
		for _, id := range ids {
			req.Candidates = append(req.Candidates, affinityCandidate{ID: id, Provider: "claude"})
		}
		expected := affinityReply{}
		if want {
			expected = affinityReply{Handled: true, AuthID: "b"}
		}
		// Concurrent picks can arrive before either one reaches the interceptor.
		for range 2 {
			if got := r.restoreBinding(req, now); got != expected {
				t.Fatalf("restore returned %+v, want %+v", got, expected)
			}
		}
	}
	check(45*time.Minute-time.Nanosecond, 2700, true, "a", "b")
	check(45*time.Minute, 2700, false, "b")
	check(time.Hour, 7200, false, "b")
	check(-time.Second, 3600, false, "b")
	check(time.Minute, 0, false, "b")
	check(time.Minute, 3600, false, "a")
	delete(r.inventory, "b")
	check(time.Minute, 3600, false, "b")
	r.inventory["b"] = account{ID: "b", Provider: "claude", Disabled: true}
	check(time.Minute, 3600, false, "b")
	r.inventory["b"] = a
	r.config.ClaudeRouting = false
	check(time.Minute, 3600, false, "b")
	r.config.ClaudeRouting = true
	reset := now.Add(time.Hour)
	r.readings["b"] = observation{FiveHour: &sessionSample{Rejected: true, Reset: reset}}
	check(time.Minute, 3600, false, "b")
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	r.readings["b"] = observation{Current: &sample{Used: 80, Reset: reset, At: now}}
	check(time.Minute, 3600, false, "b")
	r.config.Accounts["b"] = rule{Limit: ptr(80), Until: &reset}
	check(time.Minute, 3600, true, "b")
	r.readings["b"].Current.Used = 100
	check(time.Minute, 3600, false, "b")
}

func TestBindingRestartAndCompletion(t *testing.T) {
	r, m := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	now := time.Now().UTC()
	start := time.Unix(0, r.config.BindingRestoreStart).UTC()
	before := bindingPoint{Key: m.key(), Account: accountKey(r.inventory["b"]), At: start.Add(-time.Second)}
	after := before
	after.At, after.Key = start, [32]byte{1}
	if err := s.saveBindings(map[[32]byte]bindingPoint{before.Key: before, after.Key: after}, now); err != nil {
		t.Fatal(err)
	}
	r.prepareRestore(r.config)
	if len(r.restore.points) != 1 || r.restore.points[before.Key] != before {
		t.Fatal("startup must only load bindings from before the host started")
	}
	m.Bound, m.Restored = new(true), true
	r.interceptWithBinding("req", "b", "Sonnet", m, now)
	r.prepareRestore(r.config)
	if len(r.restore.points) != 0 || len(r.trends.bindings.pending) != 0 || r.restore.matches["claude"] != 0 {
		t.Fatal("reloaded a consumed hint or counted a request before completion")
	}
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"req","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	if got := r.trends.bindings.pending[m.key()]; !got.Restored || got.Account != before.Account || r.restore.matches["claude"] != 1 {
		t.Fatal("successful restoration not recorded", got)
	}
	r.interceptWithBinding("retry", "b", "Sonnet", m, time.Now())
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"retry","Outcome":"failed","StatusCode":429}`)); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.trends.bindings.pending[m.key()]; !ok || got.Account != "" || got.Restored || r.restore.matches["claude"] != 1 {
		t.Fatal("failed restoration should invalidate the mapping without increasing the count", got)
	}
}

func TestBindingSurvivesMissingQuotaAndTemporaryFailover(t *testing.T) {
	r, m := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	now := time.Now().UTC()
	old := bindingPoint{Key: m.key(), Account: accountKey(r.inventory["b"]), At: now.Add(-10 * time.Minute)}
	if err := s.saveBindings(map[[32]byte]bindingPoint{old.Key: old}, now); err != nil {
		t.Fatal(err)
	}
	r.prepareRestore(r.config)
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	req := bindingRestoreRequest{Key: selectorDigest, TTL: 3600, Candidates: []affinityCandidate{{ID: "b", Provider: "claude"}}}
	if r.restoreBinding(req, now).Handled {
		t.Fatal("restored a reserved account without a reading")
	}
	m.Bound = new(true)
	resp, _ := r.interceptWithBinding("req", "b", m.Model, m, now).(map[string]any)
	if resp["StatusCode"] != 503 {
		t.Fatal("missing quota must not grant admission", resp)
	}
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"req","Outcome":"rejected","StatusCode":503}`)); err != nil {
		t.Fatal(err)
	}
	fallback := m
	fallback.Failover, fallback.Bound = true, new(false)
	if _, blocked := r.interceptWithBinding("fallback", "a", m.Model, fallback, now).(map[string]any); blocked {
		t.Fatal("declined a usable temporary fallback")
	}
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"fallback","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	if r.restore.points[old.Key] != old || r.restore.before[old.Key] != old {
		t.Fatal("temporary refusal or failover consumed or renewed the original assignment")
	}
	if err := r.flushBindings(s, true); err != nil {
		t.Fatal(err)
	}
	if saved, err := loadSessionBindings(r.config.HistoryPath, time.Now()); err != nil || len(saved) != 1 || saved[0] != old {
		t.Fatalf("saved binding changed: %v, %v", saved, err)
	}
	r.readings["b"] = observation{Current: &sample{Used: 20, Reset: now.Add(time.Hour), At: now}}
	if reply := r.restoreBinding(req, now); !reply.Handled || reply.AuthID != "b" {
		t.Fatal("expected original account once its quota was known", reply)
	}
	m.Restored = true
	r.interceptWithBinding("retry", "b", m.Model, m, now)
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"retry","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	if r.restore.matches["claude"] != 1 || len(r.restore.points) != 0 {
		t.Fatal("expected one successful restoration and no remaining hint")
	}
	m.Restored = false
	r.readings["b"].Current.Used = 80
	resp, _ = r.interceptWithBinding("reserve", "b", m.Model, m, time.Now()).(map[string]any)
	invalidated, ok := r.trends.bindings.pending[old.Key]
	if resp["StatusCode"] != 429 || !ok || invalidated.Account != "" {
		t.Fatal("confirmed reserve must still block and invalidate the assignment")
	}
}

func TestBindingMissingQuotaDoesNotOverrideExpiryOrKnownBlocks(t *testing.T) {
	r, m := bindingFixture(t)
	now := time.Now()
	old := bindingPoint{Key: m.key(), Account: accountKey(r.inventory["b"]), At: now.Add(-time.Minute)}
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	req := bindingRestoreRequest{Key: selectorDigest, TTL: 120, Candidates: []affinityCandidate{{ID: "b", Provider: "claude"}}}
	for name, o := range map[string]observation{
		"expired":   {},
		"weekly":    {WeeklyBlockedUntil: now.Add(time.Hour)},
		"five-hour": {FiveHour: &sessionSample{Rejected: true, Reset: now.Add(time.Hour)}},
		"reserve":   {Current: &sample{Used: 80, At: now, Reset: now.Add(time.Hour)}},
	} {
		r.readings["b"] = o
		r.restore.points = map[[32]byte]bindingPoint{old.Key: old}
		at := now
		if name == "expired" {
			at = now.Add(time.Minute)
		}
		if r.restoreBinding(req, at).Handled || len(r.restore.points) != 0 {
			t.Errorf("%s should still discard the restore hint", name)
		}
	}
}

func TestBindingRestoreBeforeInventory(t *testing.T) {
	r, m := bindingFixture(t)
	now := time.Now()
	acct := accountKey(r.inventory["b"])
	delete(r.inventory, "b")
	r.inventoryReady = false
	r.restore.matches = make(map[string]uint64)
	r.restore.points = map[[32]byte]bindingPoint{m.key(): {Key: m.key(), Account: acct, At: now.Add(-time.Minute)}}
	req := bindingRestoreRequest{Key: selectorDigest, TTL: 3600, Candidates: []affinityCandidate{{ID: "b", Provider: "claude"}}}
	if reply := r.restoreBinding(req, now); !reply.Handled || reply.AuthID != "b" {
		t.Fatal(reply)
	}
	m.Bound, m.Restored = new(true), true
	if !r.bindingForAttempt(m, "stranger", now).At.IsZero() {
		t.Fatal("accepted a different account before inventory")
	}
	r.interceptWithBinding("first", "b", m.Model, m, now)
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"first","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	if len(r.restore.points) != 0 || r.restore.matches["claude"] != 1 || len(r.trends.usage.restores) != 1 {
		t.Fatal("early confirmation missing or hint not consumed")
	}
}

func TestBindingSwitchDuringRetry(t *testing.T) {
	r, m := bindingFixture(t)
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	m.Bound = new(true)
	start := time.Now().Add(-time.Second)
	r.interceptWithBinding("req", "a", m.Model, m, start)
	previous := r.active["req"].binding
	r.interceptWithBinding("req", "b", m.Model, m, start.Add(time.Millisecond))
	if got := r.trends.bindings.pending[m.key()]; got.Account != "" || got.At != start {
		t.Fatal("retry did not invalidate the previous account", got)
	}
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"req","Outcome":"succeeded"}`)); err != nil {
		t.Fatal(err)
	}
	r.saveBinding(previous, true) // An older stream completed after the retry.
	if got := r.trends.bindings.pending[m.key()]; got.Account != accountKey(r.inventory["b"]) {
		t.Fatal("late completion overwrote the new binding", got)
	}
}
