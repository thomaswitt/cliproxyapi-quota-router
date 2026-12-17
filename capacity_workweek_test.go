package main

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

func checkFactor(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatal("missing sustainable pace")
	}
	if math.Abs(*got-want) > 1e-8 {
		t.Fatalf("got factor %.12g, want %.12g", *got, want)
	}
}

func TestGapFreePaceCountsBriefShortfallsAndPreservesCurrentDemand(t *testing.T) {
	now := time.Date(2026, 12, 14, 8, 15, 0, 0, time.UTC)
	a := capacityFixture(now, "a", 30, 20, 70*time.Hour+6*time.Minute)
	b := capacityFixture(now, "b", 30, 5, 70*time.Hour+6*time.Minute)
	p := planCapacity(nil, []row{a, b}, now)
	if p.GapFreeFactor != nil || len(p.Gaps) != 1 || p.Gaps[0].End.Sub(p.Gaps[0].Start) != 6*time.Minute {
		t.Fatal("expected a six-minute gap and no comparison for normal polling")
	}
	p.compareSchedules(time.UTC)
	checkFactor(t, p.GapFreeFactor, 70/70.1)
	checkFactor(t, p.Workweek.GapFreeFactor, 70/70.1)
	for _, zone := range []*time.Location{nil, time.UTC} {
		last := 0.0
		for i := 0; i <= 25; i++ {
			trial := p.scenario()
			trial.project(slices.Clone(p.members), func(at time.Time) float64 {
				return p.rate(at) * float64(i) / 10
			}, zone, false)
			if trial.Unmet < last {
				t.Fatal("higher demand reduced unmet demand")
			}
			last = trial.Unmet
			if i == 10 && zone == nil && !reflect.DeepEqual(trial.Gaps, p.Gaps) {
				t.Fatal("factor one must reproduce the baseline")
			}
		}
	}
	if p.gapFreeFactor(0, nil, nil) != nil || (&capacityPlan{}).gapFreeFactor(168, nil, nil) != nil {
		t.Fatal("cannot estimate pace for zero demand or missing members")
	}
}

func TestGapFreePaceEmptyUntilFirstReset(t *testing.T) {
	for _, day := range []int{14, 19} { // Monday, Saturday
		now := time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC)
		p := planCapacityWithWorkweek(nil, []row{capacityFixture(now, "a", 100, 1, 12*time.Hour)}, now, time.UTC)
		if *p.GapFreeFactor != 0 || (day == 14 && *p.Workweek.GapFreeFactor != 0) {
			t.Fatal("empty pool cannot sustain any positive pace before the reset")
		}
		if day == 19 {
			checkFactor(t, p.Workweek.GapFreeFactor, 100.0/120)
		}
	}
}

func TestGapFreePaceCanExceedOne(t *testing.T) {
	now := time.Date(2026, 12, 14, 8, 15, 0, 0, time.UTC)
	p := planCapacity(nil, []row{capacityFixture(now, "a", 0, 20, 84*time.Hour)}, now)
	p.compareSchedules(time.UTC)
	checkFactor(t, p.GapFreeFactor, 100.0/84)
}

func planCapacityWithWorkweek(h *quotaHistory, rows []row, now time.Time, workweek *time.Location) *capacityPlan {
	p := planCapacity(h, rows, now)
	if p != nil {
		p.compareSchedules(workweek)
	}
	return p
}

func TestCapacityWorkweekKeepsWeekendResetAndRestoresReserve(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) // Friday
	a := capacityFixture(now, "a", 95, 20, 22*time.Hour)
	a.Policy.Limit, a.Override = ptr(80), true
	rows := []row{a}
	full := planCapacity(nil, rows, now)
	p := planCapacityWithWorkweek(nil, rows, now, time.UTC)
	if full == nil || full.Workweek != nil || full.Unmet != 83 || p == nil || p.Workweek == nil {
		t.Fatal("expected seven-day demand of 168 with 5 + 80 points available")
	}
	w := p.Workweek
	checkFactor(t, p.GapFreeFactor, 5.0/22)
	checkFactor(t, w.GapFreeFactor, 5.0/12)
	p.GapFreeFactor = nil
	p.Workweek = nil
	if !reflect.DeepEqual(full, p) {
		t.Fatal("workweek comparison changed the standard forecast or account cutoffs")
	}
	// The one-week release expires on Saturday. Monday starts with 80 points.
	want := []capacityGap{
		{now.Add(5 * time.Hour), now.Add(12 * time.Hour), 7},
		{now.Add(140 * time.Hour), now.Add(week), 28},
	}
	if math.Abs(w.DemandPerDay*7-120) > 1e-8 || w.Unmet != 35 || !reflect.DeepEqual(w.Gaps, want) {
		t.Fatalf("unexpected weekday demand or reset %+v", w)
	}
}

func TestCapacityWorkweekCanAvoidAllGaps(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "a", 70, 20, 36*time.Hour)
	p := planCapacityWithWorkweek(nil, []row{a}, now, time.UTC)
	// Friday needs 24 of 30 points. Saturday's reset covers all 96 hours from Monday.
	if p == nil || p.Unmet != 38 || p.Workweek == nil || p.Workweek.Unmet != 0 || len(p.Workweek.Gaps) != 0 {
		t.Fatal("expected gaps only with weekend demand", p)
	}
}

func TestCapacityWorkweekSplitsGapsAtLocalMidnight(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		loc          *time.Location
		month        time.Month
		friday       int
		weekendHours int
	}{
		{time.FixedZone("NPT", 5*3600+45*60), time.December, 18, 48},
		{berlin, time.March, 27, 47},
		{berlin, time.October, 23, 49},
	} {
		now := time.Date(2026, tc.month, tc.friday, 21, 30, 0, 0, tc.loc).UTC()
		sat := time.Date(2026, tc.month, tc.friday+1, 0, 0, 0, 0, tc.loc)
		mon := sat.AddDate(0, 0, 2)
		p := planCapacityWithWorkweek(nil, []row{capacityFixture(now, "empty", 100, 1, week)}, now, tc.loc)
		if p == nil || p.Workweek == nil || p.Unmet != 168 {
			t.Fatal("expected the pool to be empty through the forecast horizon")
		}
		w := p.Workweek
		checkFactor(t, w.GapFreeFactor, 0)
		want := float64(168 - tc.weekendHours)
		if w.Unmet != want || math.Abs(w.DemandPerDay*7-want) > 1e-8 || len(w.Gaps) != 2 ||
			!w.Gaps[0].Start.Equal(now) || !w.Gaps[0].End.Equal(sat) ||
			!w.Gaps[1].Start.Equal(mon) || !w.Gaps[1].End.Equal(p.End) {
			t.Fatalf("wrong local weekend from %v to %v, got %+v", sat, mon, w)
		}
	}
}

func TestCapacityWorkweekPreservesHourlyDemand(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "a", 12, 20, 6*24*time.Hour)
	a.Policy.Limit = ptr(17)
	h := newQuotaHistory()
	for i := 0; i <= 24; i++ {
		h.add(quotaPoint{accountKey(a.account), "weekly", now.Add(time.Duration(i-24) * time.Hour),
			a.Current.Reset, float64(min(12, max(0, i-8)))})
	}
	rows := []row{a}
	h.setPoolRates(rows, now)
	p := planCapacityWithWorkweek(&h, rows, now, time.UTC)
	// Five points last until Friday noon at 0.25/h overnight and 0.75/h from 08:00.
	if p == nil || p.Mode != "hourly" || p.Workweek == nil || p.Unmet != 67 || p.Workweek.Unmet != 43 ||
		len(p.Workweek.Gaps) != 2 || !p.Workweek.Gaps[0].Start.Equal(now.Add(12*time.Hour)) {
		t.Fatalf("expected the same busy-hour pace through Friday noon, got %+v", p)
	}
}
