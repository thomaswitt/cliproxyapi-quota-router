package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHourlyPoolHistoryAndAccuracy(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	r.inventoryReady = true
	a := r.inventory["example.json"]
	start := now.Add(-25 * time.Hour)
	p := quotaPlan{"Max 20x", 20}
	r.readings[a.ID] = observation{Plan: p, Current: &sample{Used: 40, At: start, Reset: now.Add(week)}}
	for i := 2; i >= 0; i-- {
		r.trends.add(quotaPoint{accountKey(a), "weekly", start.Add(-time.Duration(i) * 30 * time.Minute), now.Add(week), float64(40 - i)})
	}
	samples := r.poolReadings(start)
	if len(samples) != 1 || samples[0].rate != 2 || samples[0].remaining != 60 || !samples[0].empty.Equal(start.Add(30*time.Hour)) {
		t.Fatalf("bad base forecast %+v", samples)
	}
	for _, step := range []int{0, 6, 12, 24} {
		actual := samples[0]
		actual.at = start.Add(time.Duration(step) * time.Hour)
		if step > 0 {
			actual.remaining -= float64(step)*2 - 1
			actual.rate = 1
		}
		if step == 12 {
			actual.mix = [32]byte{3}
		}
		if step == 24 {
			actual.at = actual.at.Add(10 * time.Minute)
		}
		if err := s.savePools([]poolReading{actual}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.savePools(samples, now); err != nil {
		t.Fatal(err)
	}
	out, err := r.statistics(statisticsRequest(start.Unix(), now.Unix()), now)
	if err != nil {
		t.Fatal(err)
	}
	report := out.(statisticsReport)
	if len(report.PoolHistory) != 1 || len(report.ForecastScores) != 1 || report.ForecastScores[0] != (forecastScore{"claude", "average", 6, 1, 1, 1}) {
		t.Fatalf("wrong scores %+v", report)
	}
	r.readings[a.ID] = observation{Plan: quotaPlan{"Pro", 1}, Current: &sample{Used: 40, At: start, Reset: now.Add(week)}}
	if samples[0].mix == r.poolReadings(start)[0].mix {
		t.Fatal("plan change was ignored")
	}
	if err := s.savePools(nil, now.Add(storeRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, s, "SELECT count(*) FROM pool_forecasts") != 0 {
		t.Fatal("history did not expire")
	}
}

func TestPoolHistoryUsesOnlySharedCapacityPlan(t *testing.T) {
	start := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	now := start.Add(7 * time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	r.inventoryReady = true
	a := r.inventory["example.json"]
	b := account{ID: "other", Provider: a.Provider}
	r.inventory[b.ID] = b
	reset := start.Add(72 * time.Hour)
	for _, m := range r.inventory {
		used := 70.0
		for at := start.Add(-48 * time.Hour); !at.After(start); at = at.Add(time.Hour) {
			r.trends.add(quotaPoint{accountKey(m), "weekly", at, reset, used})
			if at.Hour() >= 8 && at.Hour() < 20 {
				used++
			}
		}
		r.readings[m.ID] = observation{Plan: quotaPlan{Weight: 20}, Current: &sample{Used: used, At: start, Reset: reset}}
	}
	plan := r.overview(start).(map[string]any)["capacity"].(map[string]*capacityPlan)["claude"]
	readings := r.poolReadings(start)
	if plan == nil || plan.Mode != "hourly" || len(plan.Gaps) == 0 || len(readings) != 1 ||
		!readings[0].empty.Equal(plan.Gaps[0].Start) || readings[0].empty.Equal(start.Add(12*time.Hour)) {
		t.Fatal("snapshot must match the dashboard's daily profile", readings)
	}
	if err := s.savePools(readings, now); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, s, "SELECT empty_at FROM pool_forecasts") != plan.Gaps[0].Start.Unix() {
		t.Fatal("persisted depletion differs from the dashboard")
	}

	// Both balances are known but only one account has measured intervals.
	// The observation can score the earlier prediction without creating one.
	at := start.Add(6 * time.Hour)
	delete(r.trends.series, seriesKey{accountKey(b), "weekly"})
	for _, m := range r.inventory {
		r.readings[m.ID] = observation{Plan: quotaPlan{Weight: 20}, Current: &sample{Used: 96, At: at, Reset: reset}}
	}
	r.enqueueUsage(a, "opus", "id", at, at, usageEvent{Totals: usageTotals{Success: 1}})
	if err := s.saveUsage(r.trends.usage.nextBatch(now, false), now); err != nil {
		t.Fatal(err)
	}
	readings = r.poolReadings(at)
	if len(readings) != 1 || readings[0].plan != nil || readings[0].remaining != 4 || readings[0].rate != 0 || !readings[0].empty.IsZero() {
		t.Fatal("missing shared observations must not produce a linear estimate", readings)
	}
	if err := s.savePools(readings, now); err != nil {
		t.Fatal(err)
	}
	out, err := r.statistics(statisticsRequest(start.Unix(), now.Unix()), now)
	if err != nil {
		t.Fatal(err)
	}
	report := out.(statisticsReport)
	if len(report.PoolHistory) != 1 || report.PoolHistory[0].At != at.Unix() || report.PoolHistory[0].Empty != 0 ||
		len(report.ForecastScores) != 1 || report.ForecastScores[0].Hours != 6 || report.ForecastScores[0].Mode != "hourly" {
		t.Fatal(report.PoolHistory, report.ForecastScores)
	}
}

func TestCapacityScoresBeyondResetsAndLegacyReadOnlyHistory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	start := now.Add(-13 * time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	members := []row{capacityFixture(start, "A", 90, 1, 2*time.Hour), capacityFixture(start, "B", 90, 1, 6*time.Hour)}
	p, _ := projectPool("claude", members, start)
	p.plan = planCapacity(nil, members, start)
	p.rate = p.plan.DemandPerDay / 24
	p.plan.Mode = "hourly"
	// 10 points at first, 8 before the first reset, 55 after the first renewal.
	if p.plan.Points[12].Remaining != 94 || p.plan.Resets[0].Remaining != 55 {
		t.Fatal(p.plan.Points[12], p.plan.Resets)
	}
	if err := s.savePools([]poolReading{p}, now); err != nil {
		t.Fatal(err)
	}
	// Replaying a different estimate within the hour cannot revise a prediction.
	p.plan.Points[12].Remaining = 42
	if err := s.savePools([]poolReading{p}, now); err != nil {
		t.Fatal(err)
	}
	for _, step := range []int{6, 12} {
		a := p
		a.plan = nil
		a.at = start.Add(time.Duration(step) * time.Hour)
		a.remaining = 91
		if err := s.savePools([]poolReading{a}, now); err != nil {
			t.Fatal(err)
		}
	}
	read := func() statisticsReport {
		t.Helper()
		out, err := r.statistics(statisticsRequest(start.Unix(), now.Unix()), now)
		if err != nil {
			t.Fatal(err)
		}
		return out.(statisticsReport)
	}
	report := read()
	if len(report.ForecastScores) != 1 || report.ForecastScores[0] != (forecastScore{"claude", "hourly", 12, 1, 3, -3}) {
		t.Fatal(report.ForecastScores)
	}
	if _, err := s.db.Exec("DROP TABLE capacity_forecasts"); err != nil {
		t.Fatal(err)
	}
	if len(read().ForecastScores) != 0 {
		t.Fatal("linear comparison across a reset")
	}
	if _, err := s.db.Exec("UPDATE pool_forecasts SET next_reset=? WHERE at=?", now.Add(week).Unix(), start.Unix()); err != nil {
		t.Fatal(err)
	}
	if scores := read().ForecastScores; len(scores) != 2 || scores[0].Mode != "linear" {
		t.Fatal(scores)
	}
}

func TestPoolProjectionWeightsAndStaleAccounts(t *testing.T) {
	now := time.Now()
	m := row{account: account{ID: "first", Provider: "claude"}, observation: observation{Current: &sample{At: now, Used: 20, Reset: now.Add(time.Hour)}, Plan: quotaPlan{"Max 20x", 20}}, Policy: rule{Limit: ptr(80)}, Forecast: accountForecast{PoolRate: 1}}
	n := m
	n.ID = "second"
	n.Plan = quotaPlan{"Max 5x", 5}
	n.Override = true
	p, ok := projectPool("claude", []row{m, n}, now)
	if !ok || p.remaining != 64 || p.rate != 0 || !p.empty.IsZero() {
		t.Fatalf("weighted reserve %+v", p)
	}
	n.Priority++
	if changed, ok := projectPool("claude", []row{m, n}, now); !ok || changed.mix == p.mix {
		t.Fatal("priority change was ignored")
	}
	n.Plan = quotaPlan{}
	if _, ok := projectPool("claude", []row{m, n}, now); ok {
		t.Fatal("unknown weight")
	}
	if _, ok := projectPool("claude", []row{m}, now.Add(2*time.Hour)); ok {
		t.Fatal("old balance")
	}
}
func TestHistoryPauseDoesNotPersistPausedQuota(t *testing.T) {
	now := time.Now().UTC()
	r := testUsageRouter(filepath.Join(t.TempDir(), "history.db"), now)
	r.inventoryReady = true
	a := r.inventory["example.json"]
	r.trends.resumedAt = now
	old := now.Add(-time.Minute)
	r.readings[a.ID] = observation{LastCheckSuccess: old, LastCheckError: old, LastCheckErrorClass: "rate_limited", Current: &sample{Used: 100, At: old, Reset: now.Add(week)}, NextAutoRefresh: now.Add(time.Hour)}
	r.noteInventoryStates(now)
	s := r.trends.states.latest[accountKey(a)]
	if s.failure != 0 || s.success != 0 || s.weeklyBlock != 0 || s.next != 0 || s.availability != "unknown" || len(r.poolReadings(now)) > 0 {
		t.Fatal("leaked paused data", s)
	}
	if r.readings[a.ID].Current == nil {
		t.Fatal("cleared live data")
	}
}
func TestSavedExhaustionSurvivesWithoutUnlocking(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	a := r.inventory["example.json"]
	w := &sample{At: now, Used: 100, Reset: now.Add(time.Hour)}
	r.noteQuotaState(a, observation{Current: w, FiveHour: measuredSession(w)}, now)
	if err := s.saveSnapshot(nil, r.trends.states.pending, now); err != nil {
		t.Fatal(err)
	}
	r.trends.states.startup = loadQuotaStates(path, now)
	r.recoverQuotaState(a, now)
	rr := r.forecastRowLocked(a, now)
	if rr.Current != nil || rr.FiveHour == nil || !rr.FiveHour.Rejected || rr.canStart(now) {
		t.Fatal(rr)
	}
	rr.FiveHour = nil
	if rr.canStart(now) || !rr.canStart(w.Reset) {
		t.Fatal("wrong weekly expiration")
	}
}
