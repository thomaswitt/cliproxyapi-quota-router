package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestMissingWeeklyWindowSupersedesRetainedHeaders(t *testing.T) {
	r := newRouter()
	at := time.Now().UTC()
	s := &sample{Used: 100, At: at, Reset: at.Add(week)}
	r.readings["account"] = observation{Current: s, SampleSource: "passive"}
	r.record(context.Background(), "account", "manual", nil, noWindow, at)
	o := r.readings["account"]
	applyQuotaWindows(&o, quotaWindows{Weekly: s}, "passive")
	if o.Current != nil || o.SampleSource != "" || !o.WeeklyAbsentAt.Equal(at) {
		t.Fatal("an old weekly reading superseded the explicit absence")
	}
	next := &sample{Used: 0, At: at.Add(time.Minute), Reset: s.Reset}
	applyQuotaWindows(&o, quotaWindows{Weekly: next}, "passive")
	if o.Current != next || !o.WeeklyAbsentAt.IsZero() {
		t.Fatal("a new weekly reading should replace the absence marker")
	}
}

func TestHostProxyCallbackLifecycle(t *testing.T) {
	r := newRouter()
	for _, method := range []string{"plugin.register", "plugin.reconfigure"} {
		reply, err := r.handle(method, []byte(`{"schema_version":12}`))
		if err != nil || !reply.(map[string]any)["capabilities"].(map[string]bool)["model_provider"] {
			t.Fatal("proxy settings callback unavailable", err)
		}
	}
	r.config.Enabled = true
	static := func(raw string) {
		t.Helper()
		result, err := r.handle("model.static", []byte(raw))
		if err != nil || result != (struct{}{}) {
			t.Fatal("expected empty model catalog", err)
		}
	}
	now := time.Now()
	later := now.Add(time.Hour)
	r.readings["account"] = observation{Error: "Quota service is unreachable", RefreshAfter: later}
	r.readings["backoff"] = observation{Error: quotaRateLimited, RefreshAfter: later}
	static(`{"Host":{}}`)
	if r.hostProxy != nil || r.overview(now).(map[string]any)["error"] == "" {
		t.Fatal("missing host setting must leave quota polling pending")
	}
	static(`{"Host":{"ProxyURL":""}}`)
	if r.hostProxy == nil || *r.hostProxy != "" || r.readings["account"].RefreshAfter != later || r.readings["backoff"].RefreshAfter != later {
		t.Fatal("host settings must preserve manual refresh cooldowns")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.checks["account"] = cancel
	static(`{"Host":{"ProxyURL":""}}`)
	if ctx.Err() != nil {
		t.Fatal("duplicate callback interrupted the current quota read")
	}
	static(`{"Host":{"ProxyURL":"http://fixture-user:fixture-pass@proxy.invalid"}}`)
	if ctx.Err() == nil {
		t.Fatal("switched host proxy left an in-flight quota read running")
	}
	r.record(ctx, "account", "manual", &quotaWindows{Weekly: &sample{12, later, now}}, nil, now)
	if r.readings["account"].Current != nil {
		t.Fatal("accepted a sample from the obsolete route")
	}
	body, _ := json.Marshal(r.overview(now))
	if bytes.Contains(body, []byte("fixture-pass")) {
		t.Fatal("proxy credentials were exposed in the overview")
	}
	if _, err := r.handle("model.static", []byte(`{"Host":{"ProxyURL":7}}`)); err == nil || r.hostProxy != nil {
		t.Fatal("invalid host setting must suspend quota polling")
	}
	static(`{"Host":{"ProxyURL":"direct"}}`)
	r.stop()
	static(`{"Host":{"ProxyURL":"direct"}}`)
	if r.hostProxy != nil {
		t.Fatal("late callback restored a stopped router's egress route")
	}
}

func TestManualQuotaRefreshScheduling(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	proxy := ""
	r := newRouter()
	r.config.Enabled = true
	r.inventory = map[string]account{
		"a": {ID: "a", Provider: "claude"},
		"b": {ID: "b", Provider: "codex"},
		"c": {ID: "c", Provider: "claude", Disabled: true},
	}
	if _, err := r.requestRefresh(refreshScope{}, now); err == nil {
		t.Fatal("scheduled a lookup before initialization")
	}
	r.inventoryReady = true
	r.setHostProxyLocked(&proxy)
	select {
	case <-r.wake:
		t.Fatal("initial proxy setup triggered a quota read")
	default:
	}
	refresh := func(scope refreshScope, at time.Time, scheduled, skipped int) {
		t.Helper()
		got, err := r.requestRefresh(scope, at)
		if err != nil || got != (refreshResult{true, scheduled, skipped}) {
			t.Fatalf("got %+v, %v; want %d scheduled, %d skipped", got, err, scheduled, skipped)
		}
	}
	claude := refreshScope{Provider: "claude"}
	refresh(claude, now, 1, 1)
	refresh(claude, now.Add(time.Hour), 0, 2) // in flight even if a request is slow
	<-r.wake
	r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{25, now.Add(time.Hour), now}}, nil, now)
	refresh(claude, now.Add(manualRefreshInterval-time.Nanosecond), 0, 2)
	select {
	case <-r.wake:
		t.Fatal("a cooldown click queued a future lookup")
	default:
	}
	refresh(claude, now.Add(manualRefreshInterval), 1, 1)
	refresh(refreshScope{AccountID: "b"}, now, 1, 0)
	refresh(refreshScope{}, now.Add(time.Hour), 0, 3)
	<-r.wake
	r.setHostProxyLocked(nil)
	r.setHostProxyLocked(&proxy)
	if r.readings["a"].Refreshing || r.readings["b"].Refreshing {
		t.Fatal("reconfiguration retained an earlier click")
	}
	select {
	case <-r.wake:
		t.Fatal("reconfiguration triggered a quota read")
	default:
	}
}

func TestManualRateLimitSurvivesPassiveReadingAndConfigReload(t *testing.T) {
	r := newRouter()
	now := time.Unix(1_800_000_000, 0)
	proxy := ""
	r.config.Enabled, r.inventoryReady = true, true
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	r.setHostProxyLocked(&proxy)
	r.record(t.Context(), "a", "manual", nil, &quotaBackoff{time.Hour}, now)
	o := r.readings["a"]
	applyQuotaWindows(&o, quotaWindows{Weekly: &sample{10, now.Add(24 * time.Hour), now}}, "passive")
	r.readings["a"] = o
	r.setHostProxyLocked(nil)
	r.setHostProxyLocked(&proxy)
	if o.Error != "" || o.SampleSource != "passive" || o.RefreshAfter != now.Add(time.Hour) {
		t.Fatal("a passive reading incorrectly altered the manual cooldown")
	}
	result, err := r.requestRefresh(refreshScope{}, now.Add(time.Hour-time.Second))
	if err != nil || result.Scheduled != 0 {
		t.Fatal(result, err)
	}
	select {
	case <-r.wake:
		t.Fatal("429 backoff queued an automatic retry")
	default:
	}
	result, err = r.requestRefresh(refreshScope{}, now.Add(time.Hour))
	if err != nil || result.Scheduled != 1 {
		t.Fatal(result, err)
	}
}

func TestQuotaAfterHostRenewal(t *testing.T) {
	now := time.Now().UTC()
	r := waitingRouter("a")
	r.record(t.Context(), "a", "automatic", nil, errors.New("Quota service returned HTTP 401"), now)
	renew := func(at, scan time.Time) {
		var a account
		if err := json.Unmarshal([]byte(`{"id":"a","provider":"claude","last_refresh":"`+at.Format(time.RFC3339Nano)+`"}`), &a); err != nil {
			t.Fatal(err)
		}
		r.replaceInventory(map[string]account{"a": a}, scan)
	}
	renew(now.Add(-time.Hour), now)
	if len(r.dueRefreshes(now.Add(time.Minute))) != 0 {
		t.Fatal("retried with the same expired login")
	}
	fresh := now.Add(5 * time.Second)
	renew(fresh, fresh)
	if len(r.dueRefreshes(fresh)) != 0 {
		t.Fatal("renewal skipped the quota cooldown")
	}
	due := now.Add(manualRefreshInterval)
	if jobs := r.dueRefreshes(due); len(jobs) != 1 || jobs[0].source != "automatic" {
		t.Fatal("renewed login did not trigger a quota check", jobs)
	}
	r.record(t.Context(), "a", "automatic", nil, errors.New("Quota service returned HTTP 401"), due)
	renew(fresh, due.Add(time.Minute))
	if len(r.dueRefreshes(due.Add(time.Minute))) != 0 {
		t.Fatal("repeated check without another renewal")
	}
	r.config.AutoRefresh = false
	renew(due.Add(time.Minute), due.Add(time.Minute))
	if len(r.dueRefreshes(due.Add(time.Minute))) != 0 {
		t.Fatal("ignored automatic check opt-out")
	}
}

func TestSuccessfulQuotaCheckClearsAuthWarning(t *testing.T) {
	r := waitingRouter("a")
	now := time.Now().UTC()
	r.record(t.Context(), "a", "automatic", nil, errors.New("Quota service returned HTTP 401"), now)
	o := r.readings["a"]
	o.Current = &sample{25, now.Add(week), now.Add(time.Minute)}
	r.readings["a"] = o
	r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{24, now.Add(week), now.Add(59 * time.Second)}}, nil, now.Add(time.Minute))
	got := r.readings["a"]
	if got.Error != "" || got.Current != o.Current || !got.LastCheckError.Equal(now) {
		t.Fatal("successful check must clear stale error without replacing newer traffic or erasing history")
	}
}

func TestAutomaticRefreshScheduling(t *testing.T) {
	now := time.Now().UTC()
	r := newRouter()
	r.config = settings{Enabled: true, AutoRefresh: true}
	proxy := ""
	r.setHostProxyLocked(&proxy)
	r.inventory = map[string]account{
		"a":   {ID: "a", Provider: "claude"},
		"b":   {ID: "b", Provider: "codex"},
		"off": {ID: "off", Provider: "claude", Disabled: true},
	}
	if jobs := r.dueRefreshes(now); len(jobs) != 0 {
		t.Fatal("automatic reads before inventory loaded", jobs)
	}
	r.inventoryReady = true
	jobs := r.dueRefreshes(now)
	if len(jobs) != 2 || jobs[0].source != "automatic" || jobs[1].source != "automatic" {
		t.Fatal("expected one initial read per enabled account", jobs)
	}
	if got, err := r.requestRefresh(refreshScope{}, now); err != nil || got.Scheduled > 0 {
		t.Fatal("manual click duplicated an automatic read", got, err)
	}
	r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{2, now.Add(week), now}}, nil, now)
	r.record(t.Context(), "b", "automatic", nil, &quotaBackoff{2 * time.Hour}, now)
	a, b := r.readings["a"], r.readings["b"]
	if a.SampleSource != "automatic" || a.NextAutoRefresh.Before(now.Add(45*time.Minute)) || a.NextAutoRefresh.After(now.Add(75*time.Minute)) {
		t.Fatal("invalid automatic refresh time", a.NextAutoRefresh)
	}
	if !b.NextAutoRefresh.Equal(now.Add(2 * time.Hour)) {
		t.Fatal("provider backoff lost", b.NextAutoRefresh)
	}
	if jobs := r.dueRefreshes(a.NextAutoRefresh.Add(-time.Nanosecond)); len(jobs) > 0 {
		t.Fatal("checked too early", jobs)
	}
	jobs = r.dueRefreshes(a.NextAutoRefresh)
	if len(jobs) != 1 || jobs[0].ID != "a" || jobs[0].source != "automatic" {
		t.Fatal("wrong jobs at deadline", jobs)
	}
	r.record(t.Context(), "a", "automatic", nil, invalidQuota, a.NextAutoRefresh)
	if len(r.dueRefreshes(a.NextAutoRefresh.Add(time.Minute))) != 0 {
		t.Fatal("failed automatic read caused a retry loop")
	}
	r.config.AutoRefresh = false
	if len(r.dueRefreshes(now.Add(3*time.Hour))) != 0 {
		t.Fatal("disabled scheduler made a request")
	}
	if got, err := r.requestRefresh(refreshScope{AccountID: "b"}, now.Add(3*time.Hour)); err != nil || got.Scheduled != 1 {
		t.Fatal("manual refresh disabled with automatic checks", got, err)
	}
	jobs = r.dueRefreshes(now.Add(3 * time.Hour))
	if len(jobs) != 1 || jobs[0].ID != "b" || jobs[0].source != "manual" {
		t.Fatal("manual refresh misclassified", jobs)
	}
}

func TestIdleReserveUntilReset(t *testing.T) {
	r := newRouter()
	now := time.Now().UTC()
	reset := now.Add(4 * 24 * time.Hour)
	r.inventory["work"] = account{ID: "work", Provider: "claude"}
	r.config = settings{Enabled: true, AutoRefresh: true, Accounts: map[string]rule{"work": {Limit: ptr(80)}}}
	r.record(t.Context(), "work", "automatic", &quotaWindows{Weekly: &sample{2, reset, now}}, nil, now)
	idle := now.Add(2 * time.Hour)
	row := r.overview(idle).(map[string]any)["accounts"].([]row)[0]
	if row.Fresh || row.Gate != "" || row.Forecast.Weekly != nil || row.Current.Used != 2 {
		t.Fatal("last known balance must remain usable without inventing a forecast", row)
	}
	if _, blocked := r.intercept("quiet", "work", "m", idle).(map[string]any); blocked {
		t.Fatal("quiet account cannot generate new headers")
	}
	if _, blocked := r.intercept("after-reset", "work", "m", reset).(map[string]any); !blocked {
		t.Fatal("a prior week admitted a request")
	}
}

func TestRefreshSlotsPrioritizeClicksAndRecheckCancelledJobs(t *testing.T) {
	r := newRouter()
	now := time.Now().UTC()
	r.config = settings{Enabled: true, AutoRefresh: true}
	r.inventoryReady = true
	proxy := ""
	r.setHostProxyLocked(&proxy)
	for _, id := range []string{"a", "b", "c", "click", "idle", "busy"} {
		r.inventory[id] = account{ID: id, Provider: "claude"}
	}
	for _, id := range []string{"a", "b", "c"} {
		r.checks[id] = func() {}
		r.readings[id] = observation{Refreshing: true}
	}
	if got, err := r.requestRefresh(refreshScope{AccountID: "click"}, now); err != nil || got.Scheduled != 1 {
		t.Fatal(got, err)
	}
	jobs := r.dueRefreshes(now)
	if len(jobs) != 1 || jobs[0].ID != "click" || jobs[0].source != "manual" {
		t.Fatal("manual request lost the last available slot", jobs)
	}
	r.checks["click"] = func() {}
	if len(r.dueRefreshes(now)) != 0 || r.readings["idle"].Refreshing || !r.readings["idle"].NextAutoRefresh.IsZero() {
		t.Fatal("queued work consumed a scheduled refresh")
	}
	// Traffic reached one account while the other was waiting for capacity.
	r.readings["busy"] = observation{NextAutoRefresh: now.Add(time.Hour)}
	delete(r.checks, "click")
	r.record(t.Context(), "click", "manual", nil, invalidQuota, now)
	jobs = r.dueRefreshes(now)
	if len(jobs) != 1 || jobs[0].ID != "idle" || jobs[0].source != "automatic" {
		t.Fatal("queued accounts were not re-evaluated", jobs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.checks["idle"] = cancel
	r.setHostProxyLocked(nil)
	r.record(ctx, "idle", "automatic", nil, invalidQuota, now)
	delete(r.checks, "idle")
	r.setHostProxyLocked(&proxy)
	jobs = r.dueRefreshes(now)
	if ctx.Err() == nil || len(jobs) != 1 || jobs[0].ID != "idle" || jobs[0].source != "automatic" {
		t.Fatal("cancelled startup check delayed by a full refresh interval", jobs)
	}
}

func TestRefreshScope(t *testing.T) {
	for raw, expected := range map[string]refreshScope{
		"": {}, "{}": {}, `{"account_id":"a.json"}`: {AccountID: "a.json"},
		`{"provider":"codex"}`: {Provider: "codex"},
	} {
		got, err := parseRefreshScope([]byte(raw))
		if err != nil || got != expected {
			t.Fatal(raw, got, err)
		}
	}
	for _, raw := range []string{"null", "{", `{"account":"a.json"}`, `{"account_id":""}`, `{"provider":"unknown"}`, `{"provider":"claude","account_id":"a"}`} {
		if _, err := parseRefreshScope([]byte(raw)); err == nil {
			t.Fatalf("invalid scope %s could refresh every account", raw)
		}
	}
}

func ptr(n float64) *float64 { return &n }
func TestWeeklyAdmission(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	reset := now.Add(24 * time.Hour)
	later := reset.Add(time.Hour)
	fresh := func(used float64) *sample { return &sample{used, reset, now} }
	for _, tc := range []struct {
		name     string
		p        rule
		s        *sample
		want     string
		override bool
	}{
		{"unlimited", rule{}, nil, "", false}, {"zero", rule{Limit: ptr(0)}, fresh(0), "limit", false}, {"missing", rule{Limit: ptr(20)}, nil, "unknown", false},
		{"below", rule{Limit: ptr(20)}, fresh(19.9), "", false}, {"exactly", rule{Limit: ptr(20)}, fresh(20), "limit", false},
		{"same-week exception", rule{Limit: ptr(20), Until: &reset}, fresh(92), "", true}, {"provider exhausted", rule{Limit: ptr(20), Until: &reset}, fresh(100), "limit", true},
		{"different window", rule{Limit: ptr(20), Until: &later}, fresh(21), "limit", false},
		{"same window override survives idle time", rule{Limit: ptr(20), Until: &reset}, &sample{92, reset, now.Add(-sampleTTL)}, "", true},
		{"last known 98 percent left", rule{Limit: ptr(80)}, &sample{2, reset, now.Add(-2 * time.Hour)}, "", false},
		{"last known at reserve", rule{Limit: ptr(80)}, &sample{80, reset, now.Add(-2 * time.Hour)}, "limit", false},
		{"future reading", rule{Limit: ptr(80)}, &sample{2, reset, now.Add(time.Second)}, "unknown", false},
		{"reset needs confirmation", rule{Limit: ptr(20), Until: &now}, &sample{3, now, now}, "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, override := decision(tc.p, tc.s, now)
			if got != tc.want || override != tc.override {
				t.Fatalf("got %q / %v", got, override)
			}
		})
	}
}
func TestConfigPersistenceAndLimits(t *testing.T) {
	for _, v := range []string{"-1", "101", "nope", ".nan"} {
		if _, e := parseSettings([]byte("accounts: {sample: {limit: " + v + "}}")); e == nil {
			t.Fatalf("accepted %s", v)
		}
	}
	cfg, err := parseSettings([]byte("enabled: true\naccounts:\n  personal.json: {limit: 14.25, override_until: '2027-01-03T00:00:00Z'}"))
	if err != nil || *cfg.Accounts["personal.json"].Limit != 14.25 || cfg.Accounts["personal.json"].Until.Day() != 3 {
		t.Fatal(cfg, err)
	}
}
func TestReserveAndExhaustedQuotaMessages(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		policy  rule
		used    float64
		message string
	}{
		{rule{Limit: ptr(80)}, 80, "This connection has reached its weekly reserve."},
		{rule{Limit: ptr(100)}, 100, "This connection has exhausted its weekly quota."},
		{rule{Limit: ptr(80), Until: &reset}, 100, "This connection has exhausted its weekly quota."},
	} {
		r := newRouter()
		r.config.Accounts = map[string]rule{"a": tc.policy}
		r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{tc.used, reset, now}}, nil, now)
		got := r.intercept("R", "a", "opus", now).(map[string]any)
		var payload struct{ Error struct{ Message string } }
		if err := json.Unmarshal(got["ResponseBody"].([]byte), &payload); err != nil || got["StatusCode"] != 429 || payload.Error.Message != tc.message {
			t.Fatal(got, err)
		}
	}
}
func TestRequestReassignmentAndTerminalEvents(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a"}, "b": {ID: "b"}}
	r.config.Accounts = map[string]rule{"hold": {Limit: ptr(0)}}
	now := time.Now()
	hook := func(id string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"RequestID": "R", "Model": "opus", "Metadata": map[string]string{"selected_auth_id": id}})
		if _, err := r.handle("request.intercept_after", body); err != nil {
			t.Fatal(err)
		}
	}
	hook("a")
	if r.active["R"].ID != "a" {
		t.Fatal("missing active request")
	}
	hook("hold")
	if len(r.active) != 0 {
		t.Fatal("blocked attempt still active")
	}
	hook("b")
	if len(r.active) != 1 || r.active["R"].ID != "b" {
		t.Fatal(r.active)
	}
	for range 2 {
		r.handle("request.complete", []byte(`{"RequestID":"R"}`))
	}
	event, _ := json.Marshal(map[string]any{"AuthID": "b", "RequestedAt": now.Add(-time.Second), "Latency": int64(time.Second), "Generate": true, "Model": "opus"})
	r.handle("usage.handle", event)
	r.handle("usage.handle", event)
	if len(r.active) != 0 || !r.last["b"].At.Equal(now) {
		t.Fatal(r.active, r.last)
	}
}
func TestLastActiveTracksCompletedAttemptsBetweenPolls(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a", Provider: "claude"}, "b": {ID: "b", Provider: "claude"}}
	start := time.Now().In(time.FixedZone("local", 7200))
	r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{25, start.Add(week), start}}, nil, start)
	r.config.Accounts = map[string]rule{"b": {Limit: ptr(0)}}
	r.intercept("veto", "b", "opus", start)
	r.intercept("brief", "a", "opus", start)
	body, err := json.Marshal(r.overview(start))
	if err != nil || bytes.Contains(body, []byte("last_active_at")) {
		t.Fatal("quota check, veto or start counted as a completed attempt", err)
	}

	moved := start.Add(time.Millisecond)
	finished := moved.Add(time.Millisecond)
	r.config.Accounts = nil
	r.intercept("brief", "b", "opus", moved)
	r.setAttempt("brief", attempt{}, finished)
	r.setAttempt("brief", attempt{}, finished.Add(time.Second))
	rows := r.overview(finished.Add(time.Second)).(map[string]any)["accounts"].([]row)
	for i, want := range []time.Time{moved.UTC(), finished.UTC()} {
		if got := rows[i]; got.LastActiveAt != want || got.Last != nil || len(got.Active) != 0 {
			t.Fatalf("%s: last activity %v, want %v with no success or in-flight request", got.ID, got.LastActiveAt, want)
		}
	}

	r.intercept("stream", "a", "opus", finished)
	r.replaceInventory(nil, finished.Add(2*time.Second))
	r.setAttempt("stream", attempt{}, finished.Add(3*time.Second))
	if len(r.lastActive) != 0 {
		t.Fatal("late completion restored activity for a removed account")
	}
}

func TestRaceAtCutoff(t *testing.T) {
	r := newRouter()
	now := time.Now()
	r.config.Accounts = map[string]rule{"a": {Limit: ptr(20)}}
	r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{20, now.Add(time.Hour), now}}, nil, now)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := r.intercept(time.Unix(int64(i), 0).String(), "a", "opus", now)
			if got.(map[string]any)["TerminateScope"] != "credential" {
				t.Error(got)
			}
			r.overview(now)
		}()
	}
	wg.Wait()
	if len(r.active) != 0 {
		t.Fatal(r.active)
	}
}
