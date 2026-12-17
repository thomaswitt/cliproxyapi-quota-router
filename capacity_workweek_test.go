package main

import (
	"math"
	"reflect"
	"testing"
	"time"
)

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
