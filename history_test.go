package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHistoryCapturesPeaksBetweenPolls(t *testing.T) {
	start := time.Unix(100, 0)
	h := newActivityHistory(start)
	h.record(start.Add(120*time.Millisecond), activityLevel{total: 1})
	h.record(start.Add(200*time.Millisecond), activityLevel{total: 2})
	h.record(start.Add(280*time.Millisecond), activityLevel{total: 1})
	h.record(start.Add(300*time.Millisecond), activityLevel{total: 0})
	if got, _ := h.series(start.Add(2 * time.Second)); !slices.Equal(got, []int{2, 0, 0}) {
		t.Fatal(got)
	}
}

func TestHistoryCarriesLongStreamsAndExpiresOldPeaks(t *testing.T) {
	start := time.Unix(100, 0)
	h := newActivityHistory(start)
	h.record(start.Add(time.Second), activityLevel{total: 2})
	h.record(start.Add(61*time.Second), activityLevel{total: 0})
	h.record(start.Add(62*time.Second), activityLevel{total: 1})
	got, _ := h.series(start.Add(64 * time.Second))
	if len(got) != 60 || !slices.Equal(got[55:], []int{2, 0, 1, 1, 1}) || slices.Min(got[:55]) != 2 {
		t.Fatal(got)
	}
	// A status poll has no effect on a later update from the request lifecycle.
	h.record(start.Add(64*time.Second+time.Millisecond), activityLevel{total: 0})
	got, _ = h.series(start.Add(2 * time.Hour))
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
	if got, _ := r.history.series(start.Add(3 * time.Second)); !slices.Equal(got, []int{0, 1, 0, 0}) {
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
	got, _ := r.history.series(time.Now().Add(2 * time.Second))
	if slices.Max(got) != 1 || got[len(got)-1] != 0 || r.history.current.total != 0 {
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

func TestModelHistoryRecordsOneRealPeakPerScope(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.replaceInventory(map[string]account{
		"a": {Provider: "claude"}, "b": {Provider: "claude"}, "x": {Provider: "codex"},
	}, start)
	r.config.Accounts = map[string]rule{"hold": {Limit: ptr(0)}}
	event := func(ms int, request, account, model string) {
		r.intercept(request, account, model, start.Add(time.Duration(ms)*time.Millisecond))
	}

	event(1100, "R1", "a", "sonnet")
	event(1200, "R2", "b", "opus")
	event(1300, "RX", "x", "codex")
	// At the next exact second, one request changes its model within Claude.
	event(2000, "R1", "a", "opus")
	event(2200, "R2", "hold", "opus")
	event(2300, "R1", "hold", "opus")
	event(2400, "R1", "a", "sonnet")
	event(2500, "R2", "a", "sonnet")
	// The later peak wins. Two disjoint peaks in this bucket still sum to 3.
	r.setAttempt("R2", attempt{}, start.Add(3*time.Second))
	event(3100, "R1", "x", "codex")
	status := r.overview(start.Add(4 * time.Second)).(map[string]any)
	models := status["history_by_model"].(map[string][]int)
	perProvider := status["history_by_provider_model"].(map[string]map[string][]int)
	active := status["active_by_model"].(map[string]int)
	activePerProvider := status["active_by_provider_model"].(map[string]map[string]int)
	if !maps.Equal(active, map[string]int{"codex": 2}) || !maps.Equal(activePerProvider["codex"], active) || len(activePerProvider["claude"]) != 0 {
		t.Fatal(active, activePerProvider)
	}
	for _, tc := range []struct {
		actual, want []int
	}{
		{models["sonnet"], []int{0, 1, 2, 0, 0}},
		{models["opus"], []int{0, 1, 0, 0, 0}},
		{models["codex"], []int{0, 1, 1, 2, 2}},
		{perProvider["claude"]["sonnet"], []int{0, 1, 2, 1, 0}},
		{perProvider["claude"]["opus"], []int{0, 1, 0, 0, 0}},
		{perProvider["codex"]["codex"], []int{0, 1, 1, 2, 2}},
	} {
		if !slices.Equal(tc.actual, tc.want) {
			t.Fatalf("got %v, want %v", tc.actual, tc.want)
		}
	}
	sumMatches := func(total []int, modelSeries map[string][]int) {
		t.Helper()
		for i, peak := range total {
			sum := 0
			for _, counts := range modelSeries {
				sum += counts[i]
			}
			if sum != peak {
				t.Fatalf("second %d: stack %d, peak %d", i, sum, peak)
			}
		}
	}
	sumMatches(status["history"].([]int), models)
	for provider, totals := range status["history_by_provider"].(map[string][]int) {
		sumMatches(totals, perProvider[provider])
	}
}

func TestModelHistoryFollowsInventoryAndExpires(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.intercept("R", "new", "sonnet", start)
	r.replaceInventory(map[string]account{"new": {Provider: "claude"}}, start.Add(time.Second))
	r.replaceInventory(map[string]account{"new": {Provider: "codex"}}, start.Add(2*time.Second))
	r.replaceInventory(nil, start.Add(4*time.Second))
	status := r.overview(start.Add(5 * time.Second)).(map[string]any)
	providers := status["history_by_provider_model"].(map[string]map[string][]int)
	if !slices.Equal(providers["claude"]["sonnet"], []int{0, 1, 0, 0, 0, 0}) ||
		!slices.Equal(providers["codex"]["sonnet"], []int{0, 0, 1, 1, 0, 0}) {
		t.Fatal(providers)
	}
	history, models := r.history.series(start.Add(64 * time.Second))
	if len(history) != activitySeconds || len(models) != 0 {
		t.Fatal(history, models)
	}
}

func TestModelHistoryBoundsLabelsWithoutLosingOverflowRequests(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.inventory["account"] = account{Provider: "claude"}
	for i := range maxActivityModels + 1 {
		model := fmt.Sprintf("model-%d", i)
		r.intercept(model, "account", model, start)
	}
	r.intercept("unknown", "account", "", start)
	r.intercept("long", "account", strings.Repeat("x", 257), start)
	_, models := r.history.series(start)
	if len(models) != maxActivityModels+1 || models[""][0] != 3 {
		t.Fatal(models)
	}
	for i := range maxActivityModels {
		r.setAttempt(fmt.Sprintf("model-%d", i), attempt{}, start.Add(time.Second))
	}
	last := start.Add(62 * time.Second)
	// A new request may take a freed name; the older, still-active overflow
	// request must subsequently decrement its own bucket.
	name := fmt.Sprintf("model-%d", maxActivityModels)
	r.intercept("new", "account", name, last)
	r.setAttempt(name, attempt{}, last.Add(time.Second))
	_, models = r.history.series(last.Add(2 * time.Second))
	active := r.overview(last.Add(2 * time.Second)).(map[string]any)["active_by_model"].(map[string]int)
	if !maps.Equal(active, map[string]int{name: 1, "": 2}) {
		t.Fatal(active)
	}
	if len(r.seenModels) > maxActivityModels || len(models) != 2 ||
		!slices.Equal(models[name][57:], []int{1, 1, 1}) || !slices.Equal(models[""][57:], []int{3, 2, 2}) {
		t.Fatal(models)
	}
}

func TestLiveModelsCanDifferFromTheCurrentSecondPeak(t *testing.T) {
	r := newRouter()
	start := r.startedAt.Truncate(time.Second)
	r.inventory["account"] = account{Provider: "claude"}
	r.intercept("R1", "account", "", start)
	r.intercept("R2", "account", "opus", start.Add(time.Millisecond))
	r.setAttempt("R2", attempt{}, start.Add(2*time.Millisecond))
	r.intercept("R1", "account", "sonnet", start.Add(3*time.Millisecond))
	status := r.overview(start.Add(4 * time.Millisecond)).(map[string]any)
	models := status["history_by_model"].(map[string][]int)
	active := status["active_by_model"].(map[string]int)
	if len(models) != 2 || models[""][0] != 1 || models["opus"][0] != 1 || !maps.Equal(active, map[string]int{"sonnet": 1}) {
		t.Fatal(models, active)
	}
}
