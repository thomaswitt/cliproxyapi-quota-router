package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const pluginID = "weekly-quota-router"
const pluginVersion = "0.13.1"
const manualRefreshInterval = 30 * time.Second
const maxConcurrentChecks = 4

type rule struct {
	Limit  *float64       `json:"limit" yaml:"limit"`
	Until  *time.Time     `json:"override_until,omitempty" yaml:"override_until"`
	Access *reserveAccess `json:"reserve_access,omitempty" yaml:"reserve_access"`
}
type settings struct {
	ProjectRegistryDir       string            `yaml:"project_registry_dir"`
	WorkerReviewDir          string            `yaml:"worker_review_dir"`
	ProjectAliases           map[string]string `yaml:"project_aliases"`
	Enabled                  bool              `yaml:"enabled"`
	Accounts                 map[string]rule   `yaml:"accounts"`
	ReserveClients           map[string]string `yaml:"reserve_clients"`
	PacingObserve            bool              `yaml:"pacing_observe"`
	PacingRetryAfter         bool              `yaml:"pacing_retry_after"`
	PacingLongRetryAfter     bool              `yaml:"pacing_long_retry_after"`
	PacingClients            []string          `yaml:"pacing_clients"`
	HistoryPath              string            `yaml:"history_path"`
	HistoryEnabled           bool              `yaml:"history_enabled"`
	ClaudeRouting            bool              `yaml:"claude_routing"`
	CodexRouting             bool              `yaml:"codex_routing"`
	RoutingSupported         bool              `yaml:"-"`
	BindingOutcomesSupported bool              `yaml:"-"`
	BindingRestoreStart      int64             `yaml:"-"`
	NativeRestore            bool              `yaml:"-"`
	AutoRefresh              bool              `yaml:"auto_refresh"`
}

func parseSettings(raw []byte) (settings, error) {
	s := settings{HistoryEnabled: true, ClaudeRouting: true, AutoRefresh: true, PacingObserve: true}
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return s, errors.New("Invalid plugin configuration")
	}
	path, err := historyPath(s.HistoryPath)
	if err != nil {
		return s, err
	}
	s.HistoryPath = path
	if s.ProjectRegistryDir != "" {
		if s.ProjectRegistryDir, err = historyPath(s.ProjectRegistryDir); err != nil {
			return s, errors.New("project_registry_dir must be absolute or start with ~/")
		}
	}
	if s.WorkerReviewDir != "" {
		s.WorkerReviewDir, err = historyPath(s.WorkerReviewDir)
		if err != nil || !s.validReviewDirectories() {
			return s, errors.New("worker_review_dir and project_registry_dir must be separate, existing private directories (mode 0700)")
		}
	}
	for id, label := range s.ProjectAliases {
		if !projectID.MatchString(id) || !projectLabelValid(label) {
			return s, errors.New("Invalid project alias")
		}
	}
	maps.DeleteFunc(s.ReserveClients, invalidReserveClient)
	for id, r := range s.Accounts {
		if strings.TrimSpace(id) == "" || (r.Limit != nil && (math.IsNaN(*r.Limit) || *r.Limit < 0 || *r.Limit > 100)) {
			return s, errors.New("Weekly limit must be between 0 and 100")
		}
	}
	return s, nil
}

type account struct {
	ID          string    `json:"id"`
	Index       string    `json:"auth_index"`
	Provider    string    `json:"provider"`
	Name        string    `json:"name"`
	Email       string    `json:"email"`
	Source      string    `json:"source"`
	AccountType string    `json:"account_type"`
	Priority    int       `json:"priority"`
	Disabled    bool      `json:"disabled"`
	Unavailable bool      `json:"unavailable"`
	Status      string    `json:"status"`
	ModTime     time.Time `json:"modtime,omitzero"`
	LastRefresh time.Time `json:"last_refresh,omitzero"`
	NextRetry   time.Time `json:"next_retry_after"`
	Models      []string  `json:"models"`
}
type observation struct {
	retryStep           int
	WeeklyBlockedUntil  time.Time `json:"weekly_blocked_until,omitzero"`
	nextPlanRead        time.Time
	Plan                quotaPlan      `json:"plan,omitzero"`
	LastCheckSuccess    time.Time      `json:"last_check_success,omitzero"`
	LastCheckError      time.Time      `json:"last_check_error,omitzero"`
	LastCheckErrorClass string         `json:"last_check_error_class,omitempty"`
	AuthPausedAt        time.Time      `json:"auth_paused_at,omitzero"`
	Current             *sample        `json:"sample"`
	WeeklyAbsentAt      time.Time      `json:"weekly_absent_at,omitzero"`
	FiveHour            *sessionSample `json:"five_hour"`
	FiveHourSource      string         `json:"five_hour_source,omitempty"`
	FiveHourAbsentAt    time.Time      `json:"five_hour_absent_at,omitzero"`
	FiveHourNullAt      time.Time      `json:"five_hour_null_at,omitzero"`
	FiveHourInvalidAt   time.Time      `json:"five_hour_invalid_at,omitzero"`
	FiveHourMissingAt   time.Time      `json:"five_hour_missing_at,omitzero"`
	FiveHourStaleAt     time.Time      `json:"five_hour_stale_at,omitzero"`
	Previous            *sample        `json:"previous,omitempty"`
	Error               string         `json:"error,omitempty"`
	SampleSource        string         `json:"sample_source,omitempty"`
	RefreshAfter        time.Time      `json:"refresh_after,omitzero"`
	NextAutoRefresh     time.Time      `json:"next_auto_refresh,omitzero"`
	Refreshing          bool           `json:"refreshing,omitempty"`
}
type hit struct {
	Model string    `json:"model"`
	At    time.Time `json:"at"`
}
type attempt struct {
	afterWait             bool
	ID, Model, chartModel string
	binding               bindingPoint
}
type row struct {
	account
	observation
	AutoRefreshPaused bool            `json:"auto_refresh_paused,omitempty"`
	ModelHolds        []pacingHold    `json:"model_holds,omitempty"`
	Policy            rule            `json:"policy"`
	Access            *reserveGrant   `json:"reserve_access,omitempty"`
	Active            map[string]int  `json:"active"`
	Usage             usageStats      `json:"usage"`
	Last              *hit            `json:"last,omitempty"`
	LastActiveAt      time.Time       `json:"last_active_at,omitzero"`
	LastRefusalAt     time.Time       `json:"last_refusal_at,omitzero"`
	Fresh             bool            `json:"fresh"`
	FiveHourFresh     bool            `json:"five_hour_fresh"`
	Override          bool            `json:"override"`
	Gate              string          `json:"gate"`
	Forecast          accountForecast `json:"forecast"`
}
type router struct {
	quotaWaits
	pendingReviews  sync.Map // workerReviewKey → refusal time until the marker can be written
	holds           pacingHolds
	pacing          pacingMonitor
	mu              sync.RWMutex
	lifecycle       sync.Mutex
	bindingIO       sync.Mutex
	config          settings
	grants          map[string]*reserveGrant
	inventory       map[string]account
	readings        map[string]observation
	active          map[string]attempt
	seenModels      map[string]int64
	history         *activityHistory
	providerHistory map[string]*activityHistory
	startedAt       time.Time
	usage           map[string]*accountUsage
	sessions        map[[32]byte]sessionVisit
	preferences     map[string]preferenceStats
	restore         bindingRestore
	trends          quotaHistory
	last            map[string]hit
	lastActive      map[string]time.Time
	inventoryError  string
	inventoryReady  bool
	hostProxy       *string // nil until the host supplies an explicit proxy setting
	checks          map[string]context.CancelFunc
	cancel          context.CancelFunc
	stopHistory     func()
	done            chan struct{}
	wake            chan struct{}
}

func newRouter() *router {
	now := time.Now()
	return &router{
		inventory: map[string]account{}, readings: map[string]observation{},
		checks: make(map[string]context.CancelFunc),
		active: map[string]attempt{}, last: map[string]hit{}, lastActive: map[string]time.Time{},
		seenModels: map[string]int64{},
		startedAt:  now, usage: map[string]*accountUsage{},
		sessions: make(map[[32]byte]sessionVisit), trends: newQuotaHistory(),
		preferences: make(map[string]preferenceStats),
		history:     newActivityHistory(now), wake: make(chan struct{}, 1),
		providerHistory: map[string]*activityHistory{
			"claude": newActivityHistory(now), "codex": newActivityHistory(now),
		},
	}
}
func (r *router) configure(s settings) {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.prepareRestore(s)
	r.applySettings(s)
	if !s.Enabled {
		r.stopWorker()
		return
	}
	if r.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		r.done = make(chan struct{})
		go func() { defer close(r.done); r.run(ctx) }()
	}
}
func (r *router) stopWorker() {
	if r.cancel != nil {
		r.cancel()
		<-r.done
		r.cancel = nil
	}
	if r.stopHistory != nil {
		r.stopHistory()
		r.stopHistory = nil
	}
}
func (r *router) stop() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.mu.Lock()
	r.config.Enabled = false
	r.notifyQuotaWaiters()
	r.setHostProxyLocked(nil)
	r.mu.Unlock()
	r.stopWorker()
}
func (r *router) run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var checks sync.WaitGroup
	defer checks.Wait()
	r.scanInventory()
	// Give the host one early rescan after it has loaded its auth files.
	var retry <-chan time.Time
	r.mu.RLock()
	if !r.inventoryReady && r.quotaStartup(time.Now()) {
		retry = time.After(500 * time.Millisecond)
	}
	r.mu.RUnlock()
	for {
		r.startRefreshes(ctx, &checks)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.scanInventory()
		case <-retry:
			retry = nil
			r.scanInventory()
		case <-r.wake:
		}
	}
}

type refreshScope struct {
	Provider  string `json:"provider,omitempty"`
	AccountID string `json:"account_id,omitempty"`
}

type refreshResult struct {
	Accepted  bool `json:"accepted"`
	Scheduled int  `json:"scheduled"`
	Skipped   int  `json:"skipped"`
}

func (r *router) requestRefresh(scope refreshScope, now time.Time) (refreshResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.config.Enabled || !r.inventoryReady || r.hostProxy == nil {
		return refreshResult{}, errors.New("Connections and proxy settings are not ready")
	}
	result := refreshResult{Accepted: true}
	for id, a := range r.inventory {
		if scope.Provider != "" && a.Provider != scope.Provider || scope.AccountID != "" && id != scope.AccountID {
			continue
		}
		o := r.readings[id]
		// A paused account requires an explicit check from its own details.
		if a.Disabled || o.Refreshing || now.Before(o.RefreshAfter) || (o.authPaused() && scope.AccountID == "") {
			result.Skipped++
			continue
		}
		o.Refreshing = true
		o.RefreshAfter = now.Add(manualRefreshInterval)
		r.readings[id] = o
		result.Scheduled++
	}
	if result.Scheduled > 0 {
		r.signalRefresh()
	}
	return result, nil
}

func (r *router) signalRefresh() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *router) setHostProxyLocked(proxy *string) {
	if r.hostProxy == nil && proxy == nil || r.hostProxy != nil && proxy != nil && *r.hostProxy == *proxy {
		return
	}
	r.hostProxy = proxy
	r.notifyQuotaWaiters()
	for _, cancel := range r.checks {
		cancel()
	}
	// A click on a previous route must never be replayed after reconfiguration.
	for id, o := range r.readings {
		if o.Refreshing {
			o.Refreshing = false
			r.readings[id] = o
		}
	}
	if proxy != nil && r.config.AutoRefresh {
		r.signalRefresh()
	}
}
func (r *router) scanInventory() {
	var list struct{ Files []account }
	if err := hostCall("host.auth.list", struct{}{}, &list); err != nil {
		r.mu.Lock()
		r.inventoryError = "Unable to load connections"
		r.inventoryReady = false
		r.resolveRequests(nil, time.Now())
		r.notifyQuotaWaiters()
		r.mu.Unlock()
		return
	}
	var modelList struct {
		Credentials []struct {
			ID     string
			Models []string
		}
	}
	modelErr := hostCall("host.auth.models", struct{}{}, &modelList)
	models := map[string][]string{}
	for _, it := range modelList.Credentials {
		models[it.ID] = it.Models
	}
	now := time.Now()
	plans := r.readClaudeMetadata(list.Files, now)
	inventory := map[string]account{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range list.Files {
		if r.providerHistory[a.Provider] == nil || a.ID == "" || a.Source != "file" || a.AccountType == "api_key" {
			continue
		}
		a.Models = models[a.ID]
		inventory[a.ID] = a
	}
	// The first list can succeed before the host has registered any OAuth
	// files. That snapshot must not invalidate saved assignments or turn a
	// pending quota check into a credential veto.
	if !r.inventoryReady && len(r.inventory) == 0 && len(inventory) == 0 && r.quotaStartup(now) &&
		(len(r.restore.points) > 0 || len(r.config.Accounts) > 0) {
		return
	}
	r.inventoryReady = true
	r.inventoryError = ""
	if modelErr != nil {
		r.inventoryError = "Unable to load models"
	}
	r.replaceInventory(inventory, now)
	r.observePacingInventoryLocked(list.Files, models, now)
	for id, plan := range plans {
		o := r.readings[id]
		o.Plan = plan
		o.nextPlanRead = now.Add(time.Hour)
		r.readings[id] = o
		r.noteQuotaState(inventory[id], o, now)
	}
	for id := range r.readings {
		a, exists := inventory[id]
		if !exists || a.Disabled {
			if cancel := r.checks[id]; cancel != nil {
				cancel()
			}
		}
		if !exists {
			delete(r.readings, id)
		} else if a.Disabled {
			o := r.readings[id]
			o.Refreshing = false
			r.readings[id] = o
		}
	}
}

type refreshJob struct {
	account
	source string
}

// Spread background reads across accounts. A longer provider backoff always wins.
func nextRefresh(now, retryAfter time.Time) time.Time {
	next := now.Add(45*time.Minute + rand.N(30*time.Minute+1))
	if next.Before(retryAfter) {
		return retryAfter
	}
	return next
}

// Only take work that can start now. Give clicks priority and reconsider any
// remaining accounts against the latest traffic when a slot becomes available.
func (r *router) dueRefreshes(now time.Time) []refreshJob {
	free := maxConcurrentChecks - len(r.checks)
	if free <= 0 {
		return nil
	}
	var due, automatic []refreshJob
	for id, a := range r.inventory {
		if a.Disabled || r.checks[id] != nil {
			continue
		}
		o := r.readings[id]
		if o.Refreshing {
			due = append(due, refreshJob{a, "manual"})
			if len(due) == free {
				return due
			}
		} else if len(automatic) < free && r.config.AutoRefresh && r.inventoryReady && !o.authPaused() &&
			!now.Before(o.NextAutoRefresh) && !now.Before(o.RefreshAfter) {
			automatic = append(automatic, refreshJob{a, "automatic"})
		}
	}
	for _, job := range automatic[:min(free-len(due), len(automatic))] {
		o := r.readings[job.ID]
		o.Refreshing = true
		r.readings[job.ID] = o
		due = append(due, job)
	}
	return due
}

func (r *router) startRefreshes(ctx context.Context, workers *sync.WaitGroup) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.config.Enabled || r.hostProxy == nil || ctx.Err() != nil {
		return
	}
	if r.starting && r.inventoryReady {
		r.starting = false
		r.notifyQuotaWaiters()
	}
	proxy := *r.hostProxy
	for _, job := range r.dueRefreshes(time.Now()) {
		check, cancel := context.WithCancel(ctx)
		r.checks[job.ID] = cancel
		workers.Go(func() {
			s, err := fetchQuota(check, job, proxy)
			r.record(check, job.ID, job.source, s, err, time.Now())
			cancel()
			r.mu.Lock()
			delete(r.checks, job.ID)
			r.mu.Unlock()
			r.signalRefresh()
		})
	}
}
func (r *router) record(ctx context.Context, id, source string, windows *quotaWindows, err error, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	o := r.readings[id]
	o.Refreshing = false
	o.RefreshAfter = now.Add(manualRefreshInterval)
	if windows != nil {
		applyQuotaWindows(&o, *windows, source)
		r.observeQuota(id, r.readings[id], o)
	}
	if err != nil {
		class := quotaCheckFailure(err)
		if r.inventory[id].Provider == "claude" && class == "authentication" {
			o.nextPlanRead = time.Time{}
			if o.authPaused() || o.lastCheckDenied() {
				o.AuthPausedAt = now.UTC()
			}
		}
		o.LastCheckError, o.LastCheckErrorClass = now.UTC(), class
		o.Error = err.Error()
		// Absence of the weekly window supersedes an older successful reading.
		if errors.Is(err, noWindow) && !now.Before(o.WeeklyAbsentAt) && (o.Current == nil || !now.Before(o.Current.At)) {
			o.Current, o.SampleSource, o.WeeklyAbsentAt = nil, "", now.UTC()
		}
		var backoff *quotaBackoff
		if errors.As(err, &backoff) && backoff.delay > manualRefreshInterval {
			o.RefreshAfter = now.Add(backoff.delay)
		}
	} else {
		o.LastCheckSuccess = now.UTC()
		o.AuthPausedAt = time.Time{}
		o.Error = ""
	}
	o.scheduleRefresh(err, now)
	if err == nil {
		o.advanceNearReserve(r.config.Accounts[id], now)
	}
	r.readings[id] = o
	r.notifyQuotaWaiters()
	if a, ok := r.inventory[id]; ok {
		if a.Provider == "claude" {
			if detail := windows.fiveHourResult(err); detail != "" {
				r.routeEvent(now, a.Provider, accountKey(a), "", "", "five_hour_check", detail)
			}
		}
		r.noteQuotaState(a, o, now)
	}
}

func applyQuotaWindows(o *observation, windows quotaWindows, source string) {
	if windows.Plan != nil {
		o.Plan = *windows.Plan
	}
	if windows.Weekly != nil && windows.Weekly.At.After(o.WeeklyAbsentAt) && newerSample(o.Current, windows.Weekly) {
		o.WeeklyBlockedUntil = time.Time{}
		if o.Current != nil && !sameWindow(o.Current.Reset, windows.Weekly.Reset, windows.Weekly.At) {
			o.Previous = o.Current
		}
		o.Current, o.SampleSource, o.Error, o.WeeklyAbsentAt = windows.Weekly, source, "", time.Time{}
	}
	if s := windows.FiveHour; s != nil && s.At.After(o.FiveHourAbsentAt) {
		if merged := mergeSession(o.FiveHour, s); merged != o.FiveHour {
			o.FiveHour, o.FiveHourSource, o.FiveHourAbsentAt = merged, source, time.Time{}
		}
	}
	// A null window cannot cancel a measurement or rejection before its reset.
	if absent := windows.FiveHourAbsentAt; absent.After(o.FiveHourAbsentAt) && (o.FiveHour == nil || !absent.Before(o.FiveHour.Reset)) {
		o.FiveHour, o.FiveHourSource, o.FiveHourAbsentAt = nil, "", absent
	}
	// Diagnostic observations never advance a balance's age or suppress a
	// delayed valid sample. Drop them once a measurement catches up.
	at := o.FiveHourAbsentAt
	if o.FiveHour != nil {
		at = o.FiveHour.At
	}
	merge := func(last *time.Time, next time.Time) {
		if next.After(*last) {
			*last = next
		}
		if !last.After(at) {
			*last = time.Time{}
		}
	}
	merge(&o.FiveHourInvalidAt, windows.FiveHourInvalidAt)
	merge(&o.FiveHourNullAt, windows.FiveHourAbsentAt)
	merge(&o.FiveHourMissingAt, windows.FiveHourMissingAt)
	merge(&o.FiveHourStaleAt, windows.FiveHourStaleAt)
}

func mergeSession(prev, next *sessionSample) *sessionSample {
	if prev == nil || next.At.After(prev.At) {
		return next
	}
	if next.At.Before(prev.At) || next.Reset.Before(prev.Reset) {
		return prev
	}
	if next.Reset.After(prev.Reset) {
		return next
	}
	// For the same observation and reset, keep the highest measured usage and
	// any explicit rejection. Published samples may still be read by overview.
	best := prev
	if next.Used != nil && (prev.Used == nil || *next.Used > *prev.Used) {
		best = next
	}
	if !best.Rejected && (next.Rejected || prev.Rejected) {
		merged := *best
		merged.Rejected = true
		return &merged
	}
	return best
}

func newerSample(prev, s *sample) bool {
	if s == nil || prev != nil && s.At.Before(prev.At) {
		return false
	}
	// Provider timestamps may have only second precision. Keep the more
	// conservative reading when two responses describe the same instant.
	if prev != nil && s.At.Equal(prev.At) && (s.Reset.Before(prev.Reset) || s.Reset.Equal(prev.Reset) && s.Used < prev.Used) {
		return false
	}
	return true
}

func decision(p rule, s *sample, now time.Time) (string, bool) {
	if p.Limit == nil {
		return "", false
	}
	// A confirmed block lasts through the window. Only small positive
	// margins need verification before admitting another request.
	current := s != nil && !s.At.IsZero() && !s.At.After(now) && now.Before(s.Reset)
	if current && p.Until != nil && sameWindow(*p.Until, s.Reset, now) {
		if s.Used >= 100 {
			return "limit", true
		}
		return "", true
	}
	if *p.Limit == 0 {
		return "limit", false
	}
	if !current {
		return "unknown", false
	}
	if s.Used >= *p.Limit {
		return "limit", false
	}
	if nearReserve(p, s, now) && *p.Limit-s.Used < 5 && !s.fresh(now) {
		return "unknown", false
	}
	return "", false
}

// Inventory refreshes can add or remove a connection while a stream is open.
// Both replaceInventory and setAttempt run under the router's write lock.
func (r *router) replaceInventory(inventory map[string]account, now time.Time) {
	r.pruneQuotaWaits(now)
	r.resolveRequests(inventory, now)
	for key, f := range r.trends.usage.failures {
		if now.Sub(f.completed) >= time.Hour {
			delete(r.trends.usage.failures, key)
		}
	}
	r.notifyQuotaWaiters()
	for key, visit := range r.sessions {
		if _, ok := inventory[visit.account]; !ok || now.Sub(visit.at) >= time.Hour {
			delete(r.sessions, key)
		}
	}
	for id := range r.inventory {
		if _, exists := inventory[id]; !exists {
			key := accountKey(r.inventory[id])
			r.trends.notePolicy(key, capacityPolicy{at: now.UnixNano()})
			if r.config.HistoryEnabled && r.config.HistoryPath != "" {
				r.trends.states.put(quotaState{key: key, provider: r.inventory[id].Provider, at: now.UnixNano(), availability: "removed"})
				delete(r.trends.states.latest, key)
			}
			delete(r.trends.series, seriesKey{key, "weekly"})
			delete(r.trends.series, seriesKey{key, "five_hour"})
			delete(r.trends.usage.refusals, key)
			delete(r.usage, id)
			delete(r.last, id)
			delete(r.lastActive, id)
		}
	}
	levels := make(map[string]activityLevel, len(r.providerHistory))
	var all activityLevel
	for requestID, running := range r.active {
		provider := inventory[running.ID].Provider
		if r.providerHistory[provider] == nil {
			if running.chartModel != "" {
				r.seenModels[running.chartModel] = now.Unix()
				running.chartModel = ""
				r.active[requestID] = running
			}
			continue
		}
		if r.providerHistory[r.inventory[running.ID].Provider] == nil {
			running.chartModel = r.chartModel(running.Model, now)
			r.active[requestID] = running
		}
		level := levels[provider]
		level.add(running.chartModel, 1)
		levels[provider] = level
		all.add(running.chartModel, 1)
	}
	r.inventory = inventory
	for id, g := range r.grants {
		if a, ok := inventory[id]; !g.Until.After(now) || (g.Mode != "until" && (!ok || a.Disabled)) {
			delete(r.grants, id)
		}
	}
	for _, a := range inventory {
		r.recoverQuotaState(a, now)
		o := r.readings[a.ID]
		if r.config.AutoRefresh && !a.Disabled && !o.Refreshing && o.resumeAfterRenewal(a, now) {
			r.readings[a.ID] = o
		}
	}
	r.noteInventoryStates(now)
	r.trends.usage.resolve(inventory)
	for provider, history := range r.providerHistory {
		history.record(now, levels[provider])
	}
	r.history.record(now, all)
}

func (r *router) setAttempt(requestID string, next attempt, now time.Time) {
	if requestID == "" {
		return
	}
	before := r.active[requestID]
	// A short request may start and finish between dashboard polls. Reassignment
	// ends the previous account's attempt even when no successful usage follows.
	if _, known := r.inventory[before.ID]; known && before.ID != next.ID && now.After(r.lastActive[before.ID]) {
		r.lastActive[before.ID] = now.UTC()
	}
	previous := r.providerHistory[r.inventory[before.ID].Provider]
	current := r.providerHistory[r.inventory[next.ID].Provider]
	if before.chartModel != "" {
		r.seenModels[before.chartModel] = now.Unix()
	}
	if current != nil {
		if previous != nil && next.Model == before.Model {
			next.chartModel = before.chartModel
		} else {
			next.chartModel = r.chartModel(next.Model, now)
		}
	}
	if next.ID == "" {
		delete(r.active, requestID)
	} else {
		r.active[requestID] = next
	}
	if previous == nil {
		before = attempt{}
	}
	if current == nil {
		next = attempt{}
	}
	if previous != nil && previous != current {
		previous.move(now, before, attempt{})
	}
	if current != nil {
		from := before
		if previous != current {
			from = attempt{}
		}
		current.move(now, from, next)
	}
	r.history.move(now, before, next)
}

func (r *router) intercept(requestID, id, model string, now time.Time) any {
	return r.interceptWithBinding(requestID, id, model, bindingMetadata{}, now)
}

func (r *router) interceptWithBinding(requestID, id, model string, meta bindingMetadata, now time.Time) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var observed *requestObservation
	if !meta.Count && r.config.saveBindings() {
		r.recordCoverage(id, model, now)
		// request.complete can arrive while awaitQuota releases the lock.
		observed = r.observeRequest(requestID, id, model, now)
	}
	arrived := now
	gate, override, grant := r.admission(id, meta, now)
	startup := r.config.Accounts[id].Limit != nil && r.quotaStartup(now)
	if gate == "unknown" {
		startup = r.awaitingStartupReading(id, now)
		var abort bool
		now, abort = r.awaitQuota(requestID, id, meta, now)
		if !abort {
			gate, override, grant = r.admission(id, meta, now)
		}
		if startup && !meta.Count {
			a := r.inventory[id]
			detail := "verified"
			switch {
			case abort:
				detail = "interrupted"
			case gate == "unknown":
				detail = "retry"
			case gate != "" || confirmedFiveHour(r.readings[id].FiveHour, now):
				detail = "blocked"
			}
			r.routeEvent(now, a.Provider, accountKey(a), model, "", "startup_wait", detail)
		}
		if gate == "unknown" {
			// A temporary startup failure must not make the host silently
			// continue the same session on another account.
			delay := 5
			if !abort {
				r.setAttempt(requestID, attempt{}, now)
				delay = r.retrySeconds(id, now)
			}
			reply := observed.quotaRejection(gate, false, delay)
			if startup {
				reply["TerminateScope"] = "request"
			}
			return reply
		}
	}
	// The check can finish between native lookup and admission, or during
	// the wait itself. A weekly balance alone cannot clear a five-hour block.
	if startup && gate == "" && confirmedFiveHour(r.readings[id].FiveHour, now) {
		gate = "five_hour_limit"
	}
	policy := r.config.Accounts[id]
	point := r.bindingForAttempt(meta, id, now)
	if previous := r.active[requestID]; previous.ID != id && !point.At.IsZero() && previous.binding.Key == point.Key {
		// The host has moved to another bound candidate. A later successful
		// completion will replace this invalidation with the new mapping.
		r.saveBinding(previous.binding, false)
	}
	if gate == "" {
		if grant != nil {
			grant.record(meta, now)
			a := r.inventory[id]
			r.routeEvent(now, a.Provider, accountKey(a), model, "", "reserve_access", grant.Mode)
		}
		next := attempt{ID: id, Model: model, binding: point, afterWait: now.After(arrived)}
		r.setAttempt(requestID, next, now)
		return struct{}{}
	}
	r.saveBinding(point, false)
	r.setAttempt(requestID, attempt{}, now)
	return observed.quotaRejection(gate, override || (policy.Limit != nil && *policy.Limit == 100), 0)
}

func (o *requestObservation) quotaRejection(gate string, exhausted bool, retrySeconds int) map[string]any {
	headers := http.Header{"Content-Type": {"application/json"}}
	status := http.StatusTooManyRequests
	msg := "This connection has reached its weekly reserve."
	detail := "weekly_reserve_429"
	kind := "weekly_quota_" + gate
	if gate == "unknown" {
		status = http.StatusServiceUnavailable
		headers.Set("Retry-After", fmt.Sprint(retrySeconds))
		headers.Set("X-Should-Retry", "true")
		msg = "The proxy has no current weekly quota reading for this connection. Retry shortly."
		detail = "quota_unknown_503"
	} else if gate == "five_hour_limit" {
		kind = gate
		msg = "This connection has reached its five-hour limit."
		detail = "five_hour_429"
	} else if exhausted {
		msg = "This connection has exhausted its weekly quota."
		detail = "weekly_exhausted_429"
	}
	if o != nil {
		o.rejection = detail
	}
	body, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
	return map[string]any{"Terminate": true, "TerminateScope": "credential", "StatusCode": status, "ResponseBody": body, "ResponseHeaders": headers}
}
func (r *router) overview(now time.Time) any {
	return r.overviewWithWorkweek(now, nil)
}

func (r *router) overviewWithWorkweek(now time.Time, workweek *time.Location) any {
	status, plans := r.dashboardSnapshot(now)
	if workweek != nil {
		for _, p := range plans {
			p.compareResets()
			p.compareSchedules(workweek)
		}
	}
	return status
}

func (r *router) dashboardSnapshot(now time.Time) (map[string]any, map[string]*capacityPlan) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := make([]row, 0, len(r.inventory))
	for id, a := range r.inventory {
		rr := r.forecastRowLocked(a, now)
		rr.ModelHolds = r.modelHoldsLocked(id, now)
		if grant := r.reserveGrant(id, now); grant != nil {
			copy := *grant
			rr.Access = &copy
		}
		rr.Active = map[string]int{}
		rr.AutoRefreshPaused = rr.authPaused()
		if !r.config.AutoRefresh || a.Disabled || rr.AutoRefreshPaused {
			rr.NextAutoRefresh = time.Time{}
		}
		rr.Usage = r.usage[id].stats(now)
		rr.LastActiveAt = r.lastActive[id]
		if a.Provider == "claude" && len(r.trends.usage.refusals) > 0 {
			if at, ok := r.trends.usage.refusals[accountKey(a)]; ok && at <= now.Unix() && at > now.Add(-refusalNoticeWindow).Unix() {
				rr.LastRefusalAt = time.Unix(at, 0).UTC()
			}
		}
		rr.Fresh = rr.Current.fresh(now)
		rr.FiveHourFresh = rr.FiveHour != nil && now.Before(rr.FiveHour.At.Add(sampleTTL)) && now.Before(rr.FiveHour.Reset)
		for _, running := range r.active {
			if running.ID == id {
				rr.Active[running.Model]++
			}
		}
		if last, ok := r.last[id]; ok {
			rr.Last = &last
		}
		rows = append(rows, rr)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Priority == rows[j].Priority {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].Priority > rows[j].Priority
	})
	r.trends.setPoolRates(rows, now)
	r.trends.setFiveHourRates(rows, now)
	rankForecasts(rows, r.config, now)
	providerHistory := make(map[string][]int, len(r.providerHistory))
	providerModels := make(map[string]map[string][]int, len(r.providerHistory))
	activeModels := make(map[string]map[string]int, len(r.providerHistory))
	for provider, h := range r.providerHistory {
		providerHistory[provider], providerModels[provider] = h.series(now)
		activeModels[provider] = h.current.models
	}
	history, models := r.history.series(now)
	status := r.inventoryError
	if status == "" && r.config.Enabled && r.hostProxy == nil {
		status = "Waiting for host proxy settings"
	}
	plans := r.trends.capacity(rows, now)
	forecast := summarizeForecast(rows, r.trends.storage, now, plans)
	if p := forecast.Providers["claude"]; p != nil {
		calibration := r.trends.teamWeights(now)
		p.TeamCalibration = &calibration
	}
	return map[string]any{
		"accounts": rows, "history": history, "error": status, "at": now.UTC(),
		"projects_enabled": r.config.projectsEnabled(),
		"worker_pacing":    r.pacing.status(now),
		"pacing_error":     r.pacing.failed,
		"reserve_clients":  r.reserveNames(),
		"settings": map[string]bool{
			"history_enabled":            r.config.HistoryEnabled,
			"auto_refresh":               r.config.AutoRefresh,
			"claude_routing":             r.config.ClaudeRouting,
			"codex_routing":              r.config.CodexRouting,
			"routing_supported":          r.config.RoutingSupported,
			"binding_outcomes_supported": r.config.BindingOutcomesSupported,
			"binding_restore_supported":  r.config.supportsRestore(),
		},
		"binding_restores":            maps.Clone(r.restore.matches),
		"binding_restore_load_failed": r.restore.failed,
		"affinity_preferences":        maps.Clone(r.preferences),
		"forecast":                    forecast,
		"capacity":                    plans,
		"usage_history_dropped":       r.trends.usage.dropped,
		"history_by_provider":         providerHistory,
		"history_by_model":            models,
		"history_by_provider_model":   providerModels,
		"active_by_model":             r.history.current.models,
		"active_by_provider_model":    activeModels,
		"usage_seconds":               min(float64(usageWindowSeconds), max(0, now.Sub(r.startedAt).Seconds())),
	}, plans
}
func decode(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return errors.New("Invalid RPC request")
	}
	return nil
}
func (r *router) handle(method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var req struct {
			Config             []byte `json:"config_yaml"`
			Schema             int    `json:"schema_version"`
			AffinityPreference bool   `json:"affinity_preference_supported"`
			Restore            bool   `json:"binding_restore_supported"`
			Started            int64  `json:"binding_restore_started_ns"`
		}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if req.Schema < 12 {
			return nil, errors.New("CLIProxyAPI 8.1.18 with RPC schema 12 is required")
		}
		cfg, err := parseSettings(req.Config)
		if err != nil {
			return nil, err
		}
		// The local prototype used a separate opt-in before upstream schema 14.
		advisor := req.Schema >= 14
		legacy := !advisor && req.AffinityPreference
		schema := 12
		if advisor {
			schema = min(req.Schema, 16)
		}
		cfg.RoutingSupported = advisor || legacy
		cfg.BindingOutcomesSupported = schema >= 15
		cfg.NativeRestore = schema >= 16
		if !cfg.NativeRestore && req.Restore && req.Started > 0 && advisor {
			cfg.BindingRestoreStart = req.Started
		}
		r.configure(cfg)
		return map[string]any{
			"schema_version": schema,
			"metadata": map[string]string{
				"Name": pluginID, "Version": pluginVersion, "Author": "Thomas Witt",
				"GitHubRepository": "https://github.com/thomaswitt/cliproxyapi-quota-router",
			},
			"capabilities": map[string]bool{
				"session_binding_advisor":              advisor,
				"session_binding_outcome_observer":     cfg.BindingOutcomesSupported,
				"session_binding_restorer":             cfg.NativeRestore,
				"binding_restore":                      cfg.BindingRestoreStart > 0,
				"affinity_preference":                  legacy,
				"request_interceptor":                  true,
				"request_interceptor_omit_body_before": true,
				"request_interceptor_omit_body_after":  true,
				"management_api":                       true,
				"request_lifecycle_plugin":             true,
				"usage_plugin":                         true,
				"model_provider":                       true,
			},
		}, nil
	case "session_binding.restore.lookup":
		var req nativeLookup
		if err := decode(raw, &req); err != nil {
			return nativeReply{}, nil
		}
		return r.lookupNative(req, time.Now()), nil
	case "session_binding.restore.event":
		var event nativeEvent
		if err := decode(raw, &event); err != nil {
			return nil, err
		}
		r.observeNative(event, time.Now())
	case "session_binding.restore.release":
		var release nativeRelease
		if err := decode(raw, &release); err != nil {
			return nil, err
		}
		if err := r.releaseNative(release); err != nil {
			return nil, errors.New("could not invalidate saved session bindings")
		}
	case "session_binding.restore":
		var req bindingRestoreRequest
		if err := decode(raw, &req); err != nil {
			return affinityReply{}, nil
		}
		return r.restoreBinding(req, time.Now()), nil
	case "scheduler.pick":
		var req struct{ Candidates []affinityCandidate }
		if err := decode(raw, &req); err != nil {
			return affinityReply{}, nil
		}
		return r.preferBinding(req.Candidates, time.Now()), nil
	case "session_binding.outcome":
		var event struct {
			Provider, Result string
			SelectionID      string `json:"selection_id"`
		}
		if err := decode(raw, &event); err != nil {
			return nil, err
		}
		r.recordBindingOutcome(event.Provider, event.Result, event.SelectionID)
	case "model.static":
		// In schema 12, this callback supplies host settings at startup and on reload.
		// An empty model response leaves the host's provider catalogs untouched.
		var req struct {
			Host struct {
				ProxyURL         *string
				OAuthModelAlias  map[string][]pacingAlias
				ForceModelPrefix bool
			}
		}
		err := decode(raw, &req)
		r.mu.Lock()
		r.holds.observeAliases(req.Host.OAuthModelAlias, req.Host.ForceModelPrefix, err == nil && req.Host.ProxyURL != nil)
		if r.config.Enabled {
			if err != nil {
				r.setHostProxyLocked(nil)
			} else {
				r.setHostProxyLocked(req.Host.ProxyURL)
			}
		}
		r.mu.Unlock()
		return struct{}{}, err
	case "model.for_auth":
		return struct{}{}, nil
	case "plugin.quiesce", "plugin.shutdown":
		r.stop()
	case "management.register":
		return managementRegistration(), nil
	case "management.handle":
		return r.management(raw)
	case "request.intercept_before":
		return r.pacingIntercept(raw, time.Now())
	case "request.intercept_after":
		var req struct {
			RequestID, Model, RequestedModel string
			Metadata                         bindingMetadata
			CallerScope                      string
			Headers                          http.Header
		}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if req.RequestedModel != "" {
			req.Model = req.RequestedModel
		}
		if req.Metadata.Scope == "" {
			req.Metadata.Scope = req.CallerScope
		}
		keep, present := reserveRequest(req.Headers)
		if req.CallerScope != "" && req.Metadata.Scope == req.CallerScope {
			req.Metadata.reserveKeep = keep
		}
		reply := r.interceptWithBinding(req.RequestID, req.Metadata.ID, req.Model, req.Metadata, time.Now())
		if present {
			if _, allowed := reply.(struct{}); allowed {
				return map[string]any{"ClearHeaders": []string{reserveHeader}}, nil
			}
		}
		return reply, nil
	case "request.complete":
		var req struct {
			RequestID, Outcome, Model, RequestedModel string
			StatusCode                                int
		}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.recordRequestOutcome(req.RequestID, req.Outcome, req.StatusCode, time.Now())
		a := r.active[req.RequestID]
		if wait, ok := r.budgets[req.RequestID]; ok {
			if req.RequestedModel != "" {
				req.Model = req.RequestedModel
			}
			r.recordWait(wait, a, req.Outcome, req.Model, time.Now())
			r.completeQuotaWait(req.RequestID)
		}
		if req.Outcome == "succeeded" {
			now := time.Now()
			acct := r.inventory[a.ID]
			r.recordReturn(a.binding, acct.Provider, now)
			r.saveBinding(a.binding, true)
			r.countRestore(a.binding, now)
		} else if req.Outcome == "rejected" || req.Outcome == "failed" && (req.StatusCode == 401 || req.StatusCode == 403 || req.StatusCode == 429) {
			r.saveBinding(a.binding, false)
		}
		r.setAttempt(req.RequestID, attempt{}, time.Now())
		r.mu.Unlock()
	case "usage.handle":
		var u usageRecord
		if err := decode(raw, &u); err != nil {
			return nil, err
		}
		r.recordUsage(u, time.Now())
	default:
		return nil, fmt.Errorf("unknown plugin method %q", method)
	}
	return struct{}{}, nil
}
