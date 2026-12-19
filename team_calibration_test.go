package main

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestCalibrateTeamEvidenceAndStaleness(t *testing.T) {
	now := time.Now().UTC()
	var samples []calibrationSample
	for _, w := range []int{20, 5, 20, 5, 20, 5} {
		cost := 100.0
		if w == 5 {
			cost = 35
		}
		samples = append(samples, calibrationSample{weight: w, buckets: 4, points: 45, cost: cost})
	}
	if cal := calibrateTeam(samples[:5], now); cal.Applied || cal.Weight != 5 || cal.TeamWindows != 2 || cal.MaxWindows != 3 {
		t.Fatal(cal)
	}
	h := newQuotaHistory()
	h.team = calibrateTeam(samples, now)
	if cal := h.teamWeights(now); !cal.Applied || cal.Weight != 7 {
		t.Fatal(cal)
	}
	if cal := h.teamWeights(now.Add(3 * time.Hour)); cal.Applied || cal.Weight != 5 {
		t.Fatal(cal)
	}
	samples[1].cost = 10
	samples[3].cost = 150
	if cal := calibrateTeam(samples, now); cal.Applied {
		t.Fatal("unstable window mix used", cal)
	}
}

func TestCalibrateTeamUsesAlignedSQLiteBuckets(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	now := start.Add(time.Hour)
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	var states quotaStateLog
	var points []quotaPoint
	batch := usageBatch{start: start, through: now, seq: 1}
	for j := 0; j < 6; j++ {
		key := fmt.Sprintf("a%d", j)
		plan := quotaPlan{"Max 20x", 20}
		input := int64(10000)
		if j%2 == 1 {
			plan = quotaPlan{"Team", 5}
			input = 3500
		}
		states.put(quotaState{key: key, at: start.UnixNano(), provider: "claude", plan: plan, availability: "available"})
		for i := 0; i <= 3; i++ {
			at := start.Add(time.Duration(5+i*5)*time.Minute - time.Second)
			points = append(points, quotaPoint{key, "five_hour", at, start.Add(5 * time.Hour), float64(15 * i)})
			if i == 0 {
				continue
			}
			batch.deltas = append(batch.deltas, usageDelta{key: usageKey{historyBucket(at), "claude", key, "claude-opus-5-5"}, digest: [32]byte{byte(j*4 + i)}, event: usageEvent{Totals: usageTotals{Success: 1, Input: input}}})
		}
	}
	if err := s.saveSnapshot(points, states.pending, now); err != nil {
		t.Fatal(err)
	}
	if err := s.saveUsage(&batch, now); err != nil {
		t.Fatal(err)
	}
	read := func() teamCalibration {
		t.Helper()
		cal, err := readTeamCalibration(t.Context(), s.db, now)
		if err != nil {
			t.Fatal(err)
		}
		return cal
	}
	if c := read(); !c.Applied || c.Weight != 7 || c.TeamWindows != 3 || c.MaxWindows != 3 {
		t.Fatal(c)
	}
	if _, err := s.db.Exec("UPDATE usage_5m SET model='unknown' WHERE account='a1'"); err != nil {
		t.Fatal(err)
	}
	if c := read(); c.Applied || c.TeamWindows != 2 || c.Weight != 5 {
		t.Fatal(c)
	}
	if _, err := s.db.Exec("UPDATE usage_5m SET cached_tokens=100 WHERE account='a2'"); err != nil {
		t.Fatal(err)
	}
	if c := read(); c.MaxWindows != 2 {
		t.Fatal("unattributed cache tokens were priced", c)
	}
	if _, err := s.db.Exec("UPDATE usage_runs SET dropped=1"); err != nil {
		t.Fatal(err)
	}
	if c := read(); c.Applied || c.TeamWindows+c.MaxWindows != 0 {
		t.Fatal(c)
	}
}
