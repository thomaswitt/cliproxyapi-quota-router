package main

import (
	"math"
	"testing"
	"time"
)

func TestShortPaceHandoffAcrossPlans(t *testing.T) {
	now := time.Date(2026, 12, 19, 17, 52, 0, 0, time.UTC)
	a, b := shortAccount(now, "team", 100, 0, time.Hour), shortAccount(now, "max", 2, 0, time.Hour)
	a.Plan = quotaPlan{"Team", 5}
	h := newQuotaHistory()
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	for _, v := range []struct {
		m    int
		used float64
	}{{-22, 60}, {-17, 70}, {-12, 80}, {-7, 90}, {-2, 100}} {
		h.add(quotaPoint{a.Forecast.PoolKey, "five_hour", at(v.m), a.FiveHour.Reset, v.used})
	}
	h.add(quotaPoint{b.Forecast.PoolKey, "five_hour", now, b.FiveHour.Reset, 2})
	rows := []row{a, b}
	h.setFiveHourRates(rows, now)
	check := func(expected float64) {
		t.Helper()
		for _, v := range rows {
			if math.Abs(v.Forecast.FiveHourPoolRate-expected) > 1e-8 {
				t.Fatalf("expected %.2f got %.2f", expected, v.Forecast.FiveHourPoolRate)
			}
		}
	}
	check(24) // 120 points/h on Team, one fifth of this pool
	f := shortForecast(t, now, rows...)
	if math.Abs(f.ShortTerm.Rate-24) > 1e-9 {
		t.Fatal("the consumed account's rate disappeared after transfer", f.ShortTerm)
	}
	h.team = teamCalibration{Applied: true, Weight: 8, At: at(-1)}
	h.setFiveHourRates(rows, now)
	check(120.0 * 8 / 28)
	if rows[0].Plan.Weight != 5 || rows[1].Forecast.FiveHourTeamWeight != 8 {
		t.Fatal("short calibration leaked into weekly capacity")
	}
	h.setFiveHourRates(rows, at(15))
	check(-1)
}

func TestShortPaceIntervalsAndProviderIsolation(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	span := func(a, b int, r float64) shortSpan { return shortSpan{at(a), at(b), r} }
	for _, tc := range []struct {
		name  string
		spans []shortSpan
		want  float64
	}{
		{"parallel", []shortSpan{span(-15, 0, 30), span(-15, -10, 20), span(-10, 0, 20)}, 50},
		{"handoff", []shortSpan{span(-15, -5, 30), span(-5, 0, 30)}, 30},
		{"isolated runs", []shortSpan{span(-37, -28, 90), span(-10, 0, 30)}, 30},
		{"insufficient union", []shortSpan{span(-9, 0, 5), span(-8, 0, 5)}, -1},
		{"change in demand", []shortSpan{span(-60, -30, 30), span(-30, 0, 60)}, 50},
	} {
		if n := shortPoolPace(tc.spans, now, 1); math.Abs(n-tc.want) > 1e-8 {
			t.Errorf("%s %.3f != %.3f", tc.name, n, tc.want)
		}
	}
	rows := []row{shortAccount(now, "a", 5, 0, time.Hour), shortAccount(now, "b", 5, 0, time.Hour)}
	rows[1].Provider = "codex"
	h := newQuotaHistory()
	key := rows[0].Forecast.PoolKey
	for i, n := range []float64{90, 95, 100} {
		h.add(quotaPoint{key, "five_hour", at(-15 + i*5), at(-4), n})
	}
	h.add(quotaPoint{key, "five_hour", at(-3), at(296), 1})
	h.add(quotaPoint{key, "five_hour", now, at(296), 4})
	h.setFiveHourRates(rows, now)
	if math.Abs(rows[0].Forecast.FiveHourPoolRate-60) > 1e-9 || rows[1].Forecast.FiveHourPoolRate > 0 {
		t.Fatal("reset crossed, history lost or pool mixed", rows)
	}
}

func TestShortPaceExcludesUnobservedIntervals(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	rows := []row{shortAccount(now, "a", 5, 0, time.Hour)}
	h := newQuotaHistory()
	for i, used := range []float64{0, 30, 10, 20} {
		h.add(quotaPoint{rows[0].Forecast.PoolKey, "five_hour", now.Add(time.Duration(-25+i*10) * time.Minute), now.Add(time.Hour), used})
	}
	h.setFiveHourRates(rows, now)
	if rows[0].Forecast.FiveHourPoolRate >= 0 {
		t.Fatal("stale, decreasing or future sample counted")
	}
}

func TestShortPaceCorrectionMatchesStoredBuckets(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	rows := []row{shortAccount(now, "a", 11, 0, time.Hour)}
	for _, live := range []bool{false, true} {
		h := newQuotaHistory()
		key := rows[0].Forecast.PoolKey
		for i, used := range []float64{10, 11, 10, 11} {
			p := quotaPoint{key, "five_hour", now.Add(time.Duration(i-3) * 5 * time.Minute), now.Add(time.Hour), used}
			if live && i == 2 {
				h.add(quotaPoint{key, "five_hour", p.At.Add(-time.Second), p.Reset, 11})
			}
			h.add(p)
		}
		h.setFiveHourRates(rows, now)
		// Net one point in 15 minutes, charged to the most recent interval.
		want := 12 * (1 - math.Exp2(-5.0/30)) / (1 - math.Exp2(-15.0/30))
		if got := rows[0].Forecast.FiveHourPoolRate; math.Abs(got-want) > 1e-8 || len(h.series[seriesKey{key, "five_hour"}]) != 4 {
			t.Fatalf("live=%t, rate %.3f, expected %.3f", live, got, want)
		}
	}
}

func TestUnweightedFiveHourOutlookKeepsIndividualLimits(t *testing.T) {
	now := time.Now().UTC()
	rows := []row{shortAccount(now, "a", 90, 20, time.Hour), shortAccount(now, "b", 90, 20, time.Hour)}
	for i := range rows {
		rows[i].Provider = "codex"
		rows[i].Plan = quotaPlan{}
		rows[i].Forecast.FiveHour.LimitAt = now.Add(30 * time.Minute)
	}
	h := newQuotaHistory()
	h.setFiveHourRates(rows, now)
	outlook := shortTermOutlook(rows, now, nil)
	if len(outlook.Gaps) != 1 || !outlook.Gaps[0].Start.Equal(now.Add(30*time.Minute)) || outlook.Unknown != 0 {
		t.Fatal(outlook)
	}
}
