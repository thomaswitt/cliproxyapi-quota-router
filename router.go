package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const pluginID = "weekly-quota-router"
const pluginVersion = "0.2.2"

type rule struct {
	Limit *float64   `json:"limit" yaml:"limit"`
	Until *time.Time `json:"override_until,omitempty" yaml:"override_until"`
}
type settings struct {
	Enabled  bool            `yaml:"enabled"`
	Accounts map[string]rule `yaml:"accounts"`
}

func parseSettings(raw []byte) (settings, error) {
	var s settings
	if err := yaml.Unmarshal(raw, &s); err != nil {
		return s, errors.New("Invalid plugin configuration")
	}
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
	NextRetry   time.Time `json:"next_retry_after"`
	Models      []string  `json:"models"`
}
type observation struct {
	Current  *sample   `json:"sample"`
	Previous *sample   `json:"previous,omitempty"`
	Error    string    `json:"error,omitempty"`
	NextRead time.Time `json:"-"`
}
type hit struct {
	Model string    `json:"model"`
	At    time.Time `json:"at"`
}
type attempt struct{ ID, Model, chartModel string }
type row struct {
	account
	observation
	Policy   rule           `json:"policy"`
	Active   map[string]int `json:"active"`
	Usage    usageStats     `json:"usage"`
	Last     *hit           `json:"last,omitempty"`
	Fresh    bool           `json:"fresh"`
	Override bool           `json:"override"`
	Gate     string         `json:"gate"`
}
type router struct {
	mu              sync.RWMutex
	lifecycle       sync.Mutex
	config          settings
	inventory       map[string]account
	readings        map[string]observation
	active          map[string]attempt
	seenModels      map[string]int64
	history         *activityHistory
	providerHistory map[string]*activityHistory
	startedAt       time.Time
	usage           map[string]*accountUsage
	last            map[string]hit
	inventoryError  string
	hostProxy       *string // nil until the host supplies an explicit proxy setting
	cancelScan      context.CancelFunc
	cancel          context.CancelFunc
	done            chan struct{}
	wake            chan struct{}
}

func newRouter() *router {
	now := time.Now()
	return &router{
		inventory: map[string]account{}, readings: map[string]observation{},
		active: map[string]attempt{}, last: map[string]hit{}, seenModels: map[string]int64{},
		startedAt: now, usage: map[string]*accountUsage{},
		history: newActivityHistory(now), wake: make(chan struct{}, 1),
		providerHistory: map[string]*activityHistory{
			"claude": newActivityHistory(now), "codex": newActivityHistory(now),
		},
	}
}
func (r *router) configure(s settings) {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.mu.Lock()
	r.config = s
	r.setHostProxyLocked(nil)
	r.mu.Unlock()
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
}
func (r *router) stop() {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	r.mu.Lock()
	r.config.Enabled = false
	r.setHostProxyLocked(nil)
	r.mu.Unlock()
	r.stopWorker()
}
func (r *router) run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		r.scan(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.wake:
		}
	}
}
func (r *router) refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshLocked()
}
func (r *router) refreshLocked() {
	for id, o := range r.readings {
		if o.Error != quotaRateLimited {
			o.NextRead = time.Time{}
			r.readings[id] = o
		}
	}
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
	if r.cancelScan != nil {
		r.cancelScan()
	}
	if proxy != nil {
		r.refreshLocked()
	}
}
func (r *router) scan(ctx context.Context) {
	var list struct{ Files []account }
	if err := hostCall("host.auth.list", struct{}{}, &list); err != nil {
		r.mu.Lock()
		r.inventoryError = "Unable to load connections"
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
	inventory := map[string]account{}
	var due []account
	r.mu.Lock()
	r.inventoryError = ""
	if modelErr != nil {
		r.inventoryError = "Unable to load models"
	}
	for _, a := range list.Files {
		if r.providerHistory[a.Provider] == nil || a.ID == "" || a.Source != "file" || a.AccountType == "api_key" {
			continue
		}
		a.Models = models[a.ID]
		inventory[a.ID] = a
		if r.hostProxy != nil && !a.Disabled && !now.Before(r.readings[a.ID].NextRead) {
			due = append(due, a)
		}
	}
	r.replaceInventory(inventory, now)
	for id := range r.readings {
		if _, ok := inventory[id]; !ok {
			delete(r.readings, id)
		}
	}
	if len(due) == 0 {
		r.mu.Unlock()
		return
	}
	proxy := *r.hostProxy
	ctx, cancel := context.WithCancel(ctx)
	r.cancelScan = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		cancel()
		r.cancelScan = nil
		r.mu.Unlock()
	}()
	var workers sync.WaitGroup
	jobs := make(chan account)
	for i := 0; i < min(4, len(due)); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for a := range jobs {
				if ctx.Err() != nil {
					return
				}
				s, err := fetchQuota(ctx, a, proxy)
				r.record(ctx, a.ID, s, err, time.Now())
			}
		}()
	}
	for _, a := range due {
		select {
		case jobs <- a:
		case <-ctx.Done():
			close(jobs)
			workers.Wait()
			return
		}
	}
	close(jobs)
	workers.Wait()
}
func (r *router) record(ctx context.Context, id string, s *sample, err error, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	o := r.readings[id]
	o.NextRead = now.Add(90 * time.Second)
	if err != nil {
		o.Error = err.Error()
		// Absence of the weekly window supersedes an older successful reading.
		if errors.Is(err, noWindow) {
			o.Current = nil
		}
		var backoff *quotaBackoff
		if errors.As(err, &backoff) {
			o.NextRead = now.Add(backoff.delay)
		}
	} else {
		if o.Current != nil && !o.Current.Reset.Equal(s.Reset) {
			o.Previous = o.Current
		}
		o.Current = s
		o.Error = ""
		if s.Reset.Before(o.NextRead) {
			o.NextRead = s.Reset
		}
	}
	r.readings[id] = o
}
func decision(p rule, s *sample, now time.Time) (string, bool) {
	if p.Limit == nil {
		return "", false
	}
	if s.fresh(now) && p.Until != nil && p.Until.Equal(s.Reset) && now.Before(*p.Until) {
		if s.Used >= 100 {
			return "limit", true
		}
		return "", true
	}
	if *p.Limit == 0 {
		return "limit", false
	}
	if !s.fresh(now) {
		return "unknown", false
	}
	if s.Used >= *p.Limit {
		return "limit", false
	}
	return "", false
}

// Inventory refreshes can add or remove a connection while a stream is open.
// Both replaceInventory and setAttempt run under the router's write lock.
func (r *router) replaceInventory(inventory map[string]account, now time.Time) {
	for id := range r.inventory {
		if _, exists := inventory[id]; !exists {
			delete(r.usage, id)
			delete(r.last, id)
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
	r.mu.Lock()
	defer r.mu.Unlock()
	policy := r.config.Accounts[id]
	gate, override := decision(policy, r.readings[id].Current, now)
	if gate == "" {
		r.setAttempt(requestID, attempt{ID: id, Model: model}, now)
		return struct{}{}
	}
	r.setAttempt(requestID, attempt{}, now)
	status := http.StatusTooManyRequests
	msg := "This connection has reached its weekly reserve."
	if gate == "unknown" {
		status = http.StatusServiceUnavailable
		msg = "A current weekly quota reading is unavailable for this connection."
	} else if override || (policy.Limit != nil && *policy.Limit == 100) {
		msg = "This connection has exhausted its weekly quota."
	}
	body, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "weekly_quota_" + gate, "message": msg}})
	return map[string]any{"Terminate": true, "TerminateScope": "credential", "StatusCode": status, "ResponseBody": body, "ResponseHeaders": http.Header{"Content-Type": {"application/json"}}}
}
func (r *router) overview(now time.Time) any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rows := make([]row, 0, len(r.inventory))
	for id, a := range r.inventory {
		rr := row{account: a, observation: r.readings[id], Policy: r.config.Accounts[id], Active: map[string]int{}}
		rr.Usage = r.usage[id].stats(now)
		rr.Fresh = rr.Current.fresh(now)
		rr.Gate, rr.Override = decision(rr.Policy, rr.Current, now)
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
	return map[string]any{
		"accounts": rows, "history": history, "error": status, "at": now.UTC(),
		"history_by_provider":       providerHistory,
		"history_by_model":          models,
		"history_by_provider_model": providerModels,
		"active_by_model":           r.history.current.models,
		"active_by_provider_model":  activeModels,
		"usage_seconds":             min(float64(usageWindowSeconds), max(0, now.Sub(r.startedAt).Seconds())),
	}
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
			Config []byte `json:"config_yaml"`
			Schema int    `json:"schema_version"`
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
		r.configure(cfg)
		return map[string]any{
			"schema_version": 12,
			"metadata": map[string]string{
				"Name": pluginID, "Version": pluginVersion, "Author": "Thomas Witt",
				"GitHubRepository": "https://github.com/thomaswitt/cliproxyapi-quota-router",
			},
			"capabilities": map[string]bool{
				"request_interceptor":                  true,
				"request_interceptor_omit_body_before": true,
				"request_interceptor_omit_body_after":  true,
				"management_api":                       true,
				"request_lifecycle_plugin":             true,
				"usage_plugin":                         true,
				"model_provider":                       true,
			},
		}, nil
	case "model.static":
		// In schema 12, this callback supplies host settings at startup and on reload.
		// An empty model response leaves the host's provider catalogs untouched.
		var req struct{ Host struct{ ProxyURL *string } }
		err := decode(raw, &req)
		r.mu.Lock()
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
		return struct{}{}, nil
	case "request.intercept_after":
		var req struct {
			RequestID, Model, RequestedModel string
			Metadata                         struct {
				ID string `json:"selected_auth_id"`
			}
		}
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		if req.RequestedModel != "" {
			req.Model = req.RequestedModel
		}
		return r.intercept(req.RequestID, req.Metadata.ID, req.Model, time.Now()), nil
	case "request.complete":
		var req struct{ RequestID string }
		if err := decode(raw, &req); err != nil {
			return nil, err
		}
		r.mu.Lock()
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
