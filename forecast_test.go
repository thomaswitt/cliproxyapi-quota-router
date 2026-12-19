package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPassiveForecastAndReserve(t *testing.T) {
	r := newRouter()
	a := account{ID: "test", Provider: "claude"}
	r.inventory[a.ID] = a
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(24 * time.Hour)
	r.config.Accounts = map[string]rule{a.ID: {Limit: ptr(80)}}
	for i := 0; i < 3; i++ {
		at := now.Add(time.Duration(i-2) * 15 * time.Minute)
		r.recordUsage(usageRecord{AuthID: a.ID, RequestedAt: at, ResponseHeaders: http.Header{
			"anthropic-ratelimit-unified-7d-utilization": {strconv.FormatFloat(.74+.01*float64(i), 'f', 2, 64)},
			"anthropic-ratelimit-unified-7d-reset":       {strconv.FormatInt(reset.Unix(), 10)},
			"anthropic-ratelimit-unified-5h-utilization": {strconv.FormatFloat(.2+.05*float64(i), 'f', 2, 64)},
			"anthropic-ratelimit-unified-5h-reset":       {strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)},
		}}, at)
	}
	current := func(at time.Time) row {
		return r.overview(at).(map[string]any)["accounts"].([]row)[0]
	}
	got := current(now)
	f := got.Forecast
	if f.AtRisk || f.Class != "sufficient" || f.Weekly == nil || !f.Weekly.LimitAt.Equal(now.Add(time.Hour)) || f.Weekly.Rate != 4 {
		t.Fatalf("reserve prediction %+v", f.Weekly)
	}
	if f.FiveHour == nil || f.FiveHour.Unused == nil || math.Abs(*f.FiveHour.Unused-30) > 0.001 {
		t.Fatalf("five-hour forecast %+v", f.FiveHour)
	}
	if _, blocked := r.intercept("req", a.ID, "model", now).(map[string]any); blocked {
		t.Fatal("forecast rejected a valid request")
	}
	r.config.Accounts[a.ID] = rule{Limit: ptr(80), Until: &reset}
	if got = current(now); !got.Override || got.Forecast.AtRisk || !got.Forecast.Weekly.LimitAt.Equal(now.Add(6*time.Hour)) {
		t.Fatal("forecast ignored weekly override", got)
	}
	if got = current(now.Add(sampleTTL)); got.Forecast.Weekly != nil || got.Forecast.FiveHour != nil || got.Gate != "" || !got.Override || got.Fresh {
		t.Fatal("idle time should expire the estimate only", got)
	}
}

func TestForecastClassification(t *testing.T) {
	now := time.Now().UTC()
	safe := &windowForecast{LimitAt: now.Add(time.Hour)}
	short := &windowForecast{LimitAt: now.Add(time.Hour - time.Nanosecond)}
	resetFirst := &windowForecast{Unused: ptr(1), Reset: now.Add(time.Minute)}
	for _, tc := range []struct {
		name         string
		weekly, five *windowForecast
		o            observation
		want         string
	}{
		{"hour inclusive", safe, safe, observation{}, "sufficient"},
		{"weekly first", short, safe, observation{}, "short"},
		{"five hour first", safe, short, observation{}, "short"},
		{"weekly unknown", nil, safe, observation{}, "unknown"},
		{"five hour unknown", safe, nil, observation{}, "unknown"},
		{"short overrides unknown", nil, short, observation{}, "short"},
		{"reset before cutoff", resetFirst, safe, observation{}, "sufficient"},
		{"weekly absent", nil, safe, observation{WeeklyAbsentAt: now}, "sufficient"},
		{"five hour absent", safe, nil, observation{FiveHourAbsentAt: now}, "sufficient"},
		{"absence expired", safe, nil, observation{FiveHourAbsentAt: now.Add(-sampleTTL)}, "unknown"},
		{"no estimate", nil, nil, observation{WeeklyAbsentAt: now, FiveHourAbsentAt: now}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := accountForecast{Weekly: tc.weekly, FiveHour: tc.five}
			if got := f.classify(tc.o, now); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestForecastPreference(t *testing.T) {
	now := time.Now().UTC()
	candidate := func(id string, priority, minutes int) row {
		a := row{account: account{Provider: "claude", ID: id, Priority: priority}}
		if minutes != 0 {
			a.Forecast.Weekly = &windowForecast{LimitAt: now.Add(time.Duration(minutes) * time.Minute)}
			a.Forecast.FiveHour = &windowForecast{LimitAt: now.Add(3 * time.Hour)}
		}
		a.Forecast.Class = a.Forecast.classify(a.observation, now)
		return a
	}
	rows := []row{
		candidate("A", 99, 5), candidate("B", 8, 60), candidate("C", 10, 0),
		candidate("D", 1, 50), candidate("E", 2, 50), candidate("F", 6, 120),
		candidate("G", 4, 0), candidate("H", 50, 80),
	}
	rows[7].Provider = "codex"
	assertRanks := func(want ...int) {
		t.Helper()
		for i, rank := range want {
			if rows[i].ID != string(rune('A'+i)) || rows[i].Forecast.Rank != rank {
				t.Fatalf("row %d is %s, rank %d, want unchanged order and rank %d", i, rows[i].ID, rows[i].Forecast.Rank, rank)
			}
		}
	}
	rankForecasts(rows, settings{ClaudeRouting: true}, now)
	assertRanks(7, 1, 3, 6, 5, 2, 4, 0)
	rows[1].Gate = "limit"
	rows[2].Disabled = true
	rows[5].FiveHour = &sessionSample{Rejected: true, Reset: now.Add(time.Hour)}
	rows[6].Gate = "unknown"
	rankForecasts(rows, settings{ClaudeRouting: true, CodexRouting: true}, now)
	assertRanks(3, 0, 0, 2, 1, 0, 0, 1)
	rows[3].Current = &sample{Used: 100, Reset: now.Add(time.Hour)}
	rows[4].FiveHour = &sessionSample{Used: ptr(100), Reset: now.Add(time.Hour)}
	rankForecasts(rows, settings{ClaudeRouting: true}, now)
	assertRanks(1, 0, 0, 0, 0, 0, 0, 0)
	rankForecasts(rows, settings{CodexRouting: true}, now)
	assertRanks(0, 0, 0, 0, 0, 0, 0, 1)
}

func TestTrendRejectsGuesses(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		name                            string
		age                             time.Duration
		firstUsed, secondUsed, lastUsed float64
		newWindow                       bool
	}{
		{"too short", 3 * time.Minute, 1, 2, 3, false},
		{"long gap", 2 * time.Hour, 1, 2, 3, false},
		{"flat", 20 * time.Minute, 5, 5, 5, false},
		{"decrease", 20 * time.Minute, 4, 1, 2, false},
		{"reset", 20 * time.Minute, 1, 2, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQuotaHistory()
			firstReset := reset
			if tc.newWindow {
				firstReset = reset.Add(-time.Hour)
			}
			h.add(quotaPoint{"a", "weekly", now.Add(-tc.age), firstReset, tc.firstUsed})
			h.add(quotaPoint{"a", "weekly", now.Add(-tc.age / 2), reset, tc.secondUsed})
			h.add(quotaPoint{"a", "weekly", now, reset, tc.lastUsed})
			if _, ok := observedRate(h.series[seriesKey{"a", "weekly"}]); ok {
				t.Fatal("invented pace")
			}
		})
	}
}

func TestOneSecondResetDrift(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(48 * time.Hour)
	for _, drift := range []time.Duration{-time.Second, time.Second} {
		h := newQuotaHistory()
		k := seriesKey{"example", "weekly"}
		h.add(quotaPoint{k.account, k.window, now.Add(-20 * time.Minute), reset, 75})
		h.add(quotaPoint{k.account, k.window, now.Add(-10 * time.Minute), reset.Add(drift), 76})
		h.add(quotaPoint{k.account, k.window, now, reset, 77})
		if rate, ok := observedRate(h.series[k]); !ok || math.Abs(rate-6) > 0.001 {
			t.Errorf("reset drift %v split a continuous series: %v", drift, h.series[k])
		}
		o := observation{Current: &sample{Used: 75, Reset: reset, At: now.Add(-time.Minute)}}
		next := &sample{Used: 85, Reset: reset.Add(drift), At: now}
		applyQuotaWindows(&o, quotaWindows{Weekly: next}, "automatic")
		if o.Previous != nil || o.Current != next {
			t.Error("invented a previous week")
		}
		p := rule{Limit: ptr(80), Until: &reset}
		if gate, override := decision(p, next, now); gate != "" || !override {
			t.Error("lost active override")
		}
		for _, deadline := range []time.Time{reset, next.Reset} {
			if gate, override := decision(p, next, deadline); gate == "" || override {
				t.Error("override must never extend beyond either deadline")
			}
		}
	}
}

func TestPoolRatesShareElapsedTimeAcrossAccounts(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	reset := now.Add(24 * time.Hour)
	for _, tc := range []struct {
		name        string
		first, last int
		a, b        float64
	}{
		{"handoff", -30, -15, 6, 6},
		{"concurrent", -15, 0, 12, 12},
		{"gap between accounts", -45, -30, 6, 6},
		{"disjoint runs beyond an hour", -65, -50, 6, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQuotaHistory()
			member := func(id, provider string, first, last int) row {
				a := account{ID: id, Provider: provider}
				start := now.Add(time.Duration(first) * time.Minute)
				end := now.Add(time.Duration(last) * time.Minute)
				for i := 0; i <= 3; i++ {
					at := start.Add(time.Duration(i) * end.Sub(start) / 3)
					h.add(quotaPoint{accountKey(a), "weekly", at, reset, float64(i)})
				}
				return row{account: a, observation: observation{Current: &sample{3, reset, end}}}
			}
			rows := []row{
				member("a", "claude", tc.first, tc.last),
				member("b", "claude", -15, 0),
				member("c", "codex", -60, 0),
				member("disabled", "claude", -60, 0),
				member("paused", "claude", -60, 0),
				{account: account{ID: "new", Provider: "claude"}, observation: observation{Current: &sample{30, reset, now}}},
			}
			rows[3].Disabled = true
			rows[4].Policy.Limit = ptr(0)
			h.setPoolRates(rows, now)
			for i, want := range []float64{tc.a, tc.b, 3, 0, 0, 0} {
				if got := rows[i].Forecast.PoolRate; math.Abs(got-want) > 1e-8 {
					t.Errorf("row %d: got %g, want %g", i, got, want)
				}
			}
			seconds := int64(3 * 3600 / tc.a)
			for i, want := range []int64{seconds, seconds, 3600, 0, 0, seconds} {
				if got := rows[i].Forecast.PoolSeconds; got != want {
					t.Errorf("row %d covered %ds, want %ds", i, got, want)
				}
			}
		})
	}
}

func TestPoolRateNeedsRecentContinuousReadings(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	reset := now.Add(time.Hour)
	a := account{ID: "one", Provider: "claude"}
	for _, tc := range []struct {
		name   string
		points []sample
		want   float64
	}{
		{"one second drift", []sample{{1, reset, now.Add(-10 * time.Minute)}, {2, reset.Add(time.Second), now.Add(-5 * time.Minute)}, {3, reset, now}}, 12},
		{"weekly correction", []sample{{77, reset, now.Add(-10 * time.Minute)}, {81, reset.Add(time.Second), now.Add(-5 * time.Minute)}, {80, reset, now}}, 18},
		{"no double counting", []sample{{80, reset, now.Add(-10 * time.Minute)}, {81, reset, now.Add(-5 * time.Minute)}, {80, reset, now}}, 0},
		{"reset", []sample{{1, reset.Add(time.Hour), now.Add(-10 * time.Minute)}, {2, reset, now.Add(-5 * time.Minute)}, {3, reset, now}}, 0},
		{"usage dropped", []sample{{5, reset, now.Add(-10 * time.Minute)}, {2, reset, now.Add(-5 * time.Minute)}, {3, reset, now}}, 0},
		{"over an hour", []sample{{1, reset, now.Add(-65 * time.Minute)}, {2, reset, now.Add(-20 * time.Minute)}, {3, reset, now}}, 120.0 / 65},
		{"no extrapolation after last sample", []sample{{1, reset, now.Add(-70 * time.Minute)}, {2, reset, now.Add(-65 * time.Minute)}, {3, reset, now.Add(-60 * time.Minute)}}, 12},
		{"too short", []sample{{1, reset, now.Add(-9 * time.Minute)}, {2, reset, now.Add(-4 * time.Minute)}, {3, reset, now}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQuotaHistory()
			for _, w := range tc.points {
				h.add(quotaPoint{accountKey(a), "weekly", w.At, w.Reset, w.Used})
			}
			rows := []row{{account: a, observation: observation{Current: &tc.points[len(tc.points)-1]}}}
			h.setPoolRates(rows, now)
			if got := rows[0].Forecast.PoolRate; math.Abs(got-tc.want) > 1e-8 {
				t.Fatalf("got %g, want %g", got, tc.want)
			}
		})
	}
}

func TestPoolIncludesObservedIdleNightsAndExcludesGaps(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		name    string
		points  []sample
		covered time.Duration
		spent   float64
	}{
		{"idle night with jitter", []sample{
			{10, reset, now.Add(-4 * time.Hour)}, {14, reset, now.Add(-3 * time.Hour)},
			{14, reset, now.Add(-135 * time.Minute)}, {14, reset, now.Add(-60 * time.Minute)}, {14, reset, now},
		}, 4 * time.Hour, 4},
		{"long gap and independent correction", []sample{
			{10, reset, now.Add(-5 * time.Hour)}, {14, reset, now.Add(-4 * time.Hour)},
			{40, reset, now.Add(-90 * time.Minute)}, {39, reset, now},
		}, 150 * time.Minute, 4},
		{"reset keeps both runs", []sample{
			{70, reset.Add(-3 * time.Hour), now.Add(-4 * time.Hour)}, {80, reset.Add(-3 * time.Hour), now.Add(-3 * time.Hour)},
			{3, reset, now.Add(-2 * time.Hour)}, {6, reset, now.Add(-time.Hour)}, {6, reset, now},
		}, 3 * time.Hour, 13},
		{"decrease starts a new run", []sample{
			{40, reset, now.Add(-3 * time.Hour)}, {45, reset, now.Add(-2 * time.Hour)},
			{12, reset, now.Add(-time.Hour)}, {14, reset, now},
		}, 2 * time.Hour, 7},
		{"no idle time invented", []sample{
			{40, reset, now.Add(-5 * time.Hour)}, {41, reset, now.Add(-3 * time.Hour)}, {46, reset, now},
		}, 0, 0},
		{"idle without demand", []sample{
			{20, reset, now.Add(-2 * time.Hour)}, {20, reset, now.Add(-time.Hour)}, {20, reset, now},
		}, 2 * time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := account{ID: "one", Provider: "claude"}
			h := newQuotaHistory()
			for _, point := range tc.points {
				h.add(quotaPoint{accountKey(a), "weekly", point.At, point.Reset, point.Used})
			}
			rows := []row{{account: a, observation: observation{Current: &tc.points[len(tc.points)-1]}}}
			h.setPoolRates(rows, now)
			f := rows[0].Forecast
			if f.PoolSeconds != int64(tc.covered/time.Second) || math.Abs(f.PoolRate*tc.covered.Hours()-tc.spent) > 1e-8 {
				t.Fatalf("got %ds and %g pts/h, want %s and %g pts consumed", f.PoolSeconds, f.PoolRate, tc.covered, tc.spent)
			}
			if individual := h.forecast(rows[0], now); individual.Weekly != nil {
				t.Fatal("pool history overrode the individual one-hour gap rule", individual)
			}
		})
	}
}

func TestPoolClipsToSevenDaysAndRetainsBaseline(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	a := account{ID: "a", Provider: "claude"}
	key := accountKey(a)
	h := newQuotaHistory()
	reset := now.Add(time.Hour)
	// A 75-minute interval straddles the rolling cutoff. Only the last
	// 45 minutes of its five percentage points belong to the forecast.
	h.add(quotaPoint{key, "weekly", now.Add(-week - 2*time.Hour), reset, 0})
	h.add(quotaPoint{key, "weekly", now.Add(-week - 30*time.Minute), reset, 1})
	for at := now.Add(-week + 45*time.Minute); !at.After(now); at = at.Add(15 * time.Minute) {
		h.add(quotaPoint{key, "weekly", at, reset, 6})
	}
	rows := []row{{account: a, observation: observation{Current: &sample{6, reset, now}}}}
	h.setPoolRates(rows, now)
	f := rows[0].Forecast
	if f.PoolSeconds != int64(week/time.Second) || math.Abs(f.PoolRate*week.Hours()-3) > 1e-8 {
		t.Fatalf("wrong rolling window %+v", f)
	}
	if h.forecast(rows[0], now).Weekly != nil {
		t.Fatal("week-old activity leaked into the individual 24h pace")
	}
}

func TestProviderGapRequiresOverlapAndCoverage(t *testing.T) {
	now := time.Now().UTC()
	connection := func(provider string, start, end int) row {
		return row{account: account{Provider: provider}, Forecast: accountForecast{
			Weekly:   &windowForecast{LimitAt: now.Add(time.Duration(start) * time.Minute), Reset: now.Add(time.Duration(end) * time.Minute)},
			FiveHour: &windowForecast{Reset: now.Add(4 * time.Hour)},
		}}
	}
	a, b, c := connection("claude", 5, 40), connection("claude", 10, 70), connection("codex", 1, 8)
	c.Forecast.Weekly = nil
	hidden := connection("claude", 1, 2)
	hidden.Disabled = true
	a.Forecast.PoolKey, b.Forecast.PoolKey = "a", "b"
	plans := map[string]*capacityPlan{"claude": {
		Windows: map[string]*capacityWindow{
			"a": {LimitAt: now.Add(12 * time.Minute), Reset: a.Forecast.Weekly.Reset, Remaining: 1},
			"b": {LimitAt: now.Add(25 * time.Minute), Reset: b.Forecast.Weekly.Reset, Remaining: 2},
		},
		Gaps: []capacityGap{{Start: now.Add(25 * time.Minute), End: now.Add(40 * time.Minute)}},
	}}
	s := summarizeForecast([]row{a, b, c, hidden}, "memory", now, plans)
	p := s.Providers["claude"]
	if p.Accounts != 2 || !p.Complete || p.FiveHourGap || !p.EmptyAt.Equal(now.Add(25*time.Minute)) || !p.Until.Equal(now.Add(40*time.Minute)) || s.Providers["codex"].Complete {
		t.Fatalf("wrong provider forecast %+v", p)
	}
	for _, other := range []row{b, connection("claude", 40, 50), {account: account{Provider: "claude"}}} {
		p := summarizeForecast([]row{a, other}, "memory", now, nil).Providers["claude"]
		if !p.EmptyAt.IsZero() || !p.Until.IsZero() {
			t.Fatal("false gap", p)
		}
	}
	b.FiveHour = &sessionSample{Rejected: true, At: now, Reset: now.Add(70 * time.Minute)}
	plan := plans["claude"]
	plan.members = []capacityMember{
		{key: "a", left: 1, reset: a.Forecast.Weekly.Reset, weight: 0.5, limit: 100},
		{key: "b", left: 2, reset: b.Forecast.Weekly.Reset, weight: 0.5, limit: 100},
	}
	for i := range plan.hourly {
		plan.hourly[i] = 5
	}
	p = summarizeForecast([]row{a, b}, "memory", now, plans).Providers["claude"]
	if !p.FiveHourGap || !p.EmptyAt.Equal(now.Add(12*time.Minute)) {
		t.Fatal("five-hour interruption lost")
	}
	a.FiveHour = b.FiveHour
	a.Current = &sample{Used: 100, At: now, Reset: a.Forecast.Weekly.Reset}
	p = summarizeForecast([]row{a, b}, "memory", now, nil).Providers["claude"]
	if !p.FiveHourGap || !p.Until.Equal(a.FiveHour.Reset) {
		t.Fatal("both limits must clear")
	}
}

func TestHistoryRestoreCannotAdmitRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	a := account{ID: "private@example.invalid", Provider: "codex"}
	newInstance := func() *router {
		r := newRouter()
		r.config = settings{Enabled: true, HistoryEnabled: true, HistoryPath: path, Accounts: map[string]rule{a.ID: {Limit: ptr(90)}}}
		r.inventory[a.ID] = a
		return r
	}
	flush := func(r *router) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.persistHistory(ctx, path)
	}
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(24 * time.Hour)
	observe := func(r *router, at time.Time, used float64) {
		r.record(context.Background(), a.ID, "manual", &quotaWindows{Weekly: &sample{Used: used, At: at, Reset: reset}}, nil, at)
	}
	r := newInstance()
	observe(r, now.Add(-20*time.Minute), 72)
	flush(r)
	observe(r, now.Add(-10*time.Minute), 73)
	flush(r)
	r = newInstance()
	flush(r)
	if got := r.overview(now).(map[string]any)["accounts"].([]row)[0]; got.Current != nil || got.Gate != "unknown" || got.Forecast.Weekly != nil {
		t.Fatal("restored history became a provider sample", got)
	}
	observe(r, now, 74)
	got := r.overview(now).(map[string]any)["accounts"].([]row)[0].Forecast.Weekly
	if got == nil || math.Abs(got.Rate-6) > .001 {
		t.Fatal("missing pace after live reading", got)
	}
	if _, err := parseSettings([]byte("history_path: relative.db")); err == nil {
		t.Fatal("relative path accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.persistHistory(ctx, filepath.Dir(path))
	if r.trends.storage != "unavailable" || r.readings[a.ID].Current.Used != 74 {
		t.Fatal("storage failure affected routing")
	}
}

func TestPoolReloadKeepsPreviousWeekSeparateFromLiveBalance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	a := account{ID: "reloaded", Provider: "claude"}
	key := accountKey(a)
	now := time.Now().UTC().Truncate(5 * time.Minute)
	lastReset := now.Add(-2 * 24 * time.Hour)
	nextReset := lastReset.Add(week)
	db := testHistoryStore(t, path)
	if err := db.save([]quotaPoint{
		{key, "weekly", now.Add(-week - 30*time.Minute), lastReset, 70},
		{key, "weekly", now.Add(-week + 30*time.Minute), lastReset, 82},
		{key, "weekly", lastReset.Add(-2 * time.Hour), lastReset, 91},
		{key, "weekly", lastReset.Add(-time.Hour), lastReset, 94},
		{key, "weekly", now.Add(-time.Hour), nextReset, 1},
	}, now); err != nil {
		t.Fatal(err)
	}
	r := newRouter()
	r.inventory[a.ID] = a
	r.config = settings{Enabled: true, HistoryEnabled: true, HistoryPath: path, Accounts: map[string]rule{a.ID: {Limit: ptr(80)}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.writeHistory(ctx, path); err != nil {
		t.Fatal(err)
	}
	current := func() row { return r.overview(now).(map[string]any)["accounts"].([]row)[0] }
	got := current()
	if got.Current != nil || got.Gate != "unknown" || got.Forecast.Weekly != nil || got.canStart(now) {
		t.Fatal("SQLite readings changed routing", got)
	}
	if w := got.Forecast.PoolSample; w == nil || w.Used != 1 || !w.Reset.Equal(nextReset) || !w.At.Equal(now.Add(-time.Hour)) {
		t.Fatal("missing pool balance after restart", w)
	}
	// Nine points from 90 observed minutes in the previous week. The saved
	// balance is a single point in the new week and adds no observed time.
	if got.Forecast.PoolSeconds != 5400 || math.Abs(got.Forecast.PoolRate-6) > 1e-8 {
		t.Fatalf("missing pool trend after restart %+v", got.Forecast)
	}
	r.record(t.Context(), a.ID, "automatic", &quotaWindows{Weekly: &sample{2, nextReset, now}}, nil, now)
	f := current().Forecast
	// 6 points inside the clipped first interval, then 3 before reset and 1 after.
	if f.PoolSample != nil || f.PoolSeconds != 9000 || math.Abs(f.PoolRate-4) > 1e-8 || f.Weekly != nil {
		t.Fatalf("unexpected pool after reload %+v", f)
	}
}

func TestPoolSavedBalanceBounds(t *testing.T) {
	now := time.Now().UTC()
	a := account{ID: "quiet", Provider: "claude"}
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		name        string
		at, reset   time.Time
		missing     bool
		wantBalance bool
	}{
		{"last scheduled check", now.Add(-75 * time.Minute), reset, false, true},
		{"too old", now.Add(-75*time.Minute - time.Nanosecond), reset, false, false},
		{"reset", now.Add(-time.Minute), now, false, false},
		{"clock skew", now.Add(time.Second), reset, false, false},
		{"reported absent", now.Add(-time.Minute), reset, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQuotaHistory()
			h.add(quotaPoint{accountKey(a), "weekly", tc.at, tc.reset, 42})
			rows := []row{{account: a}}
			if tc.missing {
				rows[0].WeeklyAbsentAt = now
			}
			h.setPoolRates(rows, now)
			if (rows[0].Forecast.PoolSample != nil) != tc.wantBalance || rows[0].Current != nil {
				t.Fatal(rows[0])
			}
		})
	}
}

func TestPoolExhaustionUntilReset(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	path := filepath.Join(t.TempDir(), "history.db")
	r := testUsageRouter(path, now)
	live := r.inventory["example.json"]
	empty := account{ID: "exhausted", Provider: "claude"}
	r.inventory[empty.ID] = empty
	end := now.Add(12 * time.Hour)
	spent := sample{Used: 100, At: now.Add(-3 * time.Hour), Reset: end}
	reset := now.Add(24 * time.Hour)
	points := []quotaPoint{{accountKey(empty), "weekly", spent.At, spent.Reset, spent.Used}}
	for i := 2; i >= 0; i-- {
		points = append(points, quotaPoint{accountKey(live), "weekly", now.Add(-time.Duration(i) * 30 * time.Minute), reset, float64(20 - i)})
	}
	if err := testHistoryStore(t, path).save(points, now); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.writeHistory(ctx, path); err != nil {
		t.Fatal(err)
	}
	r.inventoryReady = true
	r.config.Accounts = map[string]rule{live.ID: {Limit: ptr(80)}, empty.ID: {Limit: ptr(80)}}
	r.readings[live.ID] = observation{Plan: quotaPlan{Weight: 20}, Current: &sample{Used: 20, Reset: reset, At: now}}
	for _, current := range []*sample{nil, &spent} {
		r.readings[empty.ID] = observation{Plan: quotaPlan{Weight: 5}, Current: current, Error: "Quota service returned HTTP 401"}
		view := r.overview(now).(map[string]any)
		for _, a := range view["accounts"].([]row) {
			if a.ID == empty.ID {
				if a.Current != current || a.Forecast.Weekly != nil || a.canStart(now) {
					t.Fatal("pool sample changed live forecast or admission", a)
				}
				if current == nil && (a.Forecast.PoolSample == nil || *a.Forecast.PoolSample != spent) {
					t.Error("original saved measurement lost", a.Forecast.PoolSample)
				}
			}
		}
		p := view["capacity"].(map[string]*capacityPlan)["claude"]
		if p == nil || p.Remaining != 48 || p.ObservedHours != 1 || !p.Resets[0].At.Equal(end) || p.Resets[0].Added != 16 {
			t.Error("missing weighted projection or reset", p)
		}
		history := r.poolReadings(now)
		if len(history) != 1 || history[0].remaining != 48 || history[0].oldest != 10800 || history[0].plan == nil {
			t.Error("missing historical forecast or wrong sample age", history)
		}
	}
}

func TestPoolExhaustionIsNotAPositiveBalance(t *testing.T) {
	now := time.Now().UTC()
	a := capacityFixture(now, "a", 100, 1, time.Hour)
	a.Current.At = now.Add(-2 * time.Hour)
	a.Forecast.PoolSample, a.Current = a.Current, nil
	for _, tc := range []struct {
		name   string
		change func(*row)
	}{
		{"reset", func(a *row) { a.Forecast.PoolSample.Reset = now }},
		{"invalid reset", func(a *row) { a.Forecast.PoolSample.Reset = now.Add(week) }},
		{"future", func(a *row) { a.Forecast.PoolSample.At = now.Add(time.Second) }},
		{"over limit", func(a *row) { a.Forecast.PoolSample.Used = 101 }},
		{"near limit", func(a *row) { a.Forecast.PoolSample.Used = 99.99 }},
		{"absent", func(a *row) { a.WeeklyAbsentAt = now }},
		{"newer stale reading", func(a *row) { a.Current = &sample{Used: 99, At: now.Add(-90 * time.Minute), Reset: now.Add(time.Hour)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := a
			w := *r.Forecast.PoolSample
			r.Forecast.PoolSample = &w
			tc.change(&r)
			if _, ok := projectPool("claude", []row{r}, now); ok || planCapacity(nil, []row{r}, now) != nil {
				t.Fatal("invalid sample used", r)
			}
		})
	}
}

func TestPoolKeepsMeasuredIntervalsWhileLiveReadingAdvances(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	reset := now.Add(time.Hour)
	a := account{ID: "live", Provider: "claude"}
	h := newQuotaHistory()
	for i := 0; i < 3; i++ {
		h.add(quotaPoint{accountKey(a), "weekly", now.Add(time.Duration(i-3) * 5 * time.Minute), reset, float64(i)})
	}
	rows := []row{{account: a, observation: observation{Current: &sample{Used: 5, Reset: reset, At: now}}}}
	h.setPoolRates(rows, now)
	f := rows[0].Forecast
	if f.PoolSample != nil || f.PoolSeconds != 600 || math.Abs(f.PoolRate-12) > 1e-8 {
		t.Fatal("live balance must not erase or extend measured trend", f)
	}
}

func TestForecastSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg, err := parseSettings([]byte("enabled: true\naccounts: {}"))
	if err != nil || !cfg.ClaudeRouting || cfg.CodexRouting || !cfg.HistoryEnabled || !cfg.AutoRefresh ||
		cfg.HistoryPath != filepath.Join(home, ".local/share/cliproxyapi/weekly-quota-router/history.db") {
		t.Fatal("unexpected defaults for existing config", cfg, err)
	}
	cfg, err = parseSettings([]byte("enabled: true\nclaude_routing: false\ncodex_routing: true\nhistory_enabled: false"))
	if err != nil || cfg.ClaudeRouting || !cfg.CodexRouting || cfg.HistoryEnabled {
		t.Fatal("explicit booleans ignored", cfg, err)
	}
	r := newRouter()
	r.applySettings(cfg)
	defer r.stop()
	if _, err := os.Stat(cfg.HistoryPath); !os.IsNotExist(err) || r.stopHistory != nil {
		t.Fatal("history disabled at startup must not open a database")
	}
}

func TestHistoryPauseKeepsPaceAndNeverReplaysReadings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	cfg := settings{Enabled: true, HistoryEnabled: true, HistoryPath: path}
	r := newRouter()
	defer r.stop()
	a := account{ID: "a", Provider: "claude"}
	r.inventory[a.ID] = a
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	read := func(at time.Time, used float64) {
		r.record(context.Background(), a.ID, "manual", &quotaWindows{Weekly: &sample{Used: used, Reset: reset, At: at}}, nil, at)
	}
	r.applySettings(cfg)
	read(now.Add(-20*time.Minute), 70)
	read(now.Add(-10*time.Minute), 71)
	cfg.HistoryEnabled = false
	r.applySettings(cfg)
	read(now.Add(-time.Minute), 72)
	if r.stopHistory != nil || len(r.trends.pending) != 0 || r.trends.storage != "memory" {
		t.Fatal("writer still active during pause")
	}
	if f := r.trends.forecast(row{account: a, observation: r.readings[a.ID]}, now); f.Weekly == nil || f.Weekly.Rate <= 0 {
		t.Fatal("lost in-memory pace")
	}
	cfg.HistoryEnabled = true
	r.applySettings(cfg)
	// Delayed delivery of a measurement made while storage was disabled.
	read(now.Add(-30*time.Second), 73)
	r.stop()
	db := testHistoryStore(t, path)
	points, err := db.load(now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range points {
		if p.Used >= 72 {
			t.Fatal("replayed paused observation", p)
		}
	}
	r.applySettings(cfg)
	read(time.Now().UTC(), 74)
	r.stop()
	points, err = db.load(now.Add(-time.Hour))
	if err != nil || len(points) == 0 || points[len(points)-1].Used != 74 {
		t.Fatal("new readings did not resume", points, err)
	}
}

func TestHistoryRejectsExpiredReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Second + time.Millisecond)
	for _, length := range []time.Duration{week, fiveHours} {
		if s, err := manualWindow(ptr(10), now.Add(time.Millisecond), length, now); err == nil || s != nil {
			t.Fatal("reset rounded to an expired deadline", s)
		}
	}
	r := newRouter()
	r.config = settings{HistoryPath: filepath.Join(t.TempDir(), "history.db"), HistoryEnabled: true}
	r.inventory["a"] = account{ID: "a", Provider: "claude"}
	r.observeQuota("a", observation{}, observation{
		Current:  &sample{At: now, Reset: now.Truncate(time.Second)},
		FiveHour: &sessionSample{Used: ptr(20), At: now, Reset: now.Add(time.Hour)},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.writeHistory(ctx, r.config.HistoryPath); err != nil {
		t.Fatal(err)
	}
	points, err := testHistoryStore(t, r.config.HistoryPath).load(now)
	if err != nil || len(points) != 1 || points[0].Window != "five_hour" {
		t.Fatal("invalid deadline blocked a valid reading", points, err)
	}
}

func TestElapsedPredictionCannotReplaceMissingWindow(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(time.Hour)
	at := now.Add(-2 * time.Minute)
	points := []quotaPoint{
		{"a", "weekly", at.Add(-20 * time.Minute), reset, 79},
		{"a", "weekly", at.Add(-10 * time.Minute), reset, 89},
		{"a", "weekly", at, reset, 99},
	}
	a := row{account: account{Provider: "claude"}}
	a.Forecast.Weekly = projectWindow(points, sample{99, reset, at}, 100, false, now)
	if hasForecast(a, now) {
		t.Fatal("prediction substituted for confirmed exhaustion")
	}
	a.Forecast.Weekly = projectWindow(nil, sample{100, reset, at}, 100, false, now)
	if !hasForecast(a, now) {
		t.Fatal("measured exhaustion ignored")
	}
}

func TestHistoryFlushAcrossBucketAndReset(t *testing.T) {
	r := newRouter()
	a := account{ID: "a", Provider: "codex"}
	r.inventory[a.ID] = a
	path := filepath.Join(t.TempDir(), "history.db")
	r.config.HistoryPath = path
	r.config.HistoryEnabled = true
	at := time.Now().UTC().Truncate(5 * time.Minute).Add(-5 * time.Minute)
	reset := at.Add(time.Minute)
	for _, s := range []*sample{
		{90, reset, at.Add(-time.Second)},
		{95, reset, at},
		{1, reset.Add(week), reset},
	} {
		r.record(context.Background(), a.ID, "manual", &quotaWindows{Weekly: s}, nil, s.At)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.persistHistory(ctx, path)
	db := testHistoryStore(t, path)
	points, err := db.load(at.Add(-time.Second))
	if err != nil || len(points) != 3 || points[0].Used != 90 || points[1].Used != 95 || points[2].Used != 1 {
		t.Fatal("data lost between flushes", points, err)
	}
}

func TestSessionSwitchesOnlyForOrderedSuccessfulAttempts(t *testing.T) {
	r := newRouter()
	r.inventory = map[string]account{"a": {ID: "a", Provider: "claude"}, "b": {ID: "b", Provider: "claude"}}
	start := time.Now().UTC()
	u := usageRecord{AuthID: "a", Model: "m", SessionID: "private-session", Generate: true, RequestedAt: start}
	u.Detail.CacheReadTokens, u.Detail.CacheCreationTokens = 12, 7
	r.recordUsage(u, start)
	u.AuthID = "b"
	u.RequestedAt = start.Add(time.Second)
	u.Failed = true
	r.recordUsage(u, u.RequestedAt)
	u.Failed = false
	u.RequestID = "success"
	u.RequestedAt = start.Add(2 * time.Second)
	r.recordUsage(u, u.RequestedAt)
	r.recordUsage(u, u.RequestedAt)
	u.AuthID = "a"
	u.RequestedAt = start.Add(time.Second)
	r.recordUsage(u, start.Add(3*time.Second))
	u.RequestedAt = start.Add(4 * time.Second)
	u.SessionID = "child"
	r.recordUsage(u, u.RequestedAt)
	got := r.usage["b"].stats(u.RequestedAt)
	if got.Tracked != 1 || got.Switches != 1 || got.Created != 14 || got.Read != 24 || r.usage["a"].stats(u.RequestedAt).Switches != 0 {
		t.Fatal(got)
	}
	data, err := json.Marshal(r.overview(u.RequestedAt))
	if err != nil || strings.Contains(string(data), "private-session") {
		t.Fatal("session identity leaked to dashboard")
	}
	r.replaceInventory(r.inventory, start.Add(2*time.Hour))
	if len(r.sessions) != 0 {
		t.Fatal("old session still tracked")
	}
}
