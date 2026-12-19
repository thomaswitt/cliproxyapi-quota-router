package main

import (
	"math"
	"testing"
	"time"
)

func TestFiveHourPlanReplay(t *testing.T) {
	// Saturday's snapshot: five Max accounts at weekly limit or reserve,
	// one still serving, and a smaller Team account returning at 16:50.
	now := time.Date(2026, 12, 19, 13, 34, 45, 541000000, time.FixedZone("EET", 7200))
	teamReset := time.Date(2026, 12, 19, 16, 50, 0, 0, now.Location())
	maxReset := teamReset.Add(40 * time.Minute)
	for _, tc := range []struct {
		speed         float64
		seconds, team int
	}{
		{1, 39, 3},
		{1.12, 292, 4},
	} {
		team := shortAccount(now, "team", 100, 0, teamReset.Sub(now))
		team.Plan, team.Priority, team.Current.Used = quotaPlan{"Team", 5}, 10, 17
		team.FiveHour.At = now.Add(-38 * time.Minute)
		rate := 38.11300983099071 * tc.speed
		active := shortAccount(now, "serving", 34, rate, maxReset.Sub(now))
		active.Current.Used = 42
		active.FiveHour.At = now.Add(-6541 * time.Millisecond)
		rows := []row{team, active}
		for _, id := range []string{"a", "b", "c", "d", "e"} {
			a := shortAccount(now, id, 0, 0, time.Hour)
			a.Current.Used, a.FiveHour = 100, nil
			rows = append(rows, a)
		}
		for i := range rows {
			rows[i].Forecast.FiveHourPoolRate = rate * 20 / 125
		}
		o := shortForecast(t, now, rows...).ShortTerm
		if len(o.Gaps) != 2 || !o.Gaps[0].End.Equal(teamReset) || !o.Gaps[1].End.Equal(maxReset) ||
			int(math.Round(o.Gaps[1].End.Sub(o.Gaps[1].Start).Seconds())) != tc.seconds {
			t.Fatalf("missed second cutoff at speed %g: %+v", tc.speed, o)
		}
		teamSpans, activeSpans := o.Available[team.Forecast.PoolKey], o.Available[active.Forecast.PoolKey]
		if len(o.Available) != 2 || len(teamSpans) != 1 || !teamSpans[0].Start.Equal(teamReset) ||
			!teamSpans[0].End.Equal(o.Gaps[1].Start) || len(activeSpans) != 2 ||
			!activeSpans[0].Start.Equal(now) || !activeSpans[0].End.Equal(o.Gaps[0].Start) ||
			!activeSpans[1].Start.Equal(maxReset) || !activeSpans[1].End.Equal(now.Add(fiveHours)) {
			t.Fatalf("reset or reduction trial changed the projected availability: %+v", o.Available)
		}
		opts := o.Options
		if opts == nil || opts.ExtraMax != 1 || opts.ExtraTeam != tc.team || !opts.ReduceUntil.Equal(maxReset) {
			t.Fatalf("wrong full-plan alternatives at speed %g: %+v", tc.speed, opts)
		}
		if tc.speed == 1 && (math.Abs(opts.GapFreeFactor-.53161232) > 1e-7 || math.Abs(o.Gaps[0].Start.Sub(now).Hours()-1.72987520) > 1e-7) {
			t.Fatalf("unexpected gap or pace: %+v", opts)
		}
	}
}

func TestFiveHourPooledRateAfterHandoff(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	blocked := shortAccount(now, "blocked", 100, 0, 2*time.Hour)
	blocked.FiveHour.At = now.Add(-2 * time.Minute)
	active := shortAccount(now, "active", 70, 1, 3*time.Hour)
	blocked.Forecast.FiveHourPoolRate, active.Forecast.FiveHourPoolRate = 15, 15
	o := shortForecast(t, now, active, blocked).ShortTerm
	if o.Rate != 15 || len(o.Gaps) != 1 || !o.Gaps[0].Start.Equal(now.Add(time.Hour)) || !o.Gaps[0].End.Equal(blocked.FiveHour.Reset) {
		t.Fatalf("pooled demand lost or counted twice: %+v", o)
	}
	for _, a := range []*row{&active, &blocked} {
		a.Forecast.FiveHourPoolRate = -1
	}
	o = shortForecast(t, now, active, blocked).ShortTerm
	if o.Available != nil || o.Options != nil || o.Rate != 0 || o.Unknown != 1 || len(o.MissingKeys) != 0 || len(o.Gaps) != 0 {
		t.Fatalf("long idle must suppress obsolete per-account rate: %+v", o)
	}
}

func TestFiveHourConditionalRisk(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	active := shortAccount(now, "active", 60, 20, 4*time.Hour)
	stale := shortAccount(now, "backup", 99, 0, 3*time.Hour)
	stale.FiveHour.At = now.Add(-sampleTTL)
	o := shortForecast(t, now, active, stale).ShortTerm
	if o.Available != nil || len(o.Gaps) != 0 || o.Options != nil || o.Unknown != 1 || len(o.MissingKeys) != 1 || o.MissingKeys[0] != stale.Forecast.PoolKey ||
		len(o.PossibleGaps) != 1 || !o.PossibleGaps[0].Start.Equal(now.Add(2*time.Hour)) || !o.PossibleGaps[0].End.Equal(stale.FiveHour.Reset) {
		t.Fatalf("stale 1%% fallback must only support a conditional warning: %+v", o)
	}
	stale.Current.Used = 100
	o = shortForecast(t, now, active, stale).ShortTerm
	if o.Unknown != 0 || o.Options == nil || len(o.Gaps) != 1 || len(o.PossibleGaps) != 0 {
		t.Fatalf("an exhausted week should not invalidate the outlook: %+v", o)
	}
	stale.Current.Reset = now.Add(time.Hour)
	if o = shortForecast(t, now, active, stale).ShortTerm; o.Unknown != 1 || o.Options != nil {
		t.Fatalf("missing reading needed after imminent weekly reset: %+v", o)
	}
}

func TestFiveHourAvailableIncludesIdleBackups(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	a := shortAccount(now, "active", 10, 5, 4*time.Hour)
	b := shortAccount(now, "idle", 10, 0, 2*time.Hour)
	a.Priority = 10
	o := shortForecast(t, now, a, b).ShortTerm
	for _, row := range []row{a, b} {
		spans := o.Available[row.Forecast.PoolKey]
		if len(spans) != 1 || !spans[0].Start.Equal(now) || !spans[0].End.Equal(now.Add(fiveHours)) {
			t.Fatalf("both accounts have quota throughout the forecast: %+v", o.Available)
		}
	}
}

func TestFiveHourCalibratedWeights(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	team := shortAccount(now, "team", 100, 0, time.Hour)
	team.Plan, team.Priority, team.Forecast.FiveHourWeight = quotaPlan{"Team", 5}, 10, 8
	maxPlan := shortAccount(now, "max", 90, 40, 4*time.Hour)
	team.Forecast.FiveHourPoolRate, maxPlan.Forecast.FiveHourPoolRate = 40*20.0/28, 40*20.0/28
	o := shortForecast(t, now, maxPlan, team).ShortTerm
	if o.Options == nil || o.Options.TeamWeight != 8 || o.Options.ExtraTeam != 3 || o.Options.ExtraMax != 2 ||
		len(o.Gaps) != 2 || !o.Gaps[0].Start.Equal(now.Add(15*time.Minute)) || !o.Gaps[1].Start.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("backup sizing must share the calibrated short weights: %+v, %+v", o, o.Options)
	}
}

func TestFiveHourOptionsExactResetAndWeeklyConstraint(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	a := shortAccount(now, "only", 0, 25, 4*time.Hour)
	o := shortForecast(t, now, a).ShortTerm
	if len(o.Gaps) != 0 || o.Options == nil || o.Options.ExtraMax != 0 || o.Options.GapFreeFactor != 1 || !o.Options.ReduceUntil.IsZero() {
		t.Fatalf("reset at exact cutoff produced a gap: %+v", o)
	}
	a.Forecast.PoolRate, a.Policy.Limit, a.Current.Used = 30, ptr(80), 70
	o = shortForecast(t, now, a).ShortTerm
	if len(o.Gaps) != 0 || o.Options == nil || o.Options.ExtraMax != 2 || o.Options.ExtraTeam != 6 || len(o.Options.Gaps) != 1 ||
		!o.Options.Gaps[0].Start.Equal(now.Add(20*time.Minute)) || math.Abs(o.Options.GapFreeFactor-1.0/15) > 1e-6 {
		t.Fatalf("weekly-only deficit must consume the backup weekly budget: %+v", o.Options)
	}
}

func TestFiveHourBackupsBounded(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	a := shortAccount(now, "only", 100, 0, 4*time.Hour)
	a.Forecast.FiveHourPoolRate = 1e6
	o := shortForecast(t, now, a).ShortTerm
	if o.Options == nil || o.Options.ExtraMax != -1 || o.Options.ExtraTeam != -1 || o.Options.GapFreeFactor != 0 {
		t.Fatalf("unbounded demand or impossible reduction: %+v", o.Options)
	}
}

func TestFiveHourReductionAtWholePercent(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	a := shortAccount(now, "only", 36, 20, 4*time.Hour)
	o := shortForecast(t, now, a).ShortTerm
	if o.Options == nil || math.Abs(o.Options.GapFreeFactor-.8) > 1e-10 || !o.Options.ReduceUntil.Equal(a.FiveHour.Reset) {
		t.Fatalf("64 points for 4 hours at 20/h should require exactly a 20%% cut: %+v", o.Options)
	}
}

func TestFiveHourHypotheticalTeamUsesCalibration(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	a := shortAccount(now, "max", 50, 20, 5*time.Hour)
	if o := shortForecast(t, now, a).ShortTerm; o.Options == nil || o.Options.ExtraTeam != 2 {
		t.Fatalf("nominal 5x tier: %+v", o.Options)
	}
	a.Forecast.FiveHourTeamWeight = 6
	o := shortForecast(t, now, a).ShortTerm
	if o.Options == nil || o.Options.TeamWeight != 6 || o.Options.ExtraTeam != 2 {
		t.Fatalf("hypothetical Team plan ignored the calibration: %+v", o.Options)
	}
	a.Forecast.FiveHourTeamWeight = 4
	o = shortForecast(t, now, a).ShortTerm
	if o.Options == nil || o.Options.TeamWeight != 4 || o.Options.ExtraTeam != 3 || o.Options.ExtraMax != 1 {
		t.Fatalf("lower calibrated weight must increase Team requirement only: %+v", o.Options)
	}
}

func TestFiveHourIdleAndStaleDoNotAdvertiseCoverage(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	recent := shortAccount(now, "active", 20, 15, 3*time.Hour)
	idle := shortAccount(now, "idle", 99, 10, 2*time.Hour)
	idle.FiveHour.At = now.Add(-time.Hour)
	recent.Forecast.FiveHourPoolRate, idle.Forecast.FiveHourPoolRate = -1, -1
	o := shortForecast(t, now, recent, idle).ShortTerm
	if o.Options != nil || len(o.Gaps) > 0 || len(o.PossibleGaps) > 0 || len(o.MissingKeys) != 1 ||
		o.MissingKeys[0] != idle.Forecast.PoolKey || o.Rate != 0 {
		t.Fatalf("old usage leaked through after inactivity: %+v", o)
	}
	recent.FiveHour.Used, idle.FiveHour.Used = ptr(100), ptr(100)
	o = shortForecast(t, now, recent, idle).ShortTerm
	if o.Options != nil || len(o.Gaps) != 1 || !o.Gaps[0].Start.Equal(now) || !o.Gaps[0].End.Equal(idle.FiveHour.Reset) {
		t.Fatalf("observed interruption must be reported without guessing demand: %+v", o)
	}
}
