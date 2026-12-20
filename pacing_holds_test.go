package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const holdModel = "claude-opus-5-5"
const siblingModel = "claude-sonnet-5-5"

func holdRouter(now time.Time, ids ...string) *router {
	r := newRouter()
	r.config = settings{Enabled: true, NativeRestore: true, PacingRetryAfter: true, PacingClients: []string{strings.Repeat("a", 64)}, Accounts: map[string]rule{}}
	r.startedAt = now.Add(-time.Hour)
	proxy := ""
	r.hostProxy = &proxy
	r.inventoryReady = true
	r.holds.observeAliases(nil, false, true)
	for _, id := range ids {
		r.inventory[id] = account{ID: id, Index: "idx" + id, Provider: "claude", Source: "file", Models: []string{holdModel, siblingModel}}
	}
	holdScan(r, now)
	return r
}

func holdScan(r *router, now time.Time) {
	var list []account
	models := make(map[string][]string)
	for _, a := range r.inventory {
		list = append(list, a)
		models[a.ID] = a.Models
	}
	r.observePacingInventoryLocked(list, models, now)
}

func teamRejection(id string, at, reset time.Time) usageRecord {
	u := usageRecord{AuthID: id, Model: holdModel, RequestedAt: at, Generate: true, Failed: true, ResponseHeaders: http.Header{
		unified + "status": {"rejected"}, unified + "overage-disabled-reason": {"team_daily_limit_reached"},
		unified + "reset": {strconv.FormatInt(reset.Unix(), 10)},
	}}
	u.Failure.StatusCode = 429
	return u
}

func TestModelHoldEveningReplay(t *testing.T) {
	now := time.Date(2026, 12, 19, 22, 36, 0, 0, time.FixedZone("EET", 2*3600))
	maxReset, teamReset := now.Add(14*time.Minute), now.Add(93*time.Minute)
	r := holdRouter(now, "team", "max", "reserved", "spent")
	r.readings["team"] = observation{FiveHour: &sessionSample{Used: ptr(49), At: now, Reset: now.Add(4 * time.Hour)}}
	r.readings["max"] = observation{FiveHour: &sessionSample{Rejected: true, At: now, Reset: maxReset}}
	r.readings["reserved"] = observation{Current: &sample{Used: 81, At: now, Reset: now.Add(2 * time.Hour)}}
	r.config.Accounts["reserved"] = rule{Limit: ptr(80)}
	r.readings["spent"] = observation{Current: &sample{Used: 100, At: now, Reset: now.Add(12 * time.Hour)}}
	r.recordUsage(teamRejection("team", now, teamReset), now)
	if got := r.modelHoldsLocked("team", now); len(got) != 1 || got[0].Reason != "team_daily" || !got[0].RetryAt.Equal(teamReset) {
		t.Fatalf("daily rejection with 51%% five-hour headroom: %+v", got)
	}
	if p := r.pacingPoolLocked(holdModel, now); !p.Known || !p.Blocked || !p.RetryAt.Equal(maxReset) || p.Reason != "five_hour" || p.canHint {
		t.Fatalf("first try should be Max, 22:50: %+v", p)
	}
	if p := r.pacingPoolLocked(siblingModel, now); !p.Known || p.Blocked || p.Conflict {
		t.Fatalf("another model remains available on Team: %+v", p)
	}
	maximum := r.inventory["max"]
	maximum.NextRetry = maxReset.Add(5 * time.Second)
	r.inventory["max"] = maximum
	if p := r.pacingPoolLocked(holdModel, now); !p.RetryAt.Equal(maximum.NextRetry) {
		t.Fatalf("lost host grace period: %+v", p)
	}
	holdScan(r, maxReset.Add(time.Minute))
	if p := r.pacingPoolLocked(holdModel, maxReset.Add(time.Minute)); p.Blocked || !p.Conflict {
		t.Fatalf("free candidate with restricted pool: %+v", p)
	}
	if got := r.modelHoldsLocked("team", teamReset); len(got) > 0 {
		t.Fatal("expired hold after midnight", got)
	}
}

func TestRetryAfterOnlyExtendsAnExplicitRejection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for value, want := range map[string]int{
		"600": 600, "600.25": 601, "0": 60, "10": 60, "bad": 0, "999999999": 0,
		now.Add(2 * time.Minute).Format(http.TimeFormat): 120,
		now.Add(3 * time.Minute).Format(time.RFC3339):    180,
	} {
		r := holdRouter(now, "a")
		r.config.PacingLongRetryAfter = true
		q := workerRequest()
		q.Headers.Set(pacingHeader, "worker-long")
		u := teamRejection("a", now.Add(-time.Second), now.Add(time.Minute))
		u.Latency = time.Second
		u.ResponseHeaders["retry-after"] = []string{value}
		r.recordUsage(u, now)
		if got := r.hintSecondsLocked(q, now); got != want {
			t.Fatalf("Retry-After %q: got %d, want %d", value, got, want)
		}
		if got := r.hintSecondsLocked(q, now.Add(3*time.Second)); got != max(0, want-3) {
			t.Fatal("deadline moved", value, got)
		}
	}
	r := holdRouter(now, "a")
	u := teamRejection("a", now, now.Add(10*time.Second))
	u.ResponseHeaders = http.Header{"Retry-After": {"15"}}
	r.recordUsage(u, now)
	if r.hintSecondsLocked(workerRequest(), now) != 0 {
		t.Fatal("unclassified 429 became a quota delay")
	}
}

func TestPacingRejectsAmbiguousSignals(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for name, mutate := range map[string]func(*usageRecord){
		"missing reset":  func(u *usageRecord) { delete(u.ResponseHeaders, unified+"reset") },
		"missing status": func(u *usageRecord) { delete(u.ResponseHeaders, unified+"status") },
		"invalid reset": func(u *usageRecord) {
			u.ResponseHeaders[unified+"reset"] = []string{strconv.FormatInt(now.Add(48*time.Hour).Unix(), 10)}
		},
		"allowed":           func(u *usageRecord) { u.ResponseHeaders[unified+"status"] = []string{"allowed"} },
		"non retryable":     func(u *usageRecord) { u.ResponseHeaders.Set("x-should-retry", "false") },
		"conflicting retry": func(u *usageRecord) { u.ResponseHeaders["X-Should-Retry"] = []string{"true", "false"} },
		"billing":           func(u *usageRecord) { u.ResponseHeaders.Set(unified+"representative-claim", "overage") },
		"extra usage": func(u *usageRecord) {
			u.ResponseHeaders[unified+"overage-disabled-reason"] = []string{"org_level_disabled"}
		},
		"login":          func(u *usageRecord) { u.Failure.StatusCode = 401 },
		"ambiguous":      func(u *usageRecord) { u.ResponseHeaders.Set(unified+"status", "allowed") },
		"provider alias": func(u *usageRecord) { u.Alias = "claude-custom" },
		"usage replay":   func(u *usageRecord) { u.RequestedAt = now.Add(-time.Hour) },
		"token count":    func(u *usageRecord) { u.Generate = false },
	} {
		t.Run(name, func(t *testing.T) {
			r := holdRouter(now, "a")
			u := teamRejection("a", now, now.Add(time.Minute))
			mutate(&u)
			r.recordUsage(u, now)
			if p := r.pacingPoolLocked(holdModel, now); p.Blocked || p.canHint || len(r.modelHoldsLocked("a", now)) != 0 {
				t.Fatal("unconfirmed hold", p)
			}
		})
	}
}

func TestPacingRejectsNonQuotaCooldowns(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for name, mutate := range map[string]func(*usageRecord){
		"validation":        func(u *usageRecord) { u.Failure.StatusCode = 400 },
		"authentication":    func(u *usageRecord) { u.Failure.StatusCode = 401 },
		"spending":          func(u *usageRecord) { u.ResponseHeaders.Set(unified+"representative-claim", "overage") },
		"overage rejected":  func(u *usageRecord) { u.ResponseHeaders.Set(unified+"overage-status", "rejected") },
		"permanent refusal": func(u *usageRecord) { u.ResponseHeaders.Set("x-should-retry", "false") },
	} {
		t.Run(name, func(t *testing.T) {
			r := holdRouter(now, "a")
			prev := observation{Current: &sample{Used: 20, At: now.Add(-time.Minute), Reset: now.Add(5 * time.Hour)}}
			r.readings["a"] = prev
			u := teamRejection("a", now, now.Add(15*time.Second))
			for _, prefix := range []string{"5h-", "7d-"} {
				u.ResponseHeaders[unified+prefix+"status"] = []string{"rejected"}
				u.ResponseHeaders[unified+prefix+"utilization"] = []string{"1"}
				u.ResponseHeaders[unified+prefix+"reset"] = u.ResponseHeaders[unified+"reset"]
			}
			mutate(&u)
			r.recordUsage(u, now)
			if o := r.readings["a"]; o.FiveHour != nil || o.Current != prev.Current || !o.WeeklyBlockedUntil.IsZero() {
				t.Fatal("unrelated error changed passive windows", o)
			}
			if !r.pacingPoolLocked(holdModel, now).Known || r.hintSecondsLocked(workerRequest(), now) != 0 || len(r.modelHoldsLocked("a", now)) != 0 ||
				r.pacingPoolLocked(holdModel, now).Blocked || r.pacingPoolLocked(siblingModel, now).Blocked {
				t.Fatal("unrelated error delayed another request")
			}
			deadline := now.Add(25 * time.Second)
			r.recordUsage(teamRejection("a", now, deadline), now)
			u.RequestedAt = now.Add(time.Second)
			r.recordUsage(u, u.RequestedAt)
			if p := r.pacingPoolLocked(holdModel, u.RequestedAt); !p.Blocked || !p.RetryAt.Equal(deadline) {
				t.Fatal("unrelated failure changed a confirmed daily limit", p)
			}
		})
	}
}

func TestExpiredRejectionCannotBorrowAnotherModelsDeadline(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a")
	reset := now.Add(time.Second)
	r.recordUsage(teamRejection("a", now, reset), now)
	a := r.inventory["a"]
	a.NextRetry = reset.Add(20 * time.Second)
	r.inventory["a"] = a
	if p := r.pacingPoolLocked(holdModel, reset); p.Blocked || p.canHint || len(r.modelHoldsLocked("a", reset)) != 0 {
		t.Fatal("aggregate deadline revived an expired model restriction", p)
	}
}

func TestCoveredHostGraceDoesNotInvalidateAnAvailablePool(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "busy", "team", "spent")
	deadline := now.Add(2 * time.Hour)
	weekly := now.Add(8 * time.Hour)
	r.readings["team"] = observation{FiveHour: &sessionSample{Rejected: true, At: now, Reset: deadline}}
	r.readings["spent"] = observation{WeeklyBlockedUntil: weekly}
	for id, retry := range map[string]time.Time{"team": deadline.Add(21 * time.Second), "spent": weekly.Add(15 * time.Second)} {
		a := r.inventory[id]
		a.NextRetry, a.Unavailable = retry, true
		r.inventory[id] = a
	}
	if p := r.pacingPoolLocked(holdModel, now); !p.Known || p.Blocked || p.Conflict || p.canHint {
		t.Fatal("matching host timers hid the active account", p)
	}
	a := r.inventory["spent"]
	a.NextRetry = weekly.Add(2 * time.Minute)
	r.inventory["spent"] = a
	if p := r.pacingPoolLocked(holdModel, now); p.Known || p.canHint {
		t.Fatal("unrelated deadline accepted as reset grace", p)
	}
}

func TestShortProjectionIncludesHostGraceWithoutChangingReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	a := shortAccount(now, "team", 100, 0, time.Hour)
	reset := a.FiveHour.Reset
	a.NextRetry = reset.Add(21 * time.Second)
	for _, plan := range []*capacityPlan{nil, planCapacity(nil, []row{a}, now)} {
		o := shortTermOutlook([]row{a}, now, plan)
		if len(o.Gaps) != 1 || !o.Gaps[0].End.Equal(a.NextRetry) || !a.FiveHour.Reset.Equal(reset) {
			t.Fatalf("short forecast missed grace or altered reading %+v", o)
		}
	}
}

func TestPacingNewWindowSupersedesRejection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a")
	u := teamRejection("a", now, now.Add(time.Hour))
	u.ResponseHeaders = http.Header{unified + "5h-status": {"rejected"}, unified + "5h-reset": u.ResponseHeaders[unified+"reset"]}
	r.recordUsage(u, now)
	if !r.pacingPoolLocked(holdModel, now).Blocked {
		t.Fatal("missing provider rejection")
	}
	now = now.Add(time.Second)
	r.readings["a"] = observation{FiveHour: &sessionSample{Used: ptr(0), Reset: now.Add(fiveHours), At: now}}
	if p := r.pacingPoolLocked(holdModel, now); p.Blocked || !p.Known {
		t.Fatal("new window ignored", p)
	}
}

func TestNullReadingCannotReleaseFiveHourModelHold(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a")
	reset := now.Add(time.Hour)
	u := teamRejection("a", now, reset)
	// A stale response date can leave a verified model hold without a
	// corresponding account sample. Null still does not prove a new window.
	u.ResponseHeaders = http.Header{
		unified + "5h-status": {"rejected"}, unified + "5h-reset": u.ResponseHeaders[unified+"reset"],
		"Date": {now.Add(-sampleTTL).Format(http.TimeFormat)},
	}
	r.recordUsage(u, now)
	at := now.Add(time.Second)
	r.record(t.Context(), "a", "automatic", &quotaWindows{FiveHourAbsentAt: at}, nil, at)
	a := r.inventory["a"]
	if r.readings["a"].FiveHour != nil || !r.modelHoldLocked(a, holdModel, at).RetryAt.Equal(reset) {
		t.Fatal("explicit null canceled a rejected model")
	}
	if r.modelHoldLocked(a, holdModel, reset).Reason != "" {
		t.Fatal("hold survived its deadline")
	}
}

func TestPacingStreamOrderAndRestart(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a")
	u := teamRejection("a", now, now.Add(time.Minute))
	delete(u.ResponseHeaders, unified+"overage-disabled-reason")
	u.ResponseHeaders[unified+"5h-status"] = []string{"rejected"}
	u.ResponseHeaders[unified+"5h-reset"] = u.ResponseHeaders[unified+"reset"]
	u.ResponseHeaders[unified+"5h-utilization"] = []string{"1"}
	r.recordUsage(u, now)
	delayed := usageRecord{AuthID: "a", Model: holdModel, Generate: true, RequestedAt: now.Add(-time.Second), ResponseHeaders: http.Header{
		unified + "5h-reset": u.ResponseHeaders[unified+"reset"], unified + "5h-utilization": {"0.99"},
		"Date": {now.Add(time.Second).Format(http.TimeFormat)},
	}}
	r.recordUsage(delayed, now.Add(time.Second))
	if p := r.pacingPoolLocked(holdModel, now.Add(time.Second)); !p.Blocked || !r.readings["a"].FiveHour.Rejected {
		t.Fatal("late successful stream reopened a rejected window", p)
	}
	delayed.RequestedAt = now.Add(2 * time.Second)
	delayed.ResponseHeaders.Set("Date", delayed.RequestedAt.Format(http.TimeFormat))
	r.recordUsage(delayed, delayed.RequestedAt)
	r.recordUsage(u, delayed.RequestedAt)
	if p := r.pacingPoolLocked(holdModel, delayed.RequestedAt); p.Blocked || p.Conflict {
		t.Fatal("later-started success ignored", p)
	}
	r = holdRouter(now, "a")
	r.startedAt = now.Add(-time.Second)
	r.recordUsage(teamRejection("a", now.Add(-2*time.Second), now.Add(time.Minute)), now)
	if p := r.pacingPoolLocked(holdModel, now); p.Blocked || p.canHint {
		t.Fatal("pre-reload traffic revived transient evidence")
	}
}

func TestPacingHoldAlternativesAndOverrides(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r := holdRouter(now, "a", "b")
	reset := now.Add(15 * time.Second)
	r.recordUsage(teamRejection("a", now, reset), now)
	if p := r.pacingPoolLocked(holdModel, now); p.Blocked || !p.Known || !p.Conflict {
		t.Fatal("free alternate", p)
	}
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	if p := r.pacingPoolLocked(holdModel, now); p.Known {
		t.Fatal("unknown reserve", p)
	}
	weekEnd := now.Add(time.Hour)
	r.readings["b"] = observation{Current: &sample{Used: 81, At: now, Reset: weekEnd}}
	if p := r.pacingPoolLocked(holdModel, now); !p.canHint || !p.RetryAt.Equal(reset) {
		t.Fatal("confirmed reserve", p)
	}
	r.config.Accounts["b"] = rule{Limit: ptr(80), Until: &weekEnd}
	if p := r.pacingPoolLocked(holdModel, now); p.Blocked {
		t.Fatal("active override", p)
	}
	r.config.Accounts["b"] = rule{Limit: ptr(80)}
	r.readings["a"] = observation{FiveHour: &sessionSample{Used: ptr(100), At: now, Reset: now.Add(time.Minute)}}
	if p := r.pacingPoolLocked(holdModel, now); !p.RetryAt.Equal(now.Add(time.Minute)) || p.Conflict {
		t.Fatal("max within, min across candidates", p)
	}
}
