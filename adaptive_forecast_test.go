package main

import (
	"math"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestAdaptiveProjectionUsesOnlyCoveredHoursAcrossUTCWeekend(t *testing.T) {
	start := time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC) // Friday
	p := planCapacity(nil, []row{capacityFixture(start, "a", 0, 20, 72*time.Hour)}, start)
	var profile adaptiveProfile
	profile[0].elapsed[23], profile[0].spent[23] = 2*time.Hour, 6
	profile[1].elapsed[0] = 2 * time.Hour // Observed quiet Saturday.
	candidate := p.adaptiveProjection(profile)
	// First 30 min at 3/h, then one quiet hour, then 4.5 hours of 1/h fallback.
	if candidate.Points[1].Remaining != 98.5 || candidate.Points[2].Remaining != 98 ||
		candidate.Points[6].Remaining != 94 || candidate.Points[24].Remaining != 76 ||
		p.Points[1].Remaining != 99 || adaptiveCoverage(profile, start, start.Add(6*time.Hour)) != .25 {
		t.Fatal("wrong fallback or UTC boundary", candidate.Points)
	}
}

func TestAdaptivePairedScores(t *testing.T) {
	start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	now := start.Add(60 * time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	r.config.HistoryEnabled = false
	for i, origin := range []time.Time{start, start.Add(24 * time.Hour)} {
		group := []row{capacityFixture(origin, "a", 10, 20, 12*time.Hour)}
		p, _ := projectPool("claude", group, origin)
		p.plan, p.rate = planCapacity(nil, group, origin), 1
		if err := s.savePools([]poolReading{p}, now); err != nil {
			t.Fatal(err)
		}
		// Freeze two distinct candidate errors (+1 weekday, -2 weekend).
		if _, err := s.db.Exec("UPDATE adaptive_forecasts SET projected=83,coverage=0.5 WHERE hour=? AND horizon=6", origin.Unix()/3600); err != nil {
			t.Fatal(err)
		}
		// A new writer or an updated hourly snapshot cannot change either prediction.
		p.plan.Points[6].Remaining = 1
		restart := testHistoryStore(t, path)
		if err := restart.savePools([]poolReading{p}, now); err != nil {
			t.Fatal(err)
		}
		for _, h := range []int{6, 12, 24} {
			a := p
			a.at, a.plan = origin.Add(time.Duration(h)*time.Hour), nil
			a.remaining = 84 - 3*float64(i)
			switch h {
			case 6:
				a.at = a.at.Add(5 * time.Minute)
			case 12:
				// Exactly at reset. Neither method should score this.
			case 24:
				if i == 0 {
					continue // The next origin has the same account. Disqualify via mix.
				}
				a.at = a.at.Add(301 * time.Second)
			}
			if err := s.savePools([]poolReading{a}, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Change the second day's mix, keeping same-day pairs intact.
	if _, err := s.db.Exec("UPDATE pool_forecasts SET mix=X'12' WHERE hour>=?", start.Unix()/3600+24); err != nil {
		t.Fatal(err)
	}
	read := func() []adaptiveScore {
		t.Helper()
		value, err := r.statistics(statisticsRequest(start.Unix(), now.Unix()), now)
		if err != nil {
			t.Fatal(err)
		}
		return value.(statisticsReport).AdaptiveScores
	}
	got := read()
	if len(got) != 3 || got[0].Hours != 6 || got[0].Period != "all" || got[0].Samples != 2 ||
		got[0].BaselineMAE != 1.5 || got[0].BaselineBias != -1.5 || got[0].CandidateMAE != 1.5 ||
		got[0].CandidateBias != -.5 || got[0].Coverage != .5 || got[0].FirstAt != start.Unix() ||
		got[1].Period != "weekday" || got[1].CandidateBias != 1 || got[2].Period != "weekend" || got[2].CandidateBias != -2 {
		t.Fatal(got)
	}
	if _, err := s.db.Exec("DELETE FROM adaptive_forecasts WHERE horizon=6 AND hour=?", start.Unix()/3600); err != nil {
		t.Fatal(err)
	}
	// Missing pairs drop from both denominators, even when baseline scores exist.
	if fewer := read(); len(fewer) != 2 || fewer[0].Samples != 1 || fewer[0].BaselineMAE != 3 || !reflect.DeepEqual(fewer[1], got[2]) {
		t.Fatal(fewer)
	}
	if err := s.savePools(nil, now.Add(storeRetention+time.Hour)); err != nil || usageValue(t, s, "SELECT count(*) FROM adaptive_forecasts") != 0 {
		t.Fatal("adaptive retention", err)
	}
	if _, err := s.db.Exec("DROP TABLE adaptive_forecasts"); err != nil {
		t.Fatal(err)
	}
	if len(read()) != 0 || usageValue(t, s, "SELECT count(*) FROM sqlite_schema WHERE name='adaptive_forecasts'") != 0 {
		t.Fatal("read-only legacy database changed")
	}
}

func TestAdaptiveFallbackStoredAtOrigin(t *testing.T) {
	start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	group := []row{capacityFixture(start, "a", 10, 20, 12*time.Hour)}
	p, _ := projectPool("claude", group, start)
	p.plan, p.rate = planCapacity(nil, group, start), 1
	if err := s.savePools([]poolReading{p}, start); err != nil {
		t.Fatal(err)
	}
	if rows := usageValue(t, s, `SELECT count(*) FROM adaptive_forecasts a JOIN capacity_forecasts c USING(hour,provider,horizon)
	   WHERE a.projected IS c.projected AND a.coverage=0`); rows != 3 {
		t.Fatal("fallback must preserve all three baseline predictions including the reset exclusion", rows)
	}
	r := testUsageRouter(path, start)
	value, err := r.statistics(statisticsRequest(start.Unix(), start.Add(time.Hour).Unix()), start)
	if err != nil {
		t.Fatal(err)
	}
	if c := value.(statisticsReport).PoolHistory[0].AdaptiveCoverage; c == nil || math.Abs(*c) > 0 {
		t.Fatal("missing fallback coverage")
	}
}
