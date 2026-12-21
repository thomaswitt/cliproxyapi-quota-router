package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	pacingHeader      = "X-Quota-Pacing"
	shortRetrySeconds = 30
	// A full five-hour window can include the host's additional cooldown.
	longRetrySeconds = int((fiveHours + time.Minute) / time.Second)
)

func (s settings) maxRetryAfterSeconds() int {
	if !s.Enabled || !s.NativeRestore || !s.PacingRetryAfter || len(s.PacingClients) == 0 {
		return 0
	}
	if s.PacingLongRetryAfter {
		return longRetrySeconds
	}
	return shortRetrySeconds
}

var workerModel = regexp.MustCompile(`^claude-(haiku|sonnet|opus)-[0-9]+(-[0-9]+)*$`)

type pacingRequest struct {
	RequestID, Model, RequestedModel, SourceFormat, ToFormat, CallerScope string
	Headers                                                               http.Header
	Metadata                                                              struct {
		bindingMetadata
		Path string `json:"request_path"`
	}
}

// A marker opts a worker into delays. It never grants access to an account.
// Even invalid or duplicated markers are stripped on the way out.
func (q pacingRequest) eligible() bool {
	_, override := reserveRequest(q.Headers)
	marker := quotaHeader(q.Headers, pacingHeader)
	return !override && (marker == "worker" || marker == "worker-long") &&
		q.RequestID != "" && q.SourceFormat == "claude" && q.ToFormat == "" &&
		q.Metadata.Path == "/v1/messages" && q.RequestedModel == q.Model && workerModel.MatchString(q.Model) &&
		q.Metadata.ID == "" && q.Metadata.Pin == "" && !q.Metadata.Count &&
		q.CallerScope == q.Metadata.Scope && !invalidReserveClient("worker", q.CallerScope)
}

func (r *router) hintSecondsLocked(q pacingRequest, now time.Time) int {
	limit := r.config.maxRetryAfterSeconds()
	if limit == 0 || !slices.Contains(r.config.PacingClients, q.CallerScope) {
		return 0
	}
	// Older workers can abort immediately on long Retry-After values.
	if quotaHeader(q.Headers, pacingHeader) != "worker-long" {
		limit = shortRetrySeconds
	}
	p := r.pacingPoolLocked(q.Model, now)
	wait := p.hintAt.Sub(now)
	if !p.Known || !p.Blocked || !p.canHint || wait <= 0 || wait > time.Duration(limit)*time.Second {
		return 0
	}
	return int(math.Ceil(wait.Seconds()))
}

type pacingModels struct {
	Credentials []struct {
		ID, Provider string
		Index        string `json:"auth_index"`
		Models       []string
	}
}

// The registry is a superset of eligible alternatives. Reconfirm this superset
// immediately before a hint, including non-OAuth providers and newly added
// credentials. A missing, disabled or changed candidate voids the proof.
func (h *pacingHolds) matches(live pacingModels) bool {
	if len(live.Credentials) != len(h.catalog) {
		return false
	}
	byID := make(map[string]account, len(h.catalog))
	for _, a := range h.catalog {
		if a.Disabled || a.Index == "" {
			return false
		}
		byID[a.ID] = a
	}
	for _, c := range live.Credentials {
		a, ok := byID[c.ID]
		if !ok || c.Provider != a.Provider || c.Index != a.Index || !slices.Equal(c.Models, a.Models) {
			return false
		}
		delete(byID, c.ID)
	}
	return true
}

func (r *router) pacingIntercept(raw []byte, now time.Time) (any, error) {
	var q pacingRequest
	if err := decode(raw, &q); err != nil {
		// If another plugin's metadata has an incompatible type, still
		// remove the marker and leave the decision to the host.
		return map[string]any{"ClearHeaders": []string{pacingHeader}}, nil
	}
	if r.workerHeld(q) {
		return reviewRequired(), nil
	}
	r.observeRetry(q, now)
	var present bool
	for k := range q.Headers {
		if strings.EqualFold(k, pacingHeader) {
			present = true
			break
		}
	}
	if !present {
		return struct{}{}, nil
	}
	reply := map[string]any{"ClearHeaders": []string{pacingHeader}}
	if !q.eligible() {
		return reply, nil
	}
	r.mu.RLock()
	wait := r.hintSecondsLocked(q, now)
	r.mu.RUnlock()
	if wait == 0 || hostAPI == nil {
		return reply, nil
	}

	// This callback reads the in-memory registry only. No router lock is
	// held across the host boundary. Re-evaluate the clock and all gates.
	var live pacingModels
	if hostCall("host.auth.models", struct{}{}, &live) != nil {
		return reply, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now = time.Now()
	if !r.holds.matches(live) {
		return reply, nil
	}
	wait = r.hintSecondsLocked(q, now)
	if wait == 0 {
		return reply, nil
	}
	r.notePacingHintLocked(q.RequestID, q.Model, now)
	r.noteRetryWaitLocked(q.RequestID, wait)
	body, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{
		"type": "rate_limit_error", "message": fmt.Sprintf("No account can serve this model yet. Retry in %d seconds.", wait),
	}})
	reply["Terminate"] = true
	reply["StatusCode"] = http.StatusTooManyRequests
	reply["ResponseHeaders"] = http.Header{"Content-Type": {"application/json"}, "Retry-After": {strconv.Itoa(wait)}}
	reply["ResponseBody"] = body
	return reply, nil
}
