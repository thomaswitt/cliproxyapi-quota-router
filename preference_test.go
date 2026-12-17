package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestAffinityHandshake(t *testing.T) {
	r := newRouter()
	for _, step := range []struct {
		method, payload string
		schema          int
		legacy          bool
	}{
		{"plugin.register", `{"schema_version":12}`, 12, false},
		{"plugin.reconfigure", `{"schema_version":13,"affinity_preference_supported":true}`, 12, true},
		{"plugin.reconfigure", `{"schema_version":14}`, 14, false},
		{"plugin.register", `{"schema_version":14}`, 14, false},
		{"plugin.reconfigure", `{"schema_version":15,"affinity_preference_supported":true}`, 15, false},
		{"plugin.register", `{"schema_version":15}`, 15, false},
		{"plugin.reconfigure", `{"schema_version":16}`, 16, false},
		{"plugin.reconfigure", `{"schema_version":17}`, 16, false},
		{"plugin.reconfigure", `{"schema_version":14}`, 14, false},
		{"plugin.reconfigure", `{"schema_version":13}`, 12, false},
	} {
		out, err := r.handle(step.method, []byte(step.payload))
		if err != nil {
			t.Fatal(err)
		}
		reply := out.(map[string]any)
		caps := reply["capabilities"].(map[string]bool)
		settings := r.overview(time.Now()).(map[string]any)["settings"].(map[string]bool)
		advisor := step.schema >= 14
		outcomes := step.schema >= 15
		if reply["schema_version"] != step.schema || caps["scheduler"] || caps["affinity_preference"] != step.legacy ||
			caps["session_binding_restorer"] != (step.schema >= 16) || settings["binding_restore_supported"] != (step.schema >= 16) ||
			caps["session_binding_outcome_observer"] != outcomes || settings["binding_outcomes_supported"] != outcomes ||
			caps["session_binding_advisor"] != advisor || settings["routing_supported"] != (advisor || step.legacy) {
			t.Fatalf("%s %s: unexpected reply %v, settings %v", step.method, step.payload, reply, settings)
		}
	}
	cfg, err := parseSettings([]byte("routing_supported: true\naffinity_preference_supported: true\nbinding_outcomes_supported: true"))
	if err != nil || cfg.RoutingSupported || cfg.BindingOutcomesSupported {
		t.Fatal("the config cannot enable host support", err)
	}
}

func TestAffinityBindingOutcomes(t *testing.T) {
	r := newRouter()
	r.preferences["claude"] = preferenceStats{Evaluated: 5, Suggested: 4, LowerPriority: 3}
	r.preferences["codex"] = preferenceStats{Evaluated: 2, Suggested: 2}
	report := func(provider, result string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"provider": provider, "result": result, "selection_id": "private"})
		if _, err := r.handle("session_binding.outcome", payload); err != nil {
			t.Fatal(err)
		}
	}
	report("claude", "applied") // No outcome capability negotiated yet.
	r.config.BindingOutcomesSupported = true
	report("unknown", "applied")
	report("claude", "unexpected")
	report("claude", "superseded")
	report("codex", "applied")
	report("claude", "applied")
	if _, err := r.handle("session_binding.outcome", []byte(`{"provider":"claude","result":"unbound"}`)); err != nil {
		t.Fatal(err)
	}
	stats := r.overview(time.Now()).(map[string]any)["affinity_preferences"].(map[string]preferenceStats)
	if len(stats) != 2 || stats["claude"] != (preferenceStats{Evaluated: 5, Suggested: 4, LowerPriority: 3, Applied: 1, Superseded: 1, Unbound: 1}) ||
		stats["codex"] != (preferenceStats{Evaluated: 2, Suggested: 2, Applied: 1}) {
		t.Fatalf("unexpected binding counters %+v", stats)
	}
}

func TestAffinityPreferenceDecisions(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := newRouter()
	r.config = settings{Enabled: true, ClaudeRouting: true, RoutingSupported: true, Accounts: map[string]rule{}}
	r.inventoryReady = true
	add := func(id, provider string, priority int, used float64) affinityCandidate {
		// Inventory priorities are deliberately out of date.
		a := account{ID: id, Provider: provider, Priority: -priority}
		r.inventory[id] = a
		if used > 0 {
			reset := now.Add(24 * time.Hour)
			for i := 2; i >= 0; i-- {
				at := now.Add(-time.Duration(i) * 15 * time.Minute)
				r.trends.add(quotaPoint{accountKey(a), "weekly", at, reset, used - float64(i)})
			}
			r.readings[id] = observation{Current: &sample{Used: used, Reset: reset, At: now}, FiveHourAbsentAt: now}
		}
		return affinityCandidate{ID: id, Provider: provider, Priority: priority}
	}
	short := add("short", "claude", 10, 99)
	longer := add("longer", "claude", 1, 97)
	unknown := add("unknown", "claude", 5, 0)
	safe := add("safe", "claude", 2, 96)
	other := add("other", "codex", 1, 96)
	next := add("next", "codex", 3, 99)
	check := func(want string, pool ...affinityCandidate) {
		t.Helper()
		if got := r.preferBinding(pool, now); got.AuthID != want || got.Handled != (want != "") {
			t.Fatalf("%v returned %+v, want %q", pool, got, want)
		}
	}
	check("safe", short, unknown, safe)
	check("unknown", short, unknown)
	check("longer", longer, short)
	check("", safe, longer) // Native priority already prefers safe.
	check("", short)
	check("", short, other)
	check("", short, affinityCandidate{ID: "missing", Provider: "claude"})
	check("", next, other)
	r.config.CodexRouting = true
	check("other", next, other)
	r.config.Accounts["short"] = rule{Limit: ptr(99)}
	r.config.Accounts["safe"] = rule{Limit: ptr(90)}
	check("", short, safe)
	check("unknown", short, safe, unknown)
	if stats := r.preferences["claude"]; stats != (preferenceStats{Evaluated: 6, Suggested: 4, LowerPriority: 4}) {
		t.Fatalf("unexpected counters %+v", stats)
	}
	delete(r.config.Accounts, "safe")
	r.config.ClaudeRouting = false
	check("", short, safe)
	r.config.ClaudeRouting = true
	r.inventoryReady = false
	check("", short, safe)
	r.inventoryReady = true
	r.config.RoutingSupported = false
	check("", short, safe)
	r.config.RoutingSupported = true
	r.config.Enabled = false
	check("", short, safe)

	r.config.Enabled = true
	for _, bad := range []string{"{", `{}`, `{"Candidates":42}`} {
		out, err := r.handle("scheduler.pick", []byte(bad))
		if err != nil || out != (affinityReply{}) {
			t.Fatal("invalid input should abstain", out, err)
		}
	}
	payload, _ := json.Marshal(map[string]any{"Candidates": []affinityCandidate{short, safe}})
	out, err := r.handle("scheduler.pick", payload)
	if err != nil || out != (affinityReply{Handled: true, AuthID: "safe"}) {
		t.Fatal(out, err)
	}
}
