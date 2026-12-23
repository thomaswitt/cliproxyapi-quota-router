package main

import (
	"bytes"
	"crypto/sha256"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	usageWindowSeconds = 15 * 60
	maxUsageModels     = 32
	otherModels        = "Other models"
)

// Field names match CLIProxyAPI's pluginapi.UsageRecord. Durations are nanoseconds.
type usageRecord struct {
	APIKey                pacingCaller
	AccessProvider, Alias string
	SelectionID, TraceID  string
	Failure               struct {
		StatusCode int
		Body       refusalFlag
	}
	RequestID, AuthID, Model, ResponseModel string
	SessionID, ParentSessionID              string
	ResponseHeaders                         http.Header
	Generate, Failed, Stream                bool
	RequestedAt                             time.Time
	Latency, TTFT                           time.Duration
	Detail                                  struct {
		InputTokens, OutputTokens, CachedTokens, ReasoningTokens int64
		CacheReadTokens, CacheCreationTokens, TotalTokens        int64
		CacheCreation5mTokens, CacheCreation1hTokens             *int64
	}
}

// Keep only the host's terminal refusal classification. Never carry an
// upstream explanation or response body into the usage queue or history.
type refusalFlag bool

func (f *refusalFlag) UnmarshalJSON(raw []byte) error {
	const prefix = `"claude refusal (reasoning_extraction)`
	*f = refusalFlag(bytes.Equal(raw, []byte(prefix+`"`)) || bytes.HasPrefix(raw, []byte(prefix+":")))
	return nil
}

func (u usageRecord) policyRefusal() bool {
	return u.Failed && u.Failure.StatusCode == http.StatusBadRequest && bool(u.Failure.Body)
}

type outcomes struct {
	Success int64 `json:"success"`
	Failed  int64 `json:"failed"`
}

type tokenCounts struct {
	Input     int64 `json:"input_tokens"`
	Output    int64 `json:"output_tokens"`
	Cached    int64 `json:"cached_tokens"`
	Reasoning int64 `json:"reasoning_tokens"`
}

func (t *tokenCounts) add(from tokenCounts) {
	t.Input += min(max(from.Input, 0), math.MaxInt64-t.Input)
	t.Output += min(max(from.Output, 0), math.MaxInt64-t.Output)
	t.Cached += min(max(from.Cached, 0), math.MaxInt64-t.Cached)
	t.Reasoning += min(max(from.Reasoning, 0), math.MaxInt64-t.Reasoning)
}

type modelUsage struct {
	Model string `json:"model"`
	outcomes
}

type usageStats struct {
	outcomes
	tokenCounts
	cacheActivity
	TTFTSamples int64        `json:"ttft_samples"`
	P95TTFT     *int64       `json:"p95_ttft_ms"`
	Models      []modelUsage `json:"models"`
}

type usageBucket struct {
	cacheActivity
	second int64
	tokens tokenCounts
	models map[string]outcomes
	ttft   map[int]int64
	seen   map[string]struct{}
}

type accountUsage struct {
	buckets       [usageWindowSeconds]*usageBucket
	lastSeenModel map[string]int64
}

func (a *accountUsage) modelKey(model string, second, oldest int64) string {
	model = strings.TrimSpace(model)
	if model == "" || len(model) > 256 {
		return otherModels
	}
	if a.lastSeenModel == nil {
		a.lastSeenModel = make(map[string]int64)
	}
	if prior, ok := a.lastSeenModel[model]; ok {
		a.lastSeenModel[model] = max(prior, second)
		return model
	}
	if len(a.lastSeenModel) >= maxUsageModels {
		for key, last := range a.lastSeenModel {
			if last < oldest {
				delete(a.lastSeenModel, key)
			}
		}
		if len(a.lastSeenModel) >= maxUsageModels {
			return otherModels
		}
	}
	a.lastSeenModel[model] = second
	return model
}

func (a *accountUsage) add(u usageRecord, second, oldest int64) (*usageBucket, usageEvent) {
	slot := &a.buckets[second%usageWindowSeconds]
	if *slot == nil || (*slot).second != second {
		*slot = &usageBucket{second: second, models: make(map[string]outcomes)}
	}
	b := *slot
	// Each native attempt has its own UUID, including a retry on the same connection.
	// Bound duplicate detection for a replay of an already delivered usage callback.
	if u.RequestID != "" && len(u.RequestID) <= 64 {
		if _, exists := b.seen[u.RequestID]; exists {
			return nil, usageEvent{}
		}
		if b.seen == nil {
			b.seen = make(map[string]struct{})
		}
		if len(b.seen) < 128 {
			b.seen[u.RequestID] = struct{}{}
		}
	}
	model := a.modelKey(u.Model, second, oldest)
	event := u.event()
	t := &event.Totals
	counts := b.models[model]
	counts.Failed += t.Failed
	counts.Success += t.Success
	b.models[model] = counts
	b.tokens.add(tokenCounts{t.Input, t.Output, t.Cached, t.Reasoning})
	b.cacheActivity.add(cacheActivity{Read: t.CacheRead, Created: t.CacheCreation})
	if event.TTFTBin >= 0 {
		if b.ttft == nil {
			b.ttft = make(map[int]int64)
		}
		b.ttft[event.TTFTBin]++
	}
	return b, event
}

func (a *accountUsage) stats(now time.Time) usageStats {
	stats := usageStats{Models: []modelUsage{}}
	if a == nil {
		return stats
	}
	models := make(map[string]outcomes)
	var histogram [16*44 + 1]int64 // 2^44 ms exceeds time.Duration's maximum.
	last := now.Unix()
	for _, b := range a.buckets {
		if b == nil || b.second > last || b.second <= last-usageWindowSeconds {
			continue
		}
		stats.tokenCounts.add(b.tokens)
		stats.cacheActivity.add(b.cacheActivity)
		for model, counts := range b.models {
			total := models[model]
			total.Success += counts.Success
			total.Failed += counts.Failed
			models[model] = total
			stats.Success += counts.Success
			stats.Failed += counts.Failed
		}
		for bin, n := range b.ttft {
			histogram[bin] += n
			stats.TTFTSamples += n
		}
	}
	for model, counts := range models {
		stats.Models = append(stats.Models, modelUsage{model, counts})
	}
	sort.Slice(stats.Models, func(i, j int) bool {
		first, second := stats.Models[i], stats.Models[j]
		if n, m := first.Success+first.Failed, second.Success+second.Failed; n != m {
			return n > m
		}
		return first.Model < second.Model
	})
	if stats.TTFTSamples >= 20 {
		rank := stats.TTFTSamples - stats.TTFTSamples/20
		for bin, n := range histogram {
			if rank -= n; rank <= 0 {
				ms := int64(math.Ceil(math.Exp2(float64(bin) / 16)))
				stats.P95TTFT = &ms
				break
			}
		}
	}
	return stats
}

func (r *router) recordUsage(u usageRecord, now time.Time) {
	if u.AuthID == "" {
		return
	}
	at := u.RequestedAt.Add(u.Latency)
	if u.RequestedAt.IsZero() || u.Latency < 0 || at.After(now) {
		at = now
	}
	refused := u.Generate && u.policyRefusal()
	if refused {
		r.holdRefusedWorker(u, at, now)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, monitored := r.inventory[u.AuthID]
	var received quotaWindows
	enqueue := func(a account, event usageEvent) {
		if r.config.saveBindings() && (a.Provider == "claude" || a.Provider == "") {
			event.fiveHourHeaders = u.fiveHourHeaders(received)
		}
		if r.config.projectsEnabled() && (a.Provider == "claude" || a.Provider == "") {
			event.projectRoot = projectRoot(u.SessionID)
			event.projectDir = r.config.ProjectRegistryDir
		}
		r.enqueueUsage(a, u.historyModel(), u.RequestID, at, now, event)
	}
	if !monitored {
		if u.Generate && !r.inventoryReady {
			received = responseQuotaWindows("claude", u.ResponseHeaders, u.RequestedAt, now)
			enqueue(account{ID: u.AuthID}, u.historicalEvent(at, r.trends.resumedAt))
		}
		return
	}
	received = responseQuotaWindows(a.Provider, u.ResponseHeaders, u.RequestedAt, now)
	if windows := r.observePacingUsageLocked(a, u, received, now); windows.Weekly != nil || windows.FiveHour != nil ||
		!windows.FiveHourInvalidAt.IsZero() || !windows.FiveHourStaleAt.IsZero() {
		o := r.readings[u.AuthID]
		// Traffic and the quota endpoint can round differently. A reserve
		// request must not reopen the same week for unmarked workers.
		if prev, next := o.Current, windows.Weekly; prev != nil && next != nil && next.Used < prev.Used && sameWindow(prev.Reset, next.Reset, now) {
			if gate, _ := decision(r.config.Accounts[u.AuthID], prev, now); gate == "limit" {
				windows.Weekly = nil
			}
		}
		applyQuotaWindows(&o, windows, "passive")
		if o.Current != r.readings[u.AuthID].Current {
			// A weekly header alone says nothing about the five-hour window.
			// Postpone the full check only if both readings were renewed.
			if !o.authPaused() && o.FiveHour != r.readings[u.AuthID].FiveHour && o.FiveHour != nil && o.FiveHour.Used != nil {
				o.retryStep = 0
				o.NextAutoRefresh = nextRefresh(now, o.RefreshAfter)
			}
			o.advanceNearReserve(r.config.Accounts[u.AuthID], now)
			r.notifyQuotaWaiters()
		}
		r.observeQuota(u.AuthID, r.readings[u.AuthID], o)
		r.readings[u.AuthID] = o
		r.noteQuotaState(a, o, now)
	}
	if !u.Generate {
		return
	}
	if !u.Failed && at.After(r.last[u.AuthID].At) {
		r.last[u.AuthID] = hit{u.Model, at}
	}
	if refused && a.Provider == "claude" && !at.Before(r.trends.resumedAt) {
		r.trends.usage.noteRefusal(accountKey(a), at.Unix())
	}
	oldest := now.Unix() - usageWindowSeconds + 1
	if at.Unix() < oldest || at.Before(r.startedAt) {
		// The host can deliver queued attempts after a reload. Only the
		// persistent history can recognize an attempt from the previous run.
		enqueue(a, u.historicalEvent(at, r.trends.resumedAt))
		return
	}
	perAccount := r.usage[u.AuthID]
	if perAccount == nil {
		perAccount = &accountUsage{}
		r.usage[u.AuthID] = perAccount
	}
	if b, event := perAccount.add(u, at.Unix(), oldest); b != nil {
		if r.config.saveBindings() {
			event.retryAfter = r.trends.usage.retryEvidence(a.Provider, u, at)
		}
		r.linkSelection(u.SelectionID, selectionReport{provider: a.Provider, account: accountKey(a), model: u.historyModel(), failed: u.Failed, at: now})
		event.Visit = r.trackSession(b, &event.Totals, a.Provider, u, at)
		enqueue(a, event)
	}
}

type cacheActivity struct {
	Read          int64 `json:"cache_read_tokens"`
	Created       int64 `json:"cache_creation_tokens"`
	Tracked       int64 `json:"tracked_requests"`
	Continuations int64 `json:"continuations"`
	Switches      int64 `json:"session_switches"`
}

func (c *cacheActivity) add(other cacheActivity) {
	c.Read += min(max(other.Read, 0), math.MaxInt64-c.Read)
	c.Created += min(max(other.Created, 0), math.MaxInt64-c.Created)
	c.Tracked += other.Tracked
	c.Continuations += other.Continuations
	c.Switches += other.Switches
}

type sessionVisit struct {
	account     string
	at          time.Time
	failedTrace [32]byte
	failedAt    time.Time
	status      int
}

// Compare successful starts, not completion order. A long stream may finish
// after its successor. Separate child sessions must not look like switches.
func (r *router) trackSession(b *usageBucket, totals *usageTotals, provider string, u usageRecord, completed time.Time) *visitSample {
	v := u.visit(completed)
	if v == nil {
		return nil
	}
	at := v.at
	key := v.key(provider)
	last, known := r.sessions[key]
	if u.Failed {
		if known && last.account == u.AuthID && at.After(last.at) && completed.After(last.failedAt) && u.TraceID != "" && len(u.TraceID) <= 64 {
			last.failedTrace = sha256.Sum256([]byte(u.TraceID))
			last.failedAt, last.status = completed, u.Failure.StatusCode
			r.sessions[key] = last
		}
		return nil
	}
	if !known && len(r.sessions) >= 4096 {
		return nil
	}
	if known && !at.After(last.at) {
		return nil
	}
	b.Tracked++
	r.sessions[key] = sessionVisit{account: u.AuthID, at: at}
	comparable := known && at.Sub(last.at) < time.Hour
	if comparable {
		b.Continuations++
		if last.account != u.AuthID {
			b.Switches++
		}
	}
	// Live statistics continue during a pause. Historical comparisons must
	// start with two attempts from the same uninterrupted recording period.
	if at.Before(r.trends.resumedAt) {
		return nil
	}
	totals.Tracked = 1
	if comparable && !last.at.Before(r.trends.resumedAt) {
		totals.Continuations = 1
		if last.account != u.AuthID {
			totals.Switches = 1
			totals.SwitchCacheCreation = totals.CacheCreation
			v.previous = accountKey(account{Provider: provider, ID: last.account})
			v.context = r.switchContext(last, u.TraceID, at)
		}
	}
	return v
}
