package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	retrySession = "22222222-3333-4444-8555-66666666666a"
	retryPrompt  = "55555555-6666-4777-8888-99999999999b"
)

func promptRequest(id string) pacingRequest {
	q := workerRequest()
	q.RequestID = id
	q.Headers = http.Header{}
	q.Headers.Set("X-Claude-Code-Session-Id", retrySession)
	q.Headers.Set("X-Claude-Code-Prompt-Id", retryPrompt)
	q.Headers.Set("X-Claude-Code-Request-Class", "main")
	return q
}

func TestRetryIdentities(t *testing.T) {
	now := time.Now()
	main := promptRequest("main").retryObservation(now)
	worker := sha256.Sum256([]byte("quota-worker:v1\x00" + retrySession))
	if main.kind != "prompt" || main.worker != worker || main.root != [32]byte{} {
		t.Fatal("prompt missing scoped identity or leaked project lookup")
	}
	q := promptRequest("retry")
	q.Headers.Set("X-Claude-Code-Session-Id", strings.ToUpper(retrySession))
	q.Headers.Set("X-Claude-Code-Prompt-Id", strings.ToUpper(retryPrompt))
	q.Headers.Set(pacingHeader, "worker-long")
	if q.retryObservation(now) != main {
		t.Fatal("retry changed identity due to UUID casing, marker or request ID")
	}
	keys := map[[32]byte]bool{main.key: true, {}: true, worker: true}
	check := func(kind string) {
		t.Helper()
		o := q.retryObservation(now)
		if o.kind != kind || keys[o.key] {
			t.Fatalf("expected a separate %s, got %+v", kind, o)
		}
		keys[o.key] = true
	}
	q.CallerScope, q.Metadata.Scope = strings.Repeat("b", 64), strings.Repeat("b", 64)
	check("prompt")
	q.RequestedModel = siblingModel
	check("prompt")
	q.Headers.Set("X-Claude-Code-Session-Id", retryPrompt)
	check("prompt")
	q.Headers.Set("X-Claude-Code-Prompt-Id", retrySession)
	check("prompt")
	q = promptRequest("child")
	q.Headers.Set("X-Claude-Code-Request-Class", "subagent")
	q.Headers.Set("X-Claude-Code-Agent-Id", "a1")
	check("prompt")
	q.Headers.Set("X-Claude-Code-Agent-Id", "a2")
	check("prompt")
	q.Headers.Set("X-Claude-Code-Parent-Agent-Id", "p1")
	check("prompt")
	q.Headers.Set("X-Claude-Code-Agent-Type", "custom")
	check("prompt")
	q.Headers.Set("Idempotency-Key", "fixture-456")
	check("request")
	q.Headers = http.Header{"Idempotency-Key": {"fixture-456"}}
	check("request")
	q.Headers.Set("Idempotency-Key", "fixture-789")
	check("request")
	q.Headers = http.Header{"X-Claude-Code-Session-Id": {retrySession}}
	check("worker")
	w := q.retryObservation(now)
	if w.root != projectRoot("claude:"+retrySession) || w.root == w.key || w.worker != worker {
		t.Fatal("worker, project and job digests not separated")
	}
	q.Headers = nil
	q.Metadata.Session = "claude:" + retrySession
	if q.retryObservation(now) != w {
		t.Fatal("canonical session did not resolve the same worker")
	}
	q.Metadata.Session += ":agent:a2"
	if got := q.retryObservation(now); got.kind != "unknown" || got.worker != worker {
		t.Fatal("subagent linked as a separate worker or lost its root")
	}
}

func TestRetryIdentitiesRejectAmbiguity(t *testing.T) {
	for name, change := range map[string]func(*pacingRequest){
		"prompt without session": func(q *pacingRequest) { q.Headers.Del("X-Claude-Code-Session-Id") },
		"bad session":            func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Session-Id", "non-uuid") },
		"zero prompt": func(q *pacingRequest) {
			q.Headers.Set("X-Claude-Code-Prompt-Id", "00000000-0000-0000-0000-000000000000")
		},
		"two prompts":          func(q *pacingRequest) { q.Headers["x-claude-code-prompt-id"] = []string{retryPrompt} },
		"mixed sessions":       func(q *pacingRequest) { q.Metadata.Session = "claude:" + retryPrompt },
		"scope mismatch":       func(q *pacingRequest) { q.Metadata.Scope = "" },
		"unknown scope":        func(q *pacingRequest) { q.Metadata.Scope, q.CallerScope = "", "" },
		"bad key":              func(q *pacingRequest) { q.Headers.Set("Idempotency-Key", "one,two") },
		"unknown agent":        func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Request-Class", "subagent") },
		"main with agent":      func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Agent-Id", "a") },
		"parent without agent": func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Parent-Agent-Id", "p") },
		"compaction":           func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Compaction", "auto") },
		"auxiliary":            func(q *pacingRequest) { q.Headers.Set("X-Claude-Code-Request-Class", "auxiliary") },
	} {
		t.Run(name, func(t *testing.T) {
			q := promptRequest("ambiguous")
			change(&q)
			if o := q.retryObservation(time.Now()); o.kind != "unknown" || o.key != [32]byte{} || o.root != [32]byte{} {
				t.Fatal("unsafe identity", o)
			}
		})
	}
}

func TestRetryTerminalObservations(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	h := &r.trends.usage
	for i, tc := range []struct {
		outcome string
		code    int
		status  string
	}{
		{"rejected", 429, "429"}, {"failed", 429, "429"}, {"succeeded", 200, "succeeded"},
		{"failed", 400, "failed"}, {"rejected", 503, "failed"}, {"cancelled", 0, "canceled"}, {"other", 0, "unknown"},
	} {
		q := promptRequest(fmt.Sprintf("private-%d", i))
		raw, _ := json.Marshal(q)
		if reply, err := r.pacingIntercept(raw, now); err != nil || reply != (struct{}{}) {
			t.Fatal("unmarked request changed", reply, err)
		}
		r.observeRequest(q.RequestID, "b", holdModel, now).rejection = "weekly_reserve_429"
		r.observeRequest(q.RequestID, "b", holdModel, now)
		if len(h.retries) != i {
			t.Fatal("provider attempt counted as a terminal outcome")
		}
		end := now.Add(time.Second)
		for range 2 {
			r.recordRequestOutcome(q.RequestID, tc.outcome, tc.code, end)
		}
		if len(h.retries) != i+1 || len(h.retryPending) != 0 {
			t.Fatal("duplicate, absent or unresolved terminal callback")
		}
		got := h.retries[i]
		if got.status != tc.status || got.wait != 0 || got.at != end || got.started != now || got.key != h.retries[0].key {
			t.Fatalf("unexpected %s event: %+v", tc.status, got)
		}
	}
	for _, private := range []string{"private-", retrySession, retryPrompt} {
		if strings.Contains(fmt.Sprint(h.retries), private) {
			t.Fatal("raw identifier retained")
		}
	}
}

func TestRetryHintsAndConcurrentStarts(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	h := &r.trends.usage
	parallel := promptRequest("parallel")
	r.observeRetry(parallel, now)
	r.observeRequest(parallel.RequestID, "b", holdModel, now)
	for id, code := range map[string]int{"confirmed": 429, "mismatch": 403} {
		q := promptRequest(id)
		q.Headers.Set(pacingHeader, "worker-long")
		r.observeRetry(q, now.Add(time.Second))
		r.notePacingHintLocked(id, holdModel, now.Add(time.Second))
		r.noteRetryWaitLocked(id, 90)
		r.recordRequestOutcome(id, "rejected", code, now.Add(2*time.Second))
	}
	r.recordRequestOutcome(parallel.RequestID, "succeeded", 200, now.Add(3*time.Second))
	if len(h.retries) != 2 || h.retries[0].status != "429" || h.retries[0].wait != 90 || h.retries[1].wait != 0 ||
		h.retries[0].key != h.retries[1].key || !h.retries[1].started.Before(h.retries[0].at) || len(h.retryPending) != 0 {
		t.Fatal("hint confirmation or parallel request start lost", h.retries)
	}
}

func TestRetryBeforeInventoryAndConflictingRequestIDs(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	h := &r.trends.usage
	inventory := r.inventory
	r.inventory, r.inventoryReady = nil, false
	for _, id := range []string{"initial", "conflict", "ignored"} {
		q := promptRequest(id)
		r.observeRetry(q, now)
		if id == "conflict" {
			q.Headers.Set("X-Claude-Code-Prompt-Id", retrySession)
		}
		r.observeRetry(q, now.Add(time.Second))
		candidate := "b"
		if id == "ignored" {
			candidate = "unknown"
		}
		r.observeRequest(id, candidate, holdModel, now.Add(time.Second))
		r.recordRequestOutcome(id, "failed", 429, now.Add(2*time.Second))
		r.recordRequestOutcome(id, "succeeded", 200, now.Add(3*time.Second))
	}
	if len(h.retries) != 0 {
		t.Fatal("terminal result attributed before provider was known")
	}
	r.resolveRequests(inventory, now.Add(time.Minute))
	seen := map[string]int{}
	for _, e := range h.retries {
		seen[e.kind]++
		if e.started != now || e.at != now.Add(2*time.Second) || e.status != "429" {
			t.Fatal("inventory wait changed callback timestamps or outcome", e)
		}
	}
	if len(h.retryPending) != 0 || len(h.retries) != 2 || seen["prompt"] != 1 || seen["unknown"] != 1 {
		t.Fatal("duplicate, conflicting or unmonitored identity misattributed", h.retries)
	}
}

func TestRetryObservationsRequireMonitoredMessages(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now()
	h := &r.trends.usage
	q := promptRequest("other")
	for _, field := range []*string{&q.SourceFormat, &q.Metadata.Path, &q.RequestID} {
		value := *field
		*field = ""
		r.observeRetry(q, now)
		*field = value
	}
	q.Metadata.Count = true
	r.observeRetry(q, now)
	q.Metadata.Count = false
	r.config.HistoryEnabled = false
	r.observeRetry(q, now)
	r.config.HistoryEnabled = true
	if len(h.retryPending) != 0 {
		t.Fatal("observed non-message or disabled history")
	}
	r.inventory["codex"] = account{ID: "codex", Provider: "codex"}
	for _, account := range []string{"codex", "unmonitored"} {
		r.observeRetry(q, now)
		r.observeRequest(q.RequestID, account, holdModel, now)
		r.recordRequestOutcome(q.RequestID, "failed", 429, now)
	}
	r.observeRetry(q, now)
	r.observeRequest(q.RequestID, "b", holdModel, now)
	r.trends.resumedAt = now.Add(time.Second)
	r.recordRequestOutcome(q.RequestID, "failed", 429, r.trends.resumedAt)
	if len(h.retries) != 0 || len(h.retryPending) != 0 {
		t.Fatal("unmonitored or paused request retained")
	}
	q.Headers = nil
	for _, code := range []int{503, 429} {
		r.observeRetry(q, r.trends.resumedAt)
		r.observeRequest(q.RequestID, "b", holdModel, r.trends.resumedAt)
		r.recordRequestOutcome(q.RequestID, "failed", code, r.trends.resumedAt)
	}
	if len(h.retries) != 1 || h.retries[0].kind != "unknown" || h.retries[0].status != "429" {
		t.Fatal("unattributed 429 should be counted once")
	}
}

func TestRetryObservationBounds(t *testing.T) {
	r, _ := bindingFixture(t)
	h := &r.trends.usage
	now := time.Now()
	q := promptRequest("private")
	for i := range maxPendingUsage + 1 {
		q.RequestID = fmt.Sprint(i)
		r.observeRetry(q, now)
	}
	if len(h.retryPending) != maxPendingUsage || h.dropped != 1 {
		t.Fatal("pending observations unbounded")
	}
	r.resolveRequests(nil, now.Add(time.Hour))
	if len(h.retryPending) != 0 {
		t.Fatal("unanswered observations never expired")
	}
	h.retries = make([]retryEvent, maxPendingUsage)
	r.observeRetry(q, now)
	r.observeRequest(q.RequestID, "b", holdModel, now)
	r.recordRequestOutcome(q.RequestID, "failed", 429, now)
	if len(h.retries) != maxPendingUsage || h.dropped != 2 {
		t.Fatal("unbounded history queue")
	}
}
