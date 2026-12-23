package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

func nativeTestRouter(t *testing.T, path string) *router {
	t.Helper()
	r, _ := bindingFixture(t)
	r.config.BindingRestoreStart = 0
	r.config.NativeRestore = true
	if path != "" {
		r.config.HistoryPath = path
	}
	r.prepareRestore(r.config)
	if r.restore.failed {
		t.Fatal("could not load native bindings")
	}
	return r
}

func nativeTestRPC(t *testing.T, r *router, method string, data map[string]any) map[string]any {
	t.Helper()
	body, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := r.handle("session_binding.restore."+method, body)
	if err != nil {
		t.Fatal(err)
	}
	if method != "lookup" {
		return nil
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func nativeTestEvent(at time.Time) map[string]any {
	return map[string]any{
		"binding_key": "sbr1:" + selectorDigest, "session_key": "sbs1:" + strings.Repeat("a", 64),
		"kind": "committed", "committed": true, "sequence": 1, "auth_id": "b",
		"provider": "mixed", "model": "sonnet", "cross_account": true,
		"observed_at": at, "host_started_at": at.Add(-time.Hour),
		"expires_at": at.Add(30 * time.Minute), "affinity_ttl": 30 * time.Minute,
	}
}

func TestNativeBindingLookupAcrossRestart(t *testing.T) {
	r := nativeTestRouter(t, "")
	path := r.config.HistoryPath
	store := testHistoryStore(t, path)
	at := time.Now().UTC().Add(-10 * time.Minute)
	event := nativeTestEvent(at)
	nativeTestRPC(t, r, "event", event)
	if err := r.flushBindings(store, false); err != nil {
		t.Fatal(err)
	}
	if saved, err := loadSessionBindings(path, at.Add(30*time.Minute)); err != nil || len(saved) != 0 {
		t.Fatal("host expiry must shorten the local one-hour lifetime", saved, err)
	}
	lookup := map[string]any{
		"binding_key": event["binding_key"], "session_key": event["session_key"],
		"provider": "mixed", "model": "sonnet", "affinity_ttl": time.Hour,
		"host_started_at": at.Add(time.Minute), "now": time.Now().UTC(),
		"candidates": []affinityCandidate{{ID: "b", Provider: "claude"}},
	}
	restarted := nativeTestRouter(t, path)
	reply := nativeTestRPC(t, restarted, "lookup", lookup)
	if reply["handled"] != true || reply["auth_id"] != "b" || reply["cross_account"] != true ||
		reply["last_active_at"] != at.Format(time.RFC3339Nano) ||
		reply["expires_at"] != at.Add(30*time.Minute).Format(time.RFC3339Nano) {
		t.Fatal("lost native binding metadata", reply)
	}
	if len(restarted.restore.matches) != 0 {
		t.Fatal("lookup alone counted as a restore")
	}
	confirmed := nativeTestEvent(time.Now().UTC())
	confirmed["kind"], confirmed["host_started_at"] = "restored", lookup["host_started_at"]
	for range 2 {
		nativeTestRPC(t, restarted, "event", confirmed)
	}
	if restarted.restore.matches["claude"] != 1 {
		t.Fatal("expected a single confirmed restore on the candidate's provider", restarted.restore.matches)
	}
	for name, changes := range map[string]map[string]any{
		"hot reload":    {"host_started_at": at},
		"missing start": {"host_started_at": nil},
		"shorter TTL":   {"affinity_ttl": 5 * time.Minute},
		"ineligible":    {"candidates": []affinityCandidate{{ID: "a", Provider: "claude"}}},
		"legacy key":    {"binding_key": selectorDigest},
	} {
		t.Run(name, func(t *testing.T) {
			restarted := nativeTestRouter(t, path)
			req := maps.Clone(lookup)
			maps.Copy(req, changes)
			reply := nativeTestRPC(t, restarted, "lookup", req)
			if reply["handled"] == true {
				t.Fatal("unexpected restore", reply)
			}
		})
	}
}

func TestNativeStartupSuggestionRequiresOnlyMissingQuota(t *testing.T) {
	for _, mode := range []string{"pending", "no inventory", "disabled", "removed", "paused", "blocked", "five-hour", "manual", "warm", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			r := waitingRouter("a")
			r.config.NativeRestore, r.config.ClaudeRouting = true, true
			r.config.HistoryEnabled, r.config.HistoryPath = true, "fixture"
			now := time.Now()
			req := nativeLookup{Key: "sbr1:" + selectorDigest, HostStart: now, TTL: time.Hour,
				Candidates: []affinityCandidate{{ID: "a", Provider: "claude"}}}
			k, _ := opaqueDigest(req.Key, "sbr1:")
			p := bindingPoint{Key: k, Account: accountKey(r.inventory["a"]), At: now.Add(-time.Minute),
				Native: &nativeDetails{ExpiresNS: now.Add(time.Minute).UnixNano()}}
			r.restore.points = map[[32]byte]bindingPoint{k: p}
			switch mode {
			case "no inventory":
				r.inventoryReady = false
				delete(r.inventory, "a")
			case "disabled":
				r.inventory["a"] = account{ID: "a", Provider: "claude", Disabled: true}
			case "removed":
				delete(r.inventory, "a")
			case "paused":
				r.readings["a"] = observation{AuthPausedAt: now.Add(-time.Minute)}
			case "blocked":
				r.readings["a"] = observation{WeeklyBlockedUntil: now.Add(time.Hour)}
			case "five-hour":
				r.readings["a"] = observation{FiveHour: &sessionSample{Rejected: true, Reset: now.Add(time.Hour)}}
			case "manual":
				r.config.AutoRefresh = false
			case "warm":
				r.startedAt = now.Add(-startupQuotaWindow)
			case "revoked":
				req.Candidates = []affinityCandidate{{ID: "b", Provider: "claude"}}
			}
			want := mode == "pending" || mode == "no inventory"
			if got := r.lookupNative(req, now); got.Handled != want || (want && got.AuthID != "a") {
				t.Fatalf("unexpected startup suggestion %+v", got)
			}
			if len(r.active) != 0 || r.waiting != 0 || len(r.budgets) != 0 {
				t.Fatal("lookup itself waited or admitted traffic")
			}
		})
	}
}

func TestNativeBindingReleaseAcrossFlushes(t *testing.T) {
	r := nativeTestRouter(t, "")
	path := r.config.HistoryPath
	store := testHistoryStore(t, path)
	at := time.Now().UTC().Add(-time.Minute)
	alias := "sbs1:" + strings.Repeat("c", 64)
	event := nativeTestEvent(at)
	event["alias_session_keys"] = []string{alias}
	flush := func() {
		t.Helper()
		if err := r.flushBindings(store, false); err != nil {
			t.Fatal(err)
		}
	}
	nativeTestRPC(t, r, "event", event)
	flush()
	delete(event, "alias_session_keys")
	event["sequence"], event["observed_at"] = 2, at.Add(time.Second)
	nativeTestRPC(t, r, "event", event)
	other := maps.Clone(event)
	other["sequence"], other["model"] = 3, "opus"
	other["binding_key"], other["session_key"] = "sbr1:"+strings.Repeat("d", 64), "sbs1:"+strings.Repeat("e", 64)
	nativeTestRPC(t, r, "event", other)
	flush()
	nativeTestRPC(t, r, "release", map[string]any{
		"auth_id": "b", "exclude_models": []string{"sonnet"}, "sequence": 4, "released_at": time.Now(),
	})
	flush()
	restarted := nativeTestRouter(t, path)
	if len(restarted.restore.points) != 1 {
		t.Fatal("auth release must preserve only protected models")
	}
	nativeTestRPC(t, restarted, "release", map[string]any{
		"session_keys": []string{alias}, "sequence": 5, "released_at": time.Now(),
	})
	if len(restarted.restore.points) != 0 {
		t.Fatal("forgot verified alias after a refresh and restart")
	}
	if len(nativeTestRouter(t, path).restore.points) != 0 {
		t.Fatal("release did not persist")
	}
}

func TestNativeBindingPauseAndSnapshot(t *testing.T) {
	r := nativeTestRouter(t, "")
	path := r.config.HistoryPath
	store := testHistoryStore(t, path)
	at := time.Now().UTC().Add(-time.Minute)
	event := nativeTestEvent(at)
	nativeTestRPC(t, r, "event", event)
	legacy := bindingPoint{Key: [32]byte{1}, At: at, Account: accountKey(r.inventory["b"])}
	r.saveBinding(legacy, true)
	if err := r.flushBindings(store, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	hour := now.Truncate(time.Hour).Unix()
	report, err := r.statistics(statisticsRequest(hour-3600, hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if saved := report.(statisticsReport).Bindings; len(saved) != 1 || saved[0].Saved != 1 {
		t.Fatal("snapshot must not double count legacy and native keys", saved)
	}
	cfg := r.config
	cfg.HistoryEnabled = false
	r.prepareRestore(cfg)
	r.applySettings(cfg)
	nativeTestRPC(t, r, "release", map[string]any{"binding_keys": []string{event["binding_key"].(string)}, "released_at": time.Now()})
	if got, err := loadSessionBindings(path, time.Now()); err != nil || len(got) != 2 {
		t.Fatal("wrote to SQLite during history pause", got, err)
	}
	cfg.HistoryEnabled = true
	r.prepareRestore(cfg)
	r.applySettings(cfg)
	r.stop()
	if got, err := loadSessionBindings(path, time.Now()); err != nil || len(got) != 1 || got[0].Key != legacy.Key {
		t.Fatal("pre-pause native assignment survived resume", got, err)
	}
}
