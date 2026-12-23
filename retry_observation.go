package main

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"time"
)

// Only digests pass from the interceptor to the history writer. A prompt
// spans multiple turns, so it is weaker evidence than an idempotency key.
type retryEvent struct {
	key, root, worker   [32]byte
	model, kind, status string
	at, started         time.Time
	wait                int
}

type retryObservation retryEvent

// Distinguish an omitted header from an ambiguous one. A duplicate prompt
// or agent ID must not silently turn a subagent into its parent worker.
func retryHeader(headers http.Header, name string) (string, bool) {
	var value string
	for k, values := range headers {
		if !strings.EqualFold(k, name) {
			continue
		}
		if value != "" || len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 255 {
			return "", false
		}
		value = values[0]
		for i := range len(value) {
			if value[i] < '!' || value[i] > '~' || value[i] == ',' {
				return "", false
			}
		}
	}
	return value, true
}

func retryUUID(id string) bool {
	return len(id) == 36 && id != "00000000-0000-0000-0000-000000000000" && projectSession.MatchString("claude:"+id)
}

func (q pacingRequest) claudeSession() (string, []string, bool) {
	session, ok := retryHeader(q.Headers, "x-claude-code-session-id")
	if !ok || session != "" && !retryUUID(session) {
		return "", nil, false
	}
	var agents []string
	if canonical := q.Metadata.Session; canonical != "" {
		if len(canonical) > 1024 || !projectSession.MatchString(canonical) {
			return "", nil, false
		}
		path := strings.Split(strings.TrimPrefix(canonical, "claude:"), ":agent:")
		if !retryUUID(path[0]) || session != "" && !strings.EqualFold(session, path[0]) {
			return "", nil, false
		}
		session, agents = path[0], path[1:]
	}
	return strings.ToLower(session), agents, true
}

func (q pacingRequest) retryObservation(now time.Time) retryObservation {
	model := q.RequestedModel
	if model == "" {
		model = q.Model
	}
	o := retryObservation{model: model, kind: "unknown", started: now}
	if !modelName.MatchString(model) {
		o.model = otherModels
		return o
	}
	const prefix = "x-claude-code-"
	session, agents, ok := q.claudeSession()
	if !ok {
		return o
	}
	if session != "" {
		o.worker = sha256.Sum256([]byte("quota-worker:v1\x00" + session))
	}
	if len(q.CallerScope) != sha256.Size*2 || invalidReserveClient("worker", q.CallerScope) || q.Metadata.Scope != q.CallerScope {
		return o
	}
	class, classOK := retryHeader(q.Headers, prefix+"request-class")
	agent, agentOK := retryHeader(q.Headers, prefix+"agent-id")
	parent, parentOK := retryHeader(q.Headers, prefix+"parent-agent-id")
	role, roleOK := retryHeader(q.Headers, prefix+"agent-type")
	compaction, compactionOK := retryHeader(q.Headers, prefix+"compaction")
	if !classOK || !agentOK || !parentOK || !roleOK || !compactionOK || compaction != "" {
		return o
	}
	if n := len(agents); n > 0 {
		if agent != "" && agent != agents[n-1] || n > 1 && parent != "" && parent != agents[n-2] {
			return o
		}
		agent = agents[n-1]
		if n > 1 {
			parent = agents[n-2]
		}
	}
	if class != "" && class != "main" && class != "subagent" ||
		class == "main" && agent != "" || agent == "" && (class == "subagent" || parent != "" || role != "") {
		return o
	}
	idempotency, keyOK := retryHeader(q.Headers, "Idempotency-Key")
	prompt, promptOK := retryHeader(q.Headers, prefix+"prompt-id")
	if !keyOK || !promptOK || prompt != "" && !retryUUID(prompt) {
		return o
	}
	switch {
	case idempotency != "":
		o.kind = "request"
	case prompt != "" && session != "":
		o.kind = "prompt"
	case session != "" && agent == "":
		o.kind = "worker"
		o.root = projectRoot("claude:" + session)
	default:
		return o
	}
	o.key = sha256.Sum256([]byte(strings.Join([]string{
		"quota-retry:v1", q.CallerScope, model, o.kind, session, class, agent, parent, role, strings.ToLower(prompt), idempotency,
	}, "\x00")))
	return o
}

func (r *router) observeRetry(q pacingRequest, now time.Time) {
	if q.RequestID == "" || q.SourceFormat != "claude" || q.ToFormat != "" || q.Metadata.Path != "/v1/messages" || q.Metadata.Count {
		return
	}
	// Parse and hash untrusted headers outside the routing lock.
	id := sha256.Sum256([]byte(q.RequestID))
	o := q.retryObservation(now)
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.config.saveBindings() || now.Before(r.trends.resumedAt) {
		return
	}
	h := &r.trends.usage
	if previous, exists := h.retryPending[id]; exists {
		if previous.key != o.key || previous.worker != o.worker || previous.model != o.model {
			// A repeated callback is harmless. Conflicting identities for the
			// same request ID cannot support a later attribution.
			h.retryPending[id] = retryObservation{model: previous.model, started: previous.started, kind: "unknown"}
		}
		return
	}
	if len(h.retryPending) >= maxPendingUsage {
		h.dropped++
		return
	}
	if h.retryPending == nil {
		h.retryPending = make(map[[32]byte]retryObservation)
	}
	h.retryPending[id] = o
}

func (r *router) noteRetryWaitLocked(requestID string, seconds int) {
	h := &r.trends.usage
	id := sha256.Sum256([]byte(requestID))
	if o, ok := h.retryPending[id]; ok {
		o.wait = seconds
		h.retryPending[id] = o
	}
}

// The terminal callback is authoritative. Intermediate provider failures,
// generated hints and successful fallbacks must never manufacture a 429.
func (r *router) finishRetryLocked(id [32]byte, model, detail string, now time.Time) {
	h := &r.trends.usage
	o, ok := h.retryPending[id]
	delete(h.retryPending, id)
	if !ok || !r.config.saveBindings() || o.started.Before(r.trends.resumedAt) ||
		now.Before(o.started) || now.Sub(o.started) >= time.Hour || o.model != model {
		return
	}
	e := retryEvent(o)
	e.at, e.wait = now, 0
	switch detail {
	case "pacing_429":
		e.status, e.wait = "429", o.wait
	case "weekly_reserve_429", "weekly_exhausted_429", "five_hour_429", "other_429":
		e.status = "429"
	case "succeeded", "succeeded_after_gate":
		e.status = "succeeded"
	case "failed", "rejected", "quota_unknown_503", "other_503":
		e.status = "failed"
	case "canceled":
		e.status = "canceled"
	default:
		e.status = "unknown"
	}
	if e.kind == "unknown" && e.status != "429" {
		return
	}
	if len(h.retries) >= maxPendingUsage {
		h.dropped++
		return
	}
	h.retries = append(h.retries, e)
}
