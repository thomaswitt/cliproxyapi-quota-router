package main

import (
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestDeniedChecksPauseOnlyThatClaudeAccount(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := waitingRouter("a", "b", "c")
	r.inventory["c"] = account{ID: "c", Provider: "codex"}
	for _, id := range []string{"a", "c"} {
		r.record(t.Context(), id, "automatic", nil, errors.New("Quota service returned HTTP 401"), now.Add(-time.Hour))
		r.record(t.Context(), id, "automatic", nil, errors.New("Quota service returned HTTP 403"), now)
	}
	r.record(t.Context(), "b", "automatic", nil, errors.New("Quota service returned HTTP 403"), now)
	later := now.Add(2 * time.Hour)
	rows := r.overview(later).(map[string]any)["accounts"].([]row)
	if !rows[0].AutoRefreshPaused || !rows[0].AuthPausedAt.Equal(now) || !rows[0].NextAutoRefresh.IsZero() {
		t.Fatal("missing pause in dashboard", rows[0])
	}
	if r.quotaPending("a", later) || rows[0].Gate != "unknown" {
		t.Fatal("a request should neither wait for nor bypass a missing reserve reading")
	}
	jobs := r.dueRefreshes(later)
	if len(jobs) != 2 || jobs[0].ID == "a" || jobs[1].ID == "a" {
		t.Fatal("expected only the other accounts", jobs)
	}
	for _, scope := range []refreshScope{{}, {Provider: "claude"}} {
		if got, err := r.requestRefresh(scope, later); err != nil || got.Scheduled != 0 {
			t.Fatal("bulk refresh scheduled the paused account", got, err)
		}
	}
	if got, err := r.requestRefresh(refreshScope{AccountID: "a"}, later); err != nil || got.Scheduled != 1 {
		t.Fatal("explicit refresh was blocked", got, err)
	}
	r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{25, later.Add(week), later}}, nil, later)
	o := r.readings["a"]
	if o.authPaused() || !o.NextAutoRefresh.After(later) || o.lastCheckDenied() {
		t.Fatal("manual success did not restart checks", o)
	}
}

func TestDenialsMustBeConsecutive(t *testing.T) {
	now := time.Now().UTC()
	for _, intervening := range []error{nil, quotaUnreachable, &quotaBackoff{time.Hour}, invalidQuota} {
		r := waitingRouter("a")
		denied := errors.New("Quota service returned HTTP 403")
		r.record(t.Context(), "a", "automatic", nil, denied, now.Add(-2*time.Hour))
		r.record(t.Context(), "a", "automatic", nil, intervening, now.Add(-time.Hour))
		r.record(t.Context(), "a", "automatic", nil, denied, now)
		if o := r.readings["a"]; o.authPaused() || !o.NextAutoRefresh.After(now) {
			t.Fatalf("paused across intervening result %v", intervening)
		}
	}
}

func TestOnlyNewerLoginResumesPausedChecks(t *testing.T) {
	r := waitingRouter("a")
	now := time.Now().UTC().Truncate(time.Second)
	denied := errors.New("Quota service returned HTTP 403")
	r.record(t.Context(), "a", "automatic", nil, denied, now.Add(-time.Hour))
	r.record(t.Context(), "a", "automatic", nil, denied, now)
	at := now.Add(time.Minute)
	r.recordUsage(usageRecord{AuthID: "a", RequestedAt: at, ResponseHeaders: http.Header{
		"anthropic-ratelimit-unified-5h-utilization": {"0.15"},
		"anthropic-ratelimit-unified-5h-reset":       {strconv.FormatInt(at.Add(fiveHours).Unix(), 10)},
		"anthropic-ratelimit-unified-7d-utilization": {"0.78"},
		"anthropic-ratelimit-unified-7d-reset":       {strconv.FormatInt(at.Add(week).Unix(), 10)},
	}}, at)
	if o := r.readings["a"]; !o.authPaused() || o.Current == nil || !o.NextAutoRefresh.IsZero() {
		t.Fatal("passive traffic must still update quota without resuming checks", o)
	}
	r.record(t.Context(), "a", "manual", nil, &temporaryQuotaError{503, time.Hour}, at)
	due := at.Add(time.Hour)
	scan := func(login time.Time) {
		r.replaceInventory(map[string]account{"a": {ID: "a", Provider: "claude", LastRefresh: login}}, at)
	}
	for _, login := range []time.Time{now, now.Add(-time.Minute), at.Add(time.Hour)} {
		scan(login)
		if o := r.readings["a"]; !o.authPaused() || len(r.dueRefreshes(due)) != 0 {
			t.Fatal("old or future login resumed quota checks")
		}
	}
	r.config.AutoRefresh = false
	scan(at)
	if len(r.dueRefreshes(due)) != 0 {
		t.Fatal("ignored automatic check opt-out")
	}
	r.config.AutoRefresh = true
	scan(at)
	if len(r.dueRefreshes(due.Add(-time.Second))) != 0 || len(r.dueRefreshes(due)) != 1 {
		t.Fatal("new login should resume checks after the manual retry cooldown")
	}
	r.record(t.Context(), "a", "automatic", nil, denied, due)
	if o := r.readings["a"]; o.authPaused() {
		t.Fatal("the first denial for a new login should not pause checks")
	}
}

func TestAuthPauseSurvivesUpgradeAndRestart(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	r := waitingRouter("paused", "once", "renewed", "recovered")
	r.config.HistoryEnabled, r.config.HistoryPath = true, path
	denied := errors.New("Quota service returned HTTP 401")
	for id, a := range r.inventory {
		r.record(t.Context(), id, "automatic", nil, denied, now.Add(-2*time.Hour))
		if id == "recovered" {
			r.record(t.Context(), id, "manual", nil, nil, now.Add(-90*time.Minute))
		}
		if id != "once" {
			r.record(t.Context(), id, "automatic", nil, denied, now.Add(-time.Hour))
		}
		if id == "renewed" {
			a.LastRefresh = now.Add(-30 * time.Minute)
			r.inventory[id] = a
		}
		// A repeated checkpoint is not a new check.
		r.noteQuotaState(a, r.readings[id], now)
	}
	if err := store.saveSnapshot(nil, r.trends.states.pending, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("ALTER TABLE quota_states DROP COLUMN auth_paused_ns"); err != nil {
		t.Fatal(err)
	}
	restart := func(at time.Time) *router {
		next := waitingRouter()
		next.config = r.config
		next.trends.states.startup = loadQuotaStates(path, at)
		next.replaceInventory(r.inventory, at)
		for id := range r.inventory {
			if o := next.readings[id]; o.authPaused() != (id == "paused") {
				t.Fatalf("unexpected pause for %s: %+v", id, o)
			}
		}
		return next
	}
	restart(now)
	if err := initHistorySchema(store.db); err != nil {
		t.Fatal(err)
	}
	next := restart(now)
	next.record(t.Context(), "paused", "manual", nil, quotaUnreachable, now.Add(time.Minute))
	if err := store.saveSnapshot(nil, next.trends.states.pending, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	restored := restart(now.Add(2 * time.Hour))
	if o := restored.readings["paused"]; !o.AuthPausedAt.Equal(now.Add(-time.Hour)) || !o.NextAutoRefresh.IsZero() {
		t.Fatal("failed manual check lost pause checkpoint", o)
	}
}

func TestRenewalAllowsOneCheckAfterRepeatedDenials(t *testing.T) {
	now := time.Now().UTC()
	r := waitingRouter("a")
	denied := errors.New("Quota service returned HTTP 401")
	r.record(t.Context(), "a", "automatic", nil, denied, now.Add(-2*time.Hour))
	r.record(t.Context(), "a", "automatic", nil, denied, now.Add(-time.Hour))
	a := account{ID: "a", Provider: "claude", LastRefresh: now.Add(-time.Minute)}
	r.replaceInventory(map[string]account{"a": a}, now)
	if len(r.dueRefreshes(now)) != 1 {
		t.Fatal("expected a quota check after renewal")
	}
	r.record(t.Context(), "a", "automatic", nil, denied, now)
	r.replaceInventory(map[string]account{"a": a}, now.Add(time.Hour))
	if o := r.readings["a"]; !o.authPaused() || len(r.dueRefreshes(now.Add(2*time.Hour))) != 0 {
		t.Fatal("the renewed login also failed, checks should stay paused")
	}
}

func TestAuthPauseDoesNotBackfillDuringHistoryGap(t *testing.T) {
	now := time.Now().UTC()
	r := waitingRouter("a")
	r.config.HistoryEnabled, r.config.HistoryPath = true, filepath.Join(t.TempDir(), "history.db")
	a := r.inventory["a"]
	paused := now.Add(-time.Hour)
	r.noteQuotaState(a, observation{AuthPausedAt: paused}, paused)
	r.trends.resumedAt = now
	r.noteQuotaState(a, observation{AuthPausedAt: now.Add(-time.Minute)}, now)
	if s := r.trends.states.latest[accountKey(a)]; s.authPaused != paused.UnixNano() {
		t.Fatal("a manual failure during a history gap should preserve only the earlier pause")
	}
	r.noteQuotaState(a, observation{LastCheckSuccess: now.Add(-time.Minute)}, now.Add(time.Minute))
	if s := r.trends.states.latest[accountKey(a)]; s.authPaused != 0 || s.success != 0 {
		t.Fatal("a successful manual check should clear the pause without logging the event")
	}
}
