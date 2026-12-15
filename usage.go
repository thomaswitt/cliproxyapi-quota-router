package main

import (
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
	RequestID, AuthID, Model   string
	SessionID, ParentSessionID string
	ResponseHeaders            http.Header
	Generate, Failed, Stream   bool
	RequestedAt                time.Time
	Latency, TTFT              time.Duration
	Detail                     struct {
		InputTokens, OutputTokens, CachedTokens, ReasoningTokens int64
		CacheReadTokens, CacheCreationTokens                     int64
	}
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

func (a *accountUsage) add(u usageRecord, second, oldest int64) *usageBucket {
	slot := &a.buckets[second%usageWindowSeconds]
	if *slot == nil || (*slot).second != second {
		*slot = &usageBucket{second: second, models: make(map[string]outcomes)}
	}
	b := *slot
	// Each native attempt has its own UUID, including a retry on the same connection.
	// Bound duplicate detection for a replay of an already delivered usage callback.
	if u.RequestID != "" && len(u.RequestID) <= 64 {
		if _, exists := b.seen[u.RequestID]; exists {
			return nil
		}
		if b.seen == nil {
			b.seen = make(map[string]struct{})
		}
		if len(b.seen) < 128 {
			b.seen[u.RequestID] = struct{}{}
		}
	}
	model := a.modelKey(u.Model, second, oldest)
	counts := b.models[model]
	if u.Failed {
		counts.Failed++
	} else {
		counts.Success++
	}
	b.models[model] = counts
	b.tokens.add(tokenCounts{u.Detail.InputTokens, u.Detail.OutputTokens, u.Detail.CachedTokens, u.Detail.ReasoningTokens})
	b.cacheActivity.add(cacheActivity{Read: u.Detail.CacheReadTokens, Created: u.Detail.CacheCreationTokens})
	if u.Stream && !u.Failed && u.TTFT > 0 {
		if b.ttft == nil {
			b.ttft = make(map[int]int64)
		}
		// 16 bins per doubling, with a 1 ms floor. time.Duration bounds the indices.
		ms := float64(u.TTFT) / float64(time.Millisecond)
		bin := max(0, int(math.Ceil(16*math.Log2(ms))))
		b.ttft[bin]++
	}
	return b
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
	r.mu.Lock()
	defer r.mu.Unlock()
	a, monitored := r.inventory[u.AuthID]
	if !monitored {
		return
	}
	if windows := responseQuotaWindows(a.Provider, u.ResponseHeaders, u.RequestedAt, now); windows.Weekly != nil || windows.FiveHour != nil {
		o := r.readings[u.AuthID]
		applyQuotaWindows(&o, windows, "passive")
		if o.Current != r.readings[u.AuthID].Current {
			o.NextAutoRefresh = nextRefresh(now, o.RefreshAfter)
		}
		r.observeQuota(u.AuthID, r.readings[u.AuthID], o)
		r.readings[u.AuthID] = o
	}
	if !u.Generate {
		return
	}
	at := u.RequestedAt.Add(u.Latency)
	if u.RequestedAt.IsZero() || u.Latency < 0 || at.After(now) {
		at = now
	}
	if !u.Failed && at.After(r.last[u.AuthID].At) {
		r.last[u.AuthID] = hit{u.Model, at}
	}
	oldest := now.Unix() - usageWindowSeconds + 1
	if at.Before(r.startedAt) || at.Unix() < oldest {
		return
	}
	perAccount := r.usage[u.AuthID]
	if perAccount == nil {
		perAccount = &accountUsage{}
		r.usage[u.AuthID] = perAccount
	}
	if b := perAccount.add(u, at.Unix(), oldest); b != nil {
		r.trackSession(b, a.Provider, u, at)
	}
}

type cacheActivity struct {
	Read     int64 `json:"cache_read_tokens"`
	Created  int64 `json:"cache_creation_tokens"`
	Tracked  int64 `json:"tracked_requests"`
	Switches int64 `json:"session_switches"`
}

func (c *cacheActivity) add(other cacheActivity) {
	c.Read += min(max(other.Read, 0), math.MaxInt64-c.Read)
	c.Created += min(max(other.Created, 0), math.MaxInt64-c.Created)
	c.Tracked += other.Tracked
	c.Switches += other.Switches
}

type sessionVisit struct {
	account string
	at      time.Time
}

// Compare successful starts, not completion order. A long stream may finish
// after its successor. Separate child sessions must not look like switches.
func (r *router) trackSession(b *usageBucket, provider string, u usageRecord, completed time.Time) {
	if u.Failed || u.Model == "" || strings.TrimSpace(u.SessionID) == "" || len(u.SessionID) > 1024 {
		return
	}
	at := u.RequestedAt
	if at.IsZero() || at.After(completed) {
		at = completed
	}
	key := sha256.Sum256([]byte(provider + "\x00" + u.Model + "\x00" + u.SessionID))
	last, known := r.sessions[key]
	if !known && len(r.sessions) >= 4096 {
		return
	}
	if known && !at.After(last.at) {
		return
	}
	b.Tracked++
	if known && at.Sub(last.at) < time.Hour && last.account != u.AuthID {
		b.Switches++
	}
	r.sessions[key] = sessionVisit{u.AuthID, at}
}
