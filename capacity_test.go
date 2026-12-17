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
	first, last := p.Windows[accountKey(a.account)], p.Windows[accountKey(b.account)]
	if first.Limit != 100 || first.NextLimit != 80 || !first.LimitAt.IsZero() ||
		!first.NextLimitAt.Equal(now.Add(68*time.Hour)) || !last.NextLimitAt.Equal(p.Gaps[0].Start) {
		t.Fatalf("reserve release outlived the first reset or incorrect renewed cutoffs: %+v %+v", first, last)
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

func TestCapacityPriorityHandoffSharesPoolDeadline(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 7, 0, 0, time.UTC)
	a := capacityFixture(now, "active", 78.75, 5, 3*time.Hour)
	b := capacityFixture(now, "idle", 79.375, 20, 2*time.Hour)
	a.Priority, b.Priority = 5, 1
	a.Policy.Limit, b.Policy.Limit = ptr(80), ptr(80)
	a.Forecast.PoolRate, b.Forecast.PoolRate = 5, 0

	// At one pool point per hour, A supplies 0.25 and B takes over for 0.5.
	// Both run out within the same clock hour despite B's idle history.
	p := planCapacity(nil, []row{b, a}, now)
	if p == nil || p.Remaining != 0.75 || len(p.Windows) != 2 || len(p.Gaps) == 0 {
		t.Fatalf("missing pool projection %+v", p)
	}
	first, last := p.Windows[accountKey(a.account)], p.Windows[accountKey(b.account)]
	if first.Remaining != 1.25 || first.Weight != 5 || first.Priority != 5 || first.Limit != 80 ||
		!first.Reset.Equal(a.Current.Reset) || !first.LimitAt.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("wrong first cutoff %+v", first)
	}
	if last.Remaining != 0.625 || !last.LimitAt.Equal(now.Add(45*time.Minute)) ||
		!last.LimitAt.Equal(p.Gaps[0].Start) || !p.Gaps[0].End.Equal(b.Current.Reset) || p.Points[1].Remaining != 0 {
		t.Fatalf("final window %+v disagrees with gap %+v", last, p.Gaps[0])
	}
}

func TestCapacityReplenishedPriorityResumesBeforeBackupReset(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "preferred", 80, 20, 30*time.Minute)
	b := capacityFixture(now, "backup", 98, 20, 2*time.Hour)
	a.Priority, b.Priority = 5, 1
	a.Policy.Limit = ptr(80)
	p := planCapacity(nil, []row{a, b}, now)
	if p == nil || len(p.Resets) != 2 || len(p.Windows) != 2 {
		t.Fatalf("missing resets %+v", p)
	}
	// B supplies only the first 30 minutes. Half its pool point expires unused.
	if !p.Windows[accountKey(a.account)].LimitAt.Equal(now) || !p.Windows[accountKey(b.account)].LimitAt.IsZero() ||
		p.Resets[0].Added != 40 || p.Resets[1].Unused != 0.5 || p.Resets[1].Remaining != 88.5 {
		t.Fatalf("windows %+v resets %+v", p.Windows, p.Resets)
	}
}

func TestCapacityGapsEndAtResetAndUseCurrentReserveOnly(t *testing.T) {
	now := time.Date(2026, 12, 16, 11, 15, 0, 0, time.UTC)
	a, b := capacityFixture(now, "a", 99.5, 1, 90*time.Minute), capacityFixture(now, "b", 100, 1, 90*time.Minute)
	a.Priority = 1
	p := planCapacity(nil, []row{a, b}, now)
	if p == nil || len(p.Gaps) != 2 || len(p.Resets) != 1 || p.Resets[0].Added != 100 || p.Unused != 0 {
		t.Fatalf("%+v", p)
	}
	if !p.Gaps[0].Start.Equal(now.Add(15*time.Minute)) || !p.Gaps[0].End.Equal(now.Add(90*time.Minute)) || p.Gaps[0].Unmet != 1.25 ||
		!p.Gaps[1].Start.Equal(now.Add(101*time.Hour+30*time.Minute)) || p.Points[2].Remaining != 99.5 {
		t.Fatal(p.Gaps)
	}
	first, last := p.Windows[accountKey(a.account)], p.Windows[accountKey(b.account)]
	if !first.LimitAt.Equal(p.Gaps[0].Start) || !last.LimitAt.Equal(now) ||
		!first.NextLimitAt.Equal(first.Reset.Add(50*time.Hour)) || !last.NextLimitAt.Equal(p.Gaps[1].Start) {
		t.Fatalf("incorrect depletion before or after simultaneous resets: %+v %+v", first, last)
	}
	a.Current.Used = 70
	a.Policy.Limit = ptr(80)
	a.Forecast.PoolRate = 0.1
	p = planCapacity(nil, []row{a}, now)
	if p == nil || p.Remaining != 10 || len(p.Gaps) != 0 || math.Abs(p.Unused-9.85) > 1e-8 || p.Resets[0].Added != 80 {
		t.Fatalf("%+v", p)
	}
	if w := p.Windows[accountKey(a.account)]; w.NextLimit != 80 || !w.NextLimitAt.IsZero() {
		t.Fatal("renewed balance should last through the horizon", w)
	}
}

func TestCapacityNoRenewalAfterOneWeekRelease(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "one-week", 99, 1, 2*time.Hour)
	a.Policy.Limit, a.Override = ptr(0), true
	p := planCapacity(nil, []row{a}, now)
	if p == nil || len(p.Gaps) != 1 || !p.Gaps[0].Start.Equal(now.Add(time.Hour)) || !p.Gaps[0].End.Equal(p.End) {
		t.Fatal("zero allowance should not interrupt the gap", p)
	}
	w := p.Windows[accountKey(a.account)]
	body, err := json.Marshal(w)
	if err != nil || !strings.Contains(string(body), `"next_limit":0`) || strings.Contains(string(body), `"next_limit_at"`) {
		t.Fatal("zero allowance must be explicit without a second cutoff", string(body), err)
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

func TestCapacityQuietNightDoesNotDiluteFollowingDays(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	a := capacityFixture(now, "a", 12, 1, week)
	h := newQuotaHistory()
	// One workday between two nights. Averaging all 36 hours predicts
	// just 8 points per day even though each 24-hour cycle spends 12.
	used := 0.0
	for at := now.Add(-36 * time.Hour); !at.After(now); at = at.Add(time.Hour) {
		h.add(quotaPoint{accountKey(a.account), "weekly", at, a.Current.Reset, used})
		if at.Hour() >= 8 && at.Hour() < 20 {
			used++
		}
	}
	rows := []row{a}
	h.setPoolRates(rows, now)
	p := planCapacity(&h, rows, now)
	if p == nil || p.Mode != "hourly" || p.DemandPerDay != 12 || len(p.Gaps) > 0 {
		t.Fatal("night skewed the daily projection", p)
	}
	for day := 0; day < 7; day++ {
		start := p.Points[24*day].Remaining
		mid := p.Points[24*day+12].Remaining
		if math.Abs(start-(88-float64(day)*12)) > 1e-8 || start-mid <= 6 {
			t.Fatalf("day %d: start %.3f, after busy hours %.3f", day, start, mid)
		}
	}
	if math.Abs(p.Resets[0].Unused-4) > 1e-8 {
		t.Fatal(p.Resets)
	}
}

func TestCapacityProfileUsesPartialHoursAndFillsHoles(t *testing.T) {
	var d demandProfile
	for i := range d.elapsed {
		d.elapsed[i], d.spent[i] = time.Hour, 1
	}
	d.elapsed[1], d.spent[1] = 2*time.Hour, 0
	d.elapsed[2], d.spent[2] = 0, 0
	d.elapsed[3], d.spent[3] = 30*time.Minute, 1
	d.elapsed[4], d.spent[4] = 90*time.Minute, 1.5
	p := &capacityPlan{}
	hourly := d.rates(p)
	if p.Mode != "hourly" || !(hourly[1] < hourly[2] && hourly[2] < hourly[3]) {
		t.Fatalf("expected quiet < missing < busy after a full cycle, got %s %v", p.Mode, hourly)
	}
	var sum float64
	for _, rate := range hourly {
		sum += rate
	}
	if math.Abs(sum-p.DemandPerDay) > 1e-8 {
		t.Fatal("hourly consumption disagrees with reported daily demand")
	}
}

func TestCapacityCoverageCountsFullHoursAcrossBuckets(t *testing.T) {
	var d demandProfile
	start := time.Date(2026, 12, 17, 7, 50, 0, 0, time.UTC)
	for i := 0; i < 288; i++ {
		at := start.Add(time.Duration(i) * 5 * time.Minute)
		d.observe(at, at.Add(5*time.Minute), 1)
	}
	p := &capacityPlan{}
	d.rates(p)
	if p.ObservedHours != 24 || p.Mode != "hourly" {
		t.Fatal("five-minute buckets lost a full day of coverage", p)
	}
}

func TestCapacityKnownEmptyWeekKeepsPeersObservable(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	a := capacityFixture(now, "empty", 100, 1, 24*time.Hour)
	b := capacityFixture(now, "active", 3, 1, 24*time.Hour)
	h := newQuotaHistory()
	for i := 0; i <= 3; i++ {
		at := now.Add(time.Duration(i-3) * time.Hour)
		if i == 0 || i == 3 {
			h.add(quotaPoint{accountKey(a.account), "weekly", at, a.Current.Reset, 100})
		}
		h.add(quotaPoint{accountKey(b.account), "weekly", at, b.Current.Reset, float64(i)})
	}
	p := planCapacity(&h, []row{a, b}, now)
	if p == nil || p.ObservedHours != 3 || p.DemandPerDay != 12 {
		t.Fatal("a confirmed empty account masked usage on its peer", p)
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
			// A gap in the pool must agree with the union of the account
			// bars, including the second allowance after each reset.
			covered := false
			for _, w := range p.Windows {
				left, cutoff := w.Remaining, w.LimitAt
				if !point.At.Before(w.Reset) {
					left, cutoff = w.NextLimit, w.NextLimitAt
				}
				if left > 0 && (cutoff.IsZero() || point.At.Before(cutoff)) {
					covered = true
					break
				}
			}
			if covered != (point.Remaining > 1e-8) {
				t.Fatalf("case %d: account coverage disagrees with pool at %v", i, point)
			}
		}
	}
}
