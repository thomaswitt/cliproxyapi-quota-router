package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func workerRequest() pacingRequest {
	q := pacingRequest{
		RequestID: "fixture", Model: holdModel, RequestedModel: holdModel,
		SourceFormat: "claude", CallerScope: strings.Repeat("a", 64), Headers: http.Header{pacingHeader: {"worker"}},
	}
	q.Metadata.Scope = q.CallerScope
	q.Metadata.Path = "/v1/messages"
	return q
}

func TestPacingEligibility(t *testing.T) {
	if !workerRequest().eligible() {
		t.Fatal("valid worker rejected")
	}
	now := time.Now()
	r := holdRouter(now, "a")
	for name, mutate := range map[string]func(*pacingRequest){
		"duplicate":            func(q *pacingRequest) { q.Headers.Add(pacingHeader, "worker") },
		"mixed case duplicate": func(q *pacingRequest) { q.Headers["x-quota-pacing"] = []string{"worker"} },
		"wrong marker":         func(q *pacingRequest) { q.Headers.Set(pacingHeader, "true") },
		"invalid scope":        func(q *pacingRequest) { q.CallerScope = ""; q.Metadata.Scope = "" },
		"scope mismatch":       func(q *pacingRequest) { q.Metadata.Scope = "" },
		"count":                func(q *pacingRequest) { q.Metadata.Path += "/count_tokens" },
		"unknown path":         func(q *pacingRequest) { q.Metadata.Path = "" },
		"not Claude":           func(q *pacingRequest) { q.SourceFormat = "codex" },
		"malformed reserve":    func(q *pacingRequest) { q.Headers.Set(reserveHeader, "bad") },
		"override":             func(q *pacingRequest) { q.Headers.Set(reserveHeader, "true") },
		"alias":                func(q *pacingRequest) { q.RequestedModel = "alias" },
		"pin":                  func(q *pacingRequest) { q.Metadata.Pin = "some" },
		"selected":             func(q *pacingRequest) { q.Metadata.ID = "some" },
		"already routed":       func(q *pacingRequest) { q.ToFormat = "claude" },
	} {
		t.Run(name, func(t *testing.T) {
			q := workerRequest()
			mutate(&q)
			if q.eligible() {
				t.Fatal("ambiguous request accepted")
			}
			raw, _ := json.Marshal(q)
			got, err := r.handle("request.intercept_before", raw)
			reply, ok := got.(map[string]any)
			if err != nil || !ok || len(reply) != 1 || !slices.Equal(reply["ClearHeaders"].([]string), []string{pacingHeader}) {
				t.Fatalf("must only clear internal marker: %v %v", got, err)
			}
		})
	}
	got, err := r.handle("request.intercept_before", []byte(`{"Headers":{"Other":["x"]}}`))
	if err != nil || got != (struct{}{}) {
		t.Fatal("unmarked request changed", got, err)
	}
}

func TestPacingHintBoundaries(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	q := workerRequest()
	for _, tc := range []struct {
		after    time.Duration
		expected int
	}{
		{0, 0}, {time.Nanosecond, 1}, {3 * time.Second, 3}, {3*time.Second + 1, 4}, {30 * time.Second, 30}, {30*time.Second + time.Millisecond, 0},
	} {
		reset := now.Add(31 * time.Second)
		at := reset.Add(-tc.after)
		r := holdRouter(at, "a")
		r.recordUsage(teamRejection("a", now, reset), at)
		if got := r.hintSecondsLocked(q, at); got != tc.expected {
			t.Fatalf("for %v got %d", tc.after, got)
		}
	}
	r := holdRouter(now, "a")
	r.recordUsage(teamRejection("a", now, now.Add(4*time.Second)), now)
	for i := range 5 {
		if got := r.hintSecondsLocked(q, now.Add(time.Duration(i)*time.Second)); got != 4-i {
			t.Fatalf("retry extended original deadline: %d", got)
		}
	}
	if len(r.active) != 0 || len(r.sessions) != 0 || len(r.trends.usage.pending) > 1 {
		t.Fatal("pre-auth hold altered routing state")
	}
}

func TestLongRetryRequiresWorkerAndRouterOptIn(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	q := workerRequest()
	q.Headers.Set(pacingHeader, "worker-long")
	if !q.eligible() {
		t.Fatal("long-wait worker rejected")
	}
	for _, seconds := range []int{30, 31, 299, 300, 3600, 18000, 18060, 18061} {
		r := holdRouter(now, "a")
		r.recordUsage(teamRejection("a", now, now.Add(time.Duration(seconds)*time.Second)), now)
		short, long := seconds, seconds
		if seconds > 30 {
			short = 0
		}
		if seconds > 18060 {
			long = 0
		}
		if got := r.hintSecondsLocked(q, now); got != short {
			t.Fatalf("short-only router with %ds left returned %d", seconds, got)
		}
		r.config.PacingLongRetryAfter = true
		if got := r.hintSecondsLocked(workerRequest(), now); got != short {
			t.Fatalf("legacy worker with %ds left received %d", seconds, got)
		}
		if got := r.hintSecondsLocked(q, now); got != long {
			t.Fatalf("long-wait worker with %ds left received %d", seconds, got)
		}
		r.config.PacingRetryAfter = false
		if r.hintSecondsLocked(q, now) != 0 || r.config.maxRetryAfterSeconds() != 0 {
			t.Fatal("long waits bypassed the master switch")
		}
	}
	q.Headers.Add(pacingHeader, "worker")
	if q.eligible() {
		t.Fatal("conflicting markers")
	}
}

func TestLongRetryUsesEarliestProvenModelAvailability(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "team", "max", "spent", "reserve")
	r.config.PacingLongRetryAfter = true
	q := workerRequest()
	q.Headers.Set(pacingHeader, "worker-long")
	check := func(at time.Time, want int) {
		t.Helper()
		holdScan(r, at)
		if got := r.hintSecondsLocked(q, at); got != want {
			t.Fatalf("wanted %d seconds, got %d: %+v", want, got, r.pacingPoolLocked(holdModel, at))
		}
	}
	r.config.Accounts["reserve"] = rule{Limit: ptr(80)}
	r.readings["reserve"] = observation{Current: &sample{Used: 81, At: now, Reset: now.Add(2 * time.Hour)}}
	r.recordUsage(teamRejection("team", now, now.Add(93*time.Minute)), now)
	r.readings["team"] = observation{FiveHour: &sessionSample{Used: ptr(49), At: now, Reset: now.Add(4 * time.Hour)}}
	maxReset := now.Add(14 * time.Minute)
	a := r.inventory["max"]
	a.NextRetry = maxReset.Add(5 * time.Second)
	r.inventory["max"] = a
	reject := func(id, window string, reset time.Time) {
		u := teamRejection(id, now, reset)
		u.ResponseHeaders = http.Header{unified + window + "-status": {"rejected"}, unified + window + "-reset": u.ResponseHeaders[unified+"reset"]}
		r.recordUsage(u, now)
	}
	reject("max", "5h", maxReset)
	check(now, 0) // The fourth candidate is free.
	r.readings["spent"] = observation{Current: &sample{Used: 100, At: now, Reset: now.Add(12 * time.Hour)}}
	check(now, 0) // A saved balance alone cannot establish a model hold.
	reject("spent", "7d", now.Add(12*time.Hour))
	check(now, 845)
	check(now.Add(2*time.Minute+500*time.Millisecond), 725)
	r.readings["max"] = observation{Current: &sample{Used: 81, At: now, Reset: now.Add(time.Hour)}}
	r.config.Accounts["max"] = rule{Limit: ptr(80)}
	check(now, 3600) // Both the reserve and the 5h hold must clear.
	r.readings["max"] = observation{Current: &sample{Used: 81, At: now, Reset: now.Add(3 * time.Hour)}}
	check(now, 93*60) // Team is now the earliest eligible candidate.
	q.Model, q.RequestedModel = siblingModel, siblingModel
	check(now, 0)
}

func TestAdvisoryBalanceCannotExtendHTTPWait(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a")
	r.config.PacingLongRetryAfter = true
	q := workerRequest()
	q.Headers.Set(pacingHeader, "worker-long")
	r.recordUsage(teamRejection("a", now, now.Add(10*time.Second)), now)
	r.readings["a"] = observation{FiveHour: &sessionSample{Used: ptr(100), At: now, Reset: now.Add(4 * time.Hour)}}
	if got := r.hintSecondsLocked(q, now); got != 10 {
		t.Fatalf("an advisory balance extended the confirmed block to %d seconds", got)
	}
}

func TestRetryForPoolHeldOnlyByEnforcedReserves(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a", "b")
	q := workerRequest()
	r.config.PacingLongRetryAfter = true
	q.Headers.Set(pacingHeader, "worker-long")
	for id, wait := range map[string]time.Duration{"a": time.Hour, "b": 15 * time.Minute} {
		r.config.Accounts[id] = rule{Limit: ptr(80)}
		r.readings[id] = observation{Current: &sample{Used: 80, At: now, Reset: now.Add(wait)}}
	}
	if got := r.hintSecondsLocked(q, now); got != 900 {
		t.Fatalf("reserve gates alone enforce this deadline, got %ds", got)
	}
	delete(r.readings, "a")
	if r.hintSecondsLocked(q, now) != 0 {
		t.Fatal("unknown reserve treated as blocked")
	}
	delete(r.config.Accounts, "a")
	if r.hintSecondsLocked(q, now) != 0 {
		t.Fatal("free alternate treated as blocked")
	}
}

func TestPacingAuthority(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	q := workerRequest()
	for name, mutate := range map[string]func(*router){
		"pilot disabled":     func(r *router) { r.config.PacingRetryAfter = false },
		"unlisted":           func(r *router) { r.config.PacingClients = []string{strings.Repeat("b", 64)} },
		"old host":           func(r *router) { r.config.NativeRestore = false },
		"unavailable":        func(r *router) { r.inventoryReady = false },
		"models unavailable": func(r *router) { r.inventoryError = "missing" },
		"unknown config":     func(r *router) { r.holds.observeAliases(nil, false, false) },
		"alias": func(r *router) {
			r.holds.observeAliases(map[string][]pacingAlias{"claude": {{Name: holdModel, Alias: "other"}}}, false, true)
		},
		"missing registration": func(r *router) { r.observePacingInventoryLocked(r.holds.catalog, nil, now) },
		"stale":                func(r *router) { r.holds.scanned = now.Add(-15 * time.Second) },
		"other provider": func(r *router) {
			r.holds.catalog = append(r.holds.catalog, account{ID: "b", Provider: "other", Models: []string{holdModel}})
		},
		"alternate model spelling": func(r *router) {
			r.holds.catalog = append(r.holds.catalog, account{ID: "b", Provider: "other", Models: []string{" " + strings.ToUpper(holdModel)}})
		},
		"unmonitored": func(r *router) {
			r.holds.catalog = append(r.holds.catalog, account{ID: "api-key", Provider: "claude", Models: []string{holdModel}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := holdRouter(now, "a")
			r.recordUsage(teamRejection("a", now, now.Add(4*time.Second)), now)
			mutate(r)
			if r.hintSecondsLocked(q, now) != 0 {
				t.Fatal("missing proof still triggered hint")
			}
		})
	}
	r := holdRouter(now, "a")
	var live pacingModels
	if err := json.Unmarshal([]byte(`{"credentials":[{"id":"a","provider":"claude","auth_index":"idxa","models":["claude-opus-5-5","claude-sonnet-5-5"]}]}`), &live); err != nil || !r.holds.matches(live) {
		t.Fatal("real registry not recognized", err)
	}
	live.Credentials[0].Models = []string{holdModel}
	if r.holds.matches(live) {
		t.Fatal("changed catalog accepted")
	}
	live.Credentials = append(live.Credentials, live.Credentials[0])
	if r.holds.matches(live) {
		t.Fatal("new credential ignored")
	}
}
