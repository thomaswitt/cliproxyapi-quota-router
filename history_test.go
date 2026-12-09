package main

import (
	"slices"
	"testing"
	"time"
)

func TestHistoryCapturesPeaksBetweenPolls(t *testing.T) {
	start := time.Unix(100, 0)
	h := newActivityHistory(start)
	h.record(start.Add(120*time.Millisecond), 1)
	h.record(start.Add(200*time.Millisecond), 2)
	h.record(start.Add(280*time.Millisecond), 1)
	h.record(start.Add(300*time.Millisecond), 0)
	if got := h.values(start.Add(2 * time.Second)); !slices.Equal(got, []int{2, 0, 0}) {
		t.Fatal(got)
	}
}

func TestHistoryCarriesLongStreamsAndExpiresOldPeaks(t *testing.T) {
	start := time.Unix(100, 0)
	h := newActivityHistory(start)
	h.record(start.Add(time.Second), 2)
	h.record(start.Add(61*time.Second), 0)
	h.record(start.Add(62*time.Second), 1)
	got := h.values(start.Add(64 * time.Second))
	if len(got) != 60 || !slices.Equal(got[55:], []int{2, 0, 1, 1, 1}) || slices.Min(got[:55]) != 2 {
		t.Fatal(got)
	}
	// A status poll has no effect on a later update from the request lifecycle.
	h.record(start.Add(64*time.Second+time.Millisecond), 0)
	got = h.values(start.Add(2 * time.Hour))
	if len(got) != 60 || slices.Max(got) != 0 {
		t.Fatal(got)
	}
}

func TestHistoryIncludesOnlyAdmittedMonitoredAttempts(t *testing.T) {
	r := newRouter()
	start := time.Unix(100, 0)
	r.history = newActivityHistory(start)
	inventory := map[string]account{"a": {ID: "a", Provider: "claude"}, "b": {ID: "b", Provider: "claude"}, "capped": {ID: "capped", Provider: "claude"}}
	r.replaceInventory(inventory, start)
	r.config.Accounts = map[string]rule{"capped": {Limit: ptr(0)}}
	r.intercept("other", "unmonitored", "model", start)
	r.intercept("blocked", "capped", "model", start)
	r.intercept("R", "a", "model", start.Add(time.Second))
	r.intercept("R", "b", "model", start.Add(time.Second))
	r.intercept("R", "unmonitored", "model", start.Add(2*time.Second))
	r.intercept("R", "a", "model", start.Add(3*time.Second))
	r.intercept("R", "capped", "model", start.Add(4*time.Second))
	if _, err := r.handle("request.complete", []byte(`{"RequestID":"R"}`)); err != nil {
		t.Fatal(err)
	}
	status := r.overview(start.Add(5 * time.Second)).(map[string]any)
	if got := status["history"].([]int); !slices.Equal(got, []int{0, 1, 0, 1, 0, 0}) {
		t.Fatal(got)
	}
}

func TestHistoryFollowsInventoryChangesDuringAStream(t *testing.T) {
	start := time.Unix(100, 0)
	r := newRouter()
	r.history = newActivityHistory(start)
	r.intercept("R", "new", "model", start)
	r.replaceInventory(map[string]account{"new": {ID: "new", Provider: "claude"}}, start.Add(time.Second))
	r.replaceInventory(map[string]account{}, start.Add(2*time.Second))
	if got := r.history.values(start.Add(3 * time.Second)); !slices.Equal(got, []int{0, 1, 0, 0}) {
		t.Fatal(got)
	}
}

func TestHistoryEndsOnRequestCompletion(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a", Provider: "claude"}}
	r.intercept("R", "a", "model", time.Now())
	for range 2 {
		if _, err := r.handle("request.complete", []byte(`{"RequestID":"R"}`)); err != nil {
			t.Fatal(err)
		}
	}
	got := r.history.values(time.Now().Add(2 * time.Second))
	if slices.Max(got) != 1 || got[len(got)-1] != 0 || r.history.active != 0 {
		t.Fatal(got)
	}
}

func TestProviderHistoriesTrackShortRequestsAndRetriesIndependently(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.replaceInventory(map[string]account{
		"c1": {ID: "c1", Provider: "claude"},
		"c2": {ID: "c2", Provider: "claude"},
		"x":  {ID: "x", Provider: "codex"},
	}, start)
	event := func(ms int, requestID, accountID string) {
		r.intercept(requestID, accountID, "model", start.Add(time.Duration(ms)*time.Millisecond))
	}
	event(1100, "R1", "c1")
	event(1200, "R1", "x")
	event(2100, "R2", "c1")
	event(2200, "R1", "outside")
	event(2300, "R2", "c2")
	event(2400, "R2", "")
	status := r.overview(start.Add(3 * time.Second)).(map[string]any)
	byProvider := status["history_by_provider"].(map[string][]int)
	if !slices.Equal(byProvider["claude"], []int{0, 1, 1, 0}) ||
		!slices.Equal(byProvider["codex"], []int{0, 1, 1, 0}) ||
		!slices.Equal(status["history"].([]int), []int{0, 1, 2, 0}) {
		t.Fatal(status)
	}
}

func TestProviderHistoriesFollowInventoryWhileStreamIsOpen(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.intercept("R", "account", "model", start)
	r.replaceInventory(map[string]account{"account": {ID: "account", Provider: "claude"}}, start.Add(time.Second))
	r.replaceInventory(map[string]account{"account": {ID: "account", Provider: "codex"}}, start.Add(2*time.Second))
	r.replaceInventory(nil, start.Add(3*time.Second))
	status := r.overview(start.Add(4 * time.Second)).(map[string]any)
	byProvider := status["history_by_provider"].(map[string][]int)
	if !slices.Equal(byProvider["claude"], []int{0, 1, 0, 0, 0}) ||
		!slices.Equal(byProvider["codex"], []int{0, 0, 1, 0, 0}) ||
		!slices.Equal(status["history"].([]int), []int{0, 1, 1, 0, 0}) {
		t.Fatal(status)
	}
}
