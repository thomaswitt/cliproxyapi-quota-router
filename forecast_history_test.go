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
func TestCapacityScoresBeyondResetsAndLegacyReadOnlyHistory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	start := now.Add(-13 * time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	members := []row{capacityFixture(start, "A", 90, 1, 2*time.Hour), capacityFixture(start, "B", 90, 1, 6*time.Hour)}
	p, _ := projectPool("claude", members, start)
	p.plan = planCapacity(nil, members, start)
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
	if !ok || p.remaining != 64 || p.rate != 1 || !p.empty.IsZero() {
		t.Fatalf("weighted reserve %+v", p)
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
