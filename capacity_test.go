package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func capacityFixture(now time.Time, id string, used float64, weight int, reset time.Duration) row {
	return row{account: account{ID: id, Provider: "claude"},
		observation: observation{Plan: quotaPlan{Weight: weight}, Current: &sample{Used: used, At: now, Reset: now.Add(reset)}},
		Forecast:    accountForecast{PoolRate: 1, PoolSeconds: 3600}}
}

func TestCapacityStaggeredWeeklyResets(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 45, 0, 0, time.FixedZone("test", 7200))
	a, b := capacityFixture(now, "private-id", 70, 20, 2*time.Hour), capacityFixture(now, "b", 0, 5, 4*time.Hour)
	a.Policy.Limit = ptr(80)
	a.Override = true
	p := planCapacity(nil, []row{b, a}, now)
	if p == nil || p.Mode != "average" || p.Remaining != 44 || p.SustainablePerDay != 12 || p.DemandPerDay != 24 || p.Unused != 40 || p.Unmet != 80 {
		t.Fatalf("bad plan %+v", p)
	}
	if len(p.Resets) != 2 || p.Resets[0].Unused != 22 || p.Resets[0].Added != 64 || p.Resets[1].Unused != 18 || p.Resets[1].Added != 20 {
		t.Fatal(p.Resets)
	}
	if len(p.Gaps) != 1 || !p.Gaps[0].Start.Equal(now.Add(88*time.Hour)) || !p.Gaps[0].End.Equal(p.End) || p.Gaps[0].Unmet != 80 {
		t.Fatal(p.Gaps)
	}
	if len(p.Points) != 169 || p.Points[2].Remaining != 84 || p.Points[4].Remaining != 84 || p.Points[168].Remaining != 0 {
		t.Fatal(p.Points)
	}
	if !reflect.DeepEqual(p, planCapacity(nil, []row{a, b}, now)) {
		t.Fatal("order affected forecast")
	}
	body, err := json.Marshal(p)
	if err != nil || strings.Contains(string(body), "private-id") {
		t.Fatal(err, string(body))
	}
}

func TestCapacityGapsEndAtResetAndUseCurrentReserveOnly(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 15, 0, 0, time.UTC)
	a, b := capacityFixture(now, "a", 99.5, 1, 90*time.Minute), capacityFixture(now, "b", 100, 1, 90*time.Minute)
	p := planCapacity(nil, []row{a, b}, now)
	if p == nil || len(p.Gaps) != 2 || len(p.Resets) != 1 || p.Resets[0].Added != 100 || p.Unused != 0 {
		t.Fatalf("%+v", p)
	}
	if !p.Gaps[0].Start.Equal(now.Add(15*time.Minute)) || !p.Gaps[0].End.Equal(now.Add(90*time.Minute)) || p.Gaps[0].Unmet != 1.25 ||
		!p.Gaps[1].Start.Equal(now.Add(101*time.Hour+30*time.Minute)) || p.Points[2].Remaining != 99.5 {
		t.Fatal(p.Gaps)
	}
	a.Current.Used = 70
	a.Policy.Limit = ptr(80)
	a.Forecast.PoolRate = 0.1
	p = planCapacity(nil, []row{a}, now)
	if p == nil || p.Remaining != 10 || len(p.Gaps) != 0 || math.Abs(p.Unused-9.85) > 1e-8 || p.Resets[0].Added != 80 {
		t.Fatalf("%+v", p)
	}
}

func TestCapacityProfileLearnsQuietHours(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	r := capacityFixture(now, "a", 36, 0, 24*time.Hour)
	h := newQuotaHistory()
	used := 0.0
	for at := now.Add(-72 * time.Hour); !at.After(now); at = at.Add(time.Hour) {
		h.add(quotaPoint{accountKey(r.account), "weekly", at, r.Current.Reset, used})
		if at.Hour() >= 8 && at.Hour() < 20 {
			used++
		}
	}
	rows := []row{r}
	h.setPoolRates(rows, now)
	p := planCapacity(&h, rows, now)
	if p == nil || p.Mode != "hourly" || p.ObservedHours != 72 || p.DemandPerDay != 12 || p.Points[8].Remaining != 63 || p.Points[20].Remaining != 52.5 || p.Unused != 52 {
		t.Fatalf("%+v", p)
	}
	// Five-hour limits do not consume additional weekly balance.
	rows[0].FiveHour = &sessionSample{Rejected: true, Reset: now.Add(time.Hour), At: now}
	if !reflect.DeepEqual(p, planCapacity(&h, rows, now)) {
		t.Fatal("five-hour gate changed weekly trajectory")
	}
}

func TestCapacityExcludesOutagesGapsAndMissingAccounts(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	a, b := capacityFixture(now, "a", 100, 20, 24*time.Hour), capacityFixture(now, "b", 80, 5, 30*time.Hour)
	b.Policy.Limit = ptr(80)
	h := newQuotaHistory()
	for i := 0; i <= 24; i++ {
		at := now.Add(time.Duration(i-24) * time.Hour)
		h.add(quotaPoint{accountKey(a.account), "weekly", at, a.Current.Reset, min(100, float64(98+i))})
		if i != 0 && i != 5 && i != 6 {
			h.add(quotaPoint{accountKey(b.account), "weekly", at, b.Current.Reset, 80})
		}
	}
	rows := []row{a, b}
	h.setPoolRates(rows, now)
	p := planCapacity(&h, rows, now)
	if p == nil || p.ObservedHours != 1 || math.Abs(p.DemandPerDay-19.2) > 1e-8 || p.Mode != "average" || !p.Gaps[0].Start.Equal(now) {
		t.Fatalf("%+v", p)
	}
	rows[1].Policy.Limit = nil
	// Now B has spendable funds. Two unknown samples remove a three-hour gap.
	p = planCapacity(&h, rows, now)
	if p == nil || p.ObservedHours != 20 || math.Abs(p.DemandPerDay-.96) > 1e-8 {
		t.Fatalf("%+v", p)
	}
	delete(h.series, seriesKey{accountKey(b.account), "weekly"})
	if planCapacity(&h, rows, now) != nil {
		t.Fatal("unobserved account counted as idle")
	}
}

func TestCapacityRequiresReliableInputs(t *testing.T) {
	now := time.Now().UTC()
	a, b := capacityFixture(now, "a", 30, 0, time.Hour), capacityFixture(now, "b", 60, 20, week)
	if planCapacity(nil, []row{a, b}, now) != nil {
		t.Fatal("unknown relative capacity")
	}
	b.Disabled = true
	if planCapacity(nil, []row{a, b}, now) == nil {
		t.Fatal("single active account needs no tier")
	}
	a.Forecast.PoolSample, a.Current = a.Current, nil
	if planCapacity(nil, []row{a}, now) == nil {
		t.Fatal("recent saved reading rejected")
	}
	stale := a
	stale.WeeklyAbsentAt = now
	for _, r := range []row{stale, {}, capacityFixture(now, "c", 10, 1, 0), b} {
		if planCapacity(nil, []row{r}, now) != nil {
			t.Fatal("unexpected projection")
		}
	}
	a.Forecast.PoolSample.At = now.Add(-poolSampleTTL - time.Second)
	if planCapacity(nil, []row{a}, now) != nil {
		t.Fatal("stale reading reused")
	}
	a.Forecast.PoolSample.At = now
	a.Forecast.PoolRate = 0
	if planCapacity(nil, []row{a}, now) != nil {
		t.Fatal("insufficient trend")
	}
}

func TestCapacityRollingBoundaryAndCorrections(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	r := capacityFixture(now, "a", 3, 1, 6*24*time.Hour)
	h := newQuotaHistory()
	priorReset := now.Add(-week + 4*time.Hour)
	for _, s := range []struct {
		offset time.Duration
		used   float64
	}{
		{-week - 30*time.Minute, 75}, {-week + 30*time.Minute, 79}, {-week + time.Hour, 78}, {-week + 2*time.Hour, 81},
		{-time.Hour, 1}, {-30 * time.Minute, 2}, {0, 3},
	} {
		at := now.Add(s.offset)
		reset := r.Current.Reset
		if at.Before(priorReset) {
			reset = priorReset
		}
		h.add(quotaPoint{accountKey(r.account), "weekly", at, reset, s.used})
	}
	rows := []row{r}
	h.setPoolRates(rows, now)
	p := planCapacity(&h, rows, now)
	// First half hour is outside the seven-day horizon. Net movement was
	// four points across two hours, then two points in the current window.
	if p == nil || p.ObservedHours != 3 || p.DemandPerDay != 48 {
		t.Fatalf("incorrect rolling cutoff %+v", p)
	}
}

func TestCapacityCorrectionsDoNotCreateHourlyDemand(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "a", 1, 1, week)
	h := newQuotaHistory()
	for i := 0; i <= 72; i++ {
		at := now.Add(time.Duration(i-72) * time.Hour)
		used := 0.0
		if i%24 == 4 || i == 72 {
			used = 1
		}
		h.add(quotaPoint{accountKey(a.account), "weekly", at, a.Current.Reset, used})
	}
	plan := planCapacity(&h, []row{a}, now)
	if plan == nil || plan.Mode != "hourly" || math.Abs(plan.DemandPerDay-1.0/3) > 1e-8 {
		t.Fatal("corrections created artificial demand", plan)
	}
}

func TestCapacityOverviewAndHistoricalReserveChange(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter("", now)
	a := r.inventory["example.json"]
	reset := now.Add(24 * time.Hour)
	r.config.Accounts = map[string]rule{a.ID: {Limit: ptr(80), Until: &reset}}
	r.readings[a.ID] = observation{Current: &sample{Used: 82, At: now, Reset: reset}}
	key := accountKey(a)
	r.trends.notePolicy(key, policyFor(a, rule{Limit: ptr(80)}, now.Add(-50*time.Hour)))
	r.trends.notePolicy(key, policyFor(a, r.config.Accounts[a.ID], now.Add(-2*time.Hour)))
	for i := -50; i <= 0; i++ {
		at := now.Add(time.Duration(i) * time.Hour)
		r.trends.add(quotaPoint{key, "weekly", at, reset, 80 + max(0, float64(i+2))})
	}
	r.inventory["unused"] = account{ID: "unused", Provider: "codex"}
	overview := r.overview(now).(map[string]any)
	plans := overview["capacity"].(map[string]*capacityPlan)
	p := plans["claude"]
	if len(plans) != 1 || p == nil || p.ObservedHours != 2 || p.Remaining != 18 || p.DemandPerDay != 24 || p.Resets[0].Added != 80 {
		t.Fatal("blocked hours diluted demand, or incorrect reserve", plans)
	}
}

func TestCapacityReleaseBetweenQuotaChecks(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	rowA := capacityFixture(now, "a", 86, 1, 24*time.Hour)
	rowA.Policy = rule{Limit: ptr(80), Until: &rowA.Current.Reset}
	rowA.Override = true
	key := accountKey(rowA.account)
	h := newQuotaHistory()
	h.notePolicy(key, policyFor(rowA.account, rowA.Policy, now.Add(-15*time.Minute)))
	for _, i := range []int{-2, -1, 0} {
		used := 80.0
		if i == 0 {
			used = 86
		}
		h.add(quotaPoint{key, "weekly", now.Add(time.Duration(i) * time.Hour), rowA.Current.Reset, used})
	}
	p := planCapacity(&h, []row{rowA}, now)
	if p == nil || p.ObservedHours != 0.25 || p.DemandPerDay != 24*24 {
		t.Fatal("expected 6 points in 15 spendable minutes", p)
	}
}

func TestCapacityConservesBalances(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 39, 12, 0, time.UTC)
	for i := 1; i < 200; i++ {
		var rows []row
		for j := 1; j <= 6; j++ {
			reset := time.Duration(1+(i*j*197)%10080) * time.Minute
			r := capacityFixture(now, string(rune('a'+j)), float64((i+j*13)%101), j, reset)
			r.Forecast.PoolRate = float64(i) / 100
			r.Policy.Limit = ptr(80)
			r.Override = (i+j)%3 == 0
			rows = append(rows, r)
		}
		p := planCapacity(nil, rows, now)
		if p == nil {
			t.Fatal("missing plan")
		}
		balance := p.Remaining - p.DemandPerDay*7
		for _, reset := range p.Resets {
			balance += reset.Added - reset.Unused
		}
		for _, gap := range p.Gaps {
			if !gap.Start.Before(gap.End) || gap.Unmet < 0 {
				t.Fatal(gap)
			}
			balance += gap.Unmet
		}
		if math.Abs(balance-p.Points[len(p.Points)-1].Remaining) > 1e-8 {
			t.Fatalf("case %d: unmatched %.12g", i, balance)
		}
		for _, point := range p.Points {
			if point.Remaining < 0 || point.Remaining > 100+1e-8 {
				t.Fatal(point)
			}
		}
	}
}
