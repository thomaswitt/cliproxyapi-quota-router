package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func shortAccount(now time.Time, id string, used, rate float64, reset time.Duration) row {
	a := capacityFixture(now, id, 40, 20, 6*24*time.Hour)
	a.Forecast.PoolKey = accountKey(a.account)
	a.Forecast.PoolRate = 0.1
	a.FiveHour = &sessionSample{Used: ptr(used), At: now, Reset: now.Add(reset)}
	if rate > 0 {
		a.Forecast.FiveHour = &windowForecast{At: now, Rate: rate, Reset: a.FiveHour.Reset}
	}
	return a
}

func shortForecast(t *testing.T, now time.Time, rows ...row) *providerForecast {
	t.Helper()
	p := planCapacity(nil, rows, now)
	if p == nil {
		t.Fatal("missing weekly plan")
	}
	before, _ := json.Marshal(p)
	f := summarizeForecast(rows, "memory", now, map[string]*capacityPlan{"claude": p}).Providers["claude"]
	after, err := json.Marshal(p)
	if err != nil || string(before) != string(after) || !reflect.DeepEqual(p, planCapacity(nil, rows, now)) {
		t.Fatal("short forecast changed the weekly plan")
	}
	return f
}

func TestLastAccountFiveHourOutage(t *testing.T) {
	now := time.Date(2026, 12, 19, 1, 11, 0, 0, time.FixedZone("EET", 7200))
	a := shortAccount(now, "last", 100, 0, 49*time.Minute)
	b := shortAccount(now, "reserved", 0, 0, time.Hour)
	b.Policy.Limit, b.Current.Used = ptr(80), 80
	c := shortAccount(now, "exhausted", 0, 0, time.Hour)
	c.Current.Used = 100
	for _, age := range []time.Duration{0, 30 * time.Minute, 49 * time.Minute} {
		at := now.Add(age)
		f := shortForecast(t, at, a, b, c)
		if age == 49*time.Minute {
			if f.FiveHourGap || f.ShortTerm.Unknown != 1 {
				t.Fatal("expired reading implied coverage", f)
			}
			continue
		}
		if !f.FiveHourGap || !f.EmptyAt.Equal(at) || !f.Until.Equal(a.FiveHour.Reset) || !f.ShortTerm.Blocks[a.Forecast.PoolKey].Confirmed {
			t.Fatalf("missed real hold %+v", f)
		}
	}
	a.FiveHour.Used, a.FiveHour.Rejected = nil, true
	p := summarizeForecast([]row{a, b, c}, "memory", now, nil).Providers["claude"]
	if !p.FiveHourGap || !p.Until.Equal(a.FiveHour.Reset) {
		t.Fatal("restart lost a rejection without a percentage")
	}
	b.Override = true
	if f := shortForecast(t, now, a, b, c); f.FiveHourGap {
		t.Fatal("weekly release ignored", f)
	}
}

func TestFiveHourTransferUsesPlanWeights(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 34, 0, 0, time.UTC)
	a := shortAccount(now, "team", 56, 0, 4*time.Hour)
	a.Priority, a.Plan.Weight = 10, 5
	h := newQuotaHistory()
	for i := range 5 {
		h.add(quotaPoint{a.Forecast.PoolKey, "five_hour", now.Add(time.Duration(i-4) * 5 * time.Minute), a.FiveHour.Reset, 8 + 12*float64(i)})
	}
	a.Forecast.FiveHour = h.forecast(a, now).FiveHour
	if a.Forecast.FiveHour == nil || math.Abs(a.Forecast.FiveHour.Rate-144) > 1e-8 {
		t.Fatal("expected 48 points in 20 minutes")
	}
	b := shortAccount(now, "fallback", 60, 0, 3*time.Hour)
	f := shortForecast(t, now, b, a)
	// 44 / 144h on Team, then 40 / 36h on the four-times larger plan.
	start := now.Add(85 * time.Minute)
	if !f.FiveHourGap || !f.EmptyAt.Equal(start) || !f.Until.Equal(b.FiveHour.Reset) ||
		!f.ShortTerm.Mixed || f.ShortTerm.Unknown != 0 || len(f.ShortTerm.Gaps) != 1 {
		t.Fatalf("wrong handoff %+v %+v", f, f.ShortTerm)
	}
	if !f.ShortTerm.Blocks[a.Forecast.PoolKey].Start.Equal(now.Add(1100*time.Second)) ||
		!f.ShortTerm.Blocks[b.Forecast.PoolKey].Start.Equal(start) {
		t.Fatal("wrong account cutoffs", f.ShortTerm.Blocks)
	}
	b.FiveHour.Reset = now.Add(time.Hour)
	f = shortForecast(t, now, a, b)
	// The early refill prevents the gap at 85 minutes. Its next 100 points
	// still run out after 100/36 hours, before the Team account returns.
	if !f.FiveHourGap || len(f.ShortTerm.Blocks) != 1 || len(f.ShortTerm.Gaps) != 2 ||
		!f.EmptyAt.Equal(now.Add(3*time.Hour+46*time.Minute+40*time.Second)) ||
		!f.Until.Equal(a.FiveHour.Reset) || !f.ShortTerm.Gaps[1].End.Equal(now.Add(fiveHours)) {
		t.Fatal("a reset must contribute one finite window", f.ShortTerm)
	}
}

func TestFiveHourReadingCoverage(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 49, 0, 0, time.UTC)
	a := shortAccount(now, "a", 98, 60, time.Hour)
	a.FiveHour.At = now.Add(-4 * time.Minute)
	a.Forecast.FiveHour.At = a.FiveHour.At
	f := shortForecast(t, now, a)
	if !f.EmptyAt.Equal(now) || f.ShortTerm.Blocks[a.Forecast.PoolKey].Confirmed {
		t.Fatal("reading age ignored or projected hold treated as confirmed", f)
	}
	b := shortAccount(now, "b", 98, 60, time.Hour)
	b.FiveHour.At = now.Add(-sampleTTL)
	f = shortForecast(t, now, a, b)
	if f.FiveHourGap || f.ShortTerm.Unknown != 1 {
		t.Fatal("stale backup balance treated as measured", f)
	}
	b.FiveHour, b.Forecast.FiveHour, b.FiveHourAbsentAt = nil, nil, now
	f = shortForecast(t, now, a, b)
	if !f.FiveHourGap || f.ShortTerm.Unknown != 0 || !f.EmptyAt.Equal(now.Add(200*time.Minute)) {
		t.Fatal("explicitly absent window must contribute one finite balance", f)
	}
	b.Gate = "unknown"
	if shortForecast(t, now, a, b).ShortTerm.Unknown != 1 {
		t.Fatal("unverified reserve margin treated as certain")
	}
	a.FiveHour.At = now
	a.Forecast.FiveHour = nil
	if shortForecast(t, now, a).ShortTerm.Unknown != 1 {
		t.Fatal("no trend should not imply coverage")
	}
}

func TestPartialFiveHourCoverage(t *testing.T) {
	now := time.Date(2026, 12, 20, 11, 46, 0, 0, time.UTC)
	active := shortAccount(now, "active", 20, 0, fiveHours)
	backup := shortAccount(now, "backup", 0, 0, fiveHours)
	backup.FiveHour = nil
	active.Forecast.FiveHourPoolRate = 5
	o := shortForecast(t, now, active, backup).ShortTerm
	if !o.CoveredUntil.Equal(now.Add(fiveHours)) || o.Unknown != 1 || o.Options != nil ||
		o.Available != nil || len(o.Gaps) != 0 || len(o.PossibleGaps) != 0 {
		t.Fatalf("known balance alone covers the horizon: %+v", o)
	}

	// The active account has 20 weighted points and needs a backup in two hours.
	active.FiveHour.Used, active.Forecast.FiveHourPoolRate = ptr(60), 10
	o = shortForecast(t, now, active, backup).ShortTerm
	if !o.CoveredUntil.Equal(now.Add(2*time.Hour)) || len(o.PossibleGaps) != 1 ||
		!o.PossibleGaps[0].Start.Equal(o.CoveredUntil) || len(o.Gaps) != 0 {
		t.Fatalf("only the first two hours are covered: %+v", o)
	}

	// With the backup on a weekly hold, the active account's last half
	// point runs out before the backup's weekly reset.
	active.Current.Used, backup.Current.Used = 99, 100
	active.Forecast.PoolRate, backup.Forecast.PoolRate = 1, 1
	backup.Current.Reset = now.Add(2 * time.Hour)
	o = shortForecast(t, now, active, backup).ShortTerm
	if !o.CoveredUntil.Equal(now.Add(30*time.Minute)) || len(o.PossibleGaps) != 1 ||
		!o.PossibleGaps[0].Start.Equal(backup.Current.Reset) {
		t.Fatalf("the earlier weekly deficit must cap coverage: %+v", o)
	}
}

func TestPartialCoverageHintOmitted(t *testing.T) {
	now := time.Date(2026, 12, 20, 11, 46, 0, 0, time.UTC)
	active := shortAccount(now, "active", 20, 0, fiveHours)
	backup := shortAccount(now, "backup", 0, 0, fiveHours)
	check := func(reason string) {
		t.Helper()
		o := shortForecast(t, now, active, backup).ShortTerm
		data, err := json.Marshal(o)
		if err != nil || !o.CoveredUntil.IsZero() || strings.Contains(string(data), "covered_until") {
			t.Fatalf("%s: unexpected coverage hint: %s (%v)", reason, data, err)
		}
	}
	active.Forecast.FiveHourPoolRate = 5
	check("complete forecast")
	backup.FiveHour = nil
	active.Forecast.FiveHourPoolRate = 0
	check("no pace")
	active.Forecast.FiveHourPoolRate = 5
	active.FiveHour.Used = ptr(100)
	check("deficit now")
}

func TestFiveHourHoldsAcrossWeeklyResets(t *testing.T) {
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	a := shortAccount(now, "a", 100, 0, 2*time.Hour)
	a.Current.Used, a.Current.Reset = 100, now.Add(30*time.Minute)
	f := shortForecast(t, now, a)
	if !f.EmptyAt.Equal(now) || !f.Until.Equal(a.FiveHour.Reset) || !f.FiveHourGap || !f.ShortTerm.Gaps[0].Start.Equal(a.Current.Reset) {
		t.Fatal("earlier weekly reset cannot unblock a concurrent short hold", f)
	}
	a.Current.Used, a.Forecast.PoolRate = 79, 10
	a.Policy.Limit = ptr(80)
	a.FiveHour.Used = ptr(90)
	a.Forecast.FiveHour = &windowForecast{At: now, Reset: a.FiveHour.Reset, Rate: 30}
	f = shortForecast(t, now, a)
	// Consume one weekly point in 6m, pause for 24m, then use the
	// remaining seven short-window points in 14m after the weekly reset.
	if !f.EmptyAt.Equal(now.Add(6*time.Minute)) || f.FiveHourGap || len(f.ShortTerm.Gaps) != 1 ||
		!f.ShortTerm.Gaps[0].Start.Equal(now.Add(44*time.Minute)) {
		t.Fatal("reserve did not pause short-window spend", f, f.ShortTerm.Gaps)
	}
}
