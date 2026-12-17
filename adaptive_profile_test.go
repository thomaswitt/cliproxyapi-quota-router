package main

import (
	"path/filepath"
	"testing"
	"time"
)

func trainProfile(t *testing.T, s *historyStore, p poolReading) adaptiveProfile {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got, err := learnAdaptive(tx, p)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestLearnAdaptiveUTCIntervals(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) // Monday
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	group := []row{capacityFixture(at, "a", 0, 20, week)}
	p := poolReading{at: at, plan: planCapacity(nil, group, at), provider: "claude"}
	key := accountKey(group[0].account)
	var states quotaStateLog
	var points []quotaPoint
	for i, d := range []struct {
		days int
		used float64
	}{
		{-35, 40},          // Older than 28 days.
		{-21, 4}, {-14, 2}, // Two distinct weekday samples, both older than a week.
		{-2, 0},          // One quiet weekend hour is insufficient.
		{0, 40}, {7, 40}, // At or beyond forecast origin.
	} {
		start := at.AddDate(0, 0, d.days)
		reset := start.Add(week)
		for j, used := range []float64{0, d.used, d.used} {
			a := start.Add(time.Duration(j) * time.Hour)
			points = append(points, quotaPoint{key, "weekly", a, reset, used})
			states.put(quotaState{key: key, provider: "claude", at: a.UnixNano(), availability: "available", plan: group[0].Plan})
		}
		if _, err := s.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(?,?,?,1,0)", i, start.UnixNano(), start.Add(2*time.Hour).UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.saveSnapshot(points, states.pending, at.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got := trainProfile(t, s, p)
	if rate, ok := got.rate(at.In(time.FixedZone("local", 3600*6))); !ok || rate != 3 {
		t.Fatal(rate, ok, got)
	}
	if rate, ok := got.rate(at.Add(time.Hour)); !ok || rate != 0 {
		t.Fatal("measured quiet hour lost", got)
	}
	if _, ok := got.rate(at.Add(-24 * time.Hour)); ok || got[1].elapsed[12] != time.Hour {
		t.Fatal("sparse weekend coverage", got)
	}
	if again := trainProfile(t, testHistoryStore(t, path), p); again != got {
		t.Fatal("cold training changed", again)
	}
}

func TestLearnAdaptivePolicyAndGaps(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	now := at.Add(2 * time.Hour)
	group := []row{capacityFixture(now, "a", 82, 20, week)}
	p := poolReading{at: now, plan: planCapacity(nil, group, now), provider: "claude"}
	key := accountKey(group[0].account)
	reset := at.Add(week)
	points := []quotaPoint{{key, "weekly", at, reset, 80}, {key, "weekly", at.Add(time.Hour), reset, 90}}
	for _, tt := range []struct {
		name    string
		change  string
		covered time.Duration
	}{
		{"release at half past", "", 30 * time.Minute},
		{"unknown reserve", "DELETE FROM quota_states WHERE availability='reserve'", 0},
		{"never released", "UPDATE quota_states SET override_until_ns=0", 0},
		{"other reset", "UPDATE quota_states SET override_until_ns=override_until_ns+5000000000", 0},
		{"logging pause", "UPDATE usage_runs SET through_ns=started_ns+2700000000000", 0},
		{"disabled", "UPDATE quota_states SET disabled=1 WHERE availability='available'", 0},
		{"unknown state", "UPDATE quota_states SET availability='unknown' WHERE availability='available'", 0},
		{"missing state", "DELETE FROM quota_states", 0},
		{"exhausted", "UPDATE quota_history SET used=100", 0},
		{"reset", "UPDATE quota_history SET reset_ns=reset_ns+604800000000000 WHERE used=90", 0},
		{"missing reading", "DELETE FROM quota_history WHERE used=90", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
			var states quotaStateLog
			st := quotaState{key: key, provider: "claude", at: at.UnixNano(), plan: group[0].Plan, availability: "reserve"}
			st.limit.Valid, st.limit.Float64 = true, 80
			states.put(st)
			st.at, st.override, st.availability = at.Add(30*time.Minute).UnixNano(), reset.UnixNano(), "available"
			states.put(st)
			if err := s.saveSnapshot(points, states.pending, now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(1,?,?,1,0)", at.UnixNano(), now.UnixNano()); err != nil {
				t.Fatal(err)
			}
			if tt.change != "" {
				if _, err := s.db.Exec(tt.change); err != nil {
					t.Fatal(err)
				}
			}
			got := trainProfile(t, s, p)
			if got[0].elapsed[12] != tt.covered || got[0].spent[12] != tt.covered.Hours()*20 {
				t.Fatal(got)
			}
		})
	}
}

func TestAdaptiveMidnightBoundary(t *testing.T) {
	var a adaptiveProfile
	start := time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC)
	a.observe(start, start.Add(time.Hour), 2)
	if a[0].spent[23] != 1 || a[1].spent[0] != 1 {
		t.Fatal(a)
	}
}

func TestLearnAdaptiveWeightedPool(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	now := at.Add(3 * time.Hour)
	group := []row{capacityFixture(now, "a", 30, 20, week), capacityFixture(now, "b", 30, 5, week)}
	p := poolReading{at: now, plan: planCapacity(nil, group, now), provider: "claude"}
	key, other := accountKey(group[0].account), accountKey(group[1].account)
	var states quotaStateLog
	states.put(quotaState{key: key, provider: "claude", at: at.UnixNano(), plan: group[0].Plan, availability: "weekly"})
	states.put(quotaState{key: other, provider: "claude", at: at.UnixNano(), plan: group[1].Plan, availability: "available"})
	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	points := []quotaPoint{
		{key, "weekly", at, at.Add(2 * time.Hour), 100},
		{other, "weekly", at, at.Add(week), 10},
		{other, "weekly", at.Add(time.Hour), at.Add(week), 20},
	}
	if err := s.saveSnapshot(points, states.pending, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(1,?,?,1,0)", at.UnixNano(), now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	got := trainProfile(t, s, p)
	if got[0].elapsed[12] != time.Hour || got[0].spent[12] != 2 || usageValue(t, s, "SELECT count(*) FROM quota_history") != 3 {
		t.Fatal("terminal 100% reading must preserve weighted demand on other accounts", got)
	}
	for _, change := range []string{
		"UPDATE quota_states SET weight=1 WHERE weight=20",
		"UPDATE quota_states SET weight=20 WHERE weight=1; DELETE FROM quota_history WHERE used=100",
	} {
		if _, err := s.db.Exec(change); err != nil {
			t.Fatal(err)
		}
		if got := trainProfile(t, s, p); got != (adaptiveProfile{}) {
			t.Fatal("changed tier or missing member treated as measured", got)
		}
	}
}

// A deliberately dense history with a status and a balance every five
// minutes for six accounts. Production normally records hourly heartbeats.
func BenchmarkLearnAdaptive28Days(b *testing.B) {
	s, err := openHistory(filepath.Join(b.TempDir(), "history.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.close()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	start := now.Add(-4 * week)
	var group []row
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		group = append(group, capacityFixture(now, id, 40, 20, week))
	}
	p := poolReading{at: now, plan: planCapacity(nil, group, now), provider: "claude"}
	if _, err := s.db.Exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(1,?,?,1,0)", start.UnixNano(), now.UnixNano()); err != nil {
		b.Fatal(err)
	}
	for _, m := range p.plan.members {
		states := make(map[stateKey]quotaState)
		var points []quotaPoint
		for at := start; at.Before(now); at = at.Add(5 * time.Minute) {
			elapsed := at.Sub(start) % week
			points = append(points, quotaPoint{m.key, "weekly", at, at.Add(week - elapsed), 80 * float64(elapsed) / float64(week)})
			states[stateKey{m.key, at.UnixNano()}] = quotaState{key: m.key, provider: "claude", at: at.UnixNano(), plan: group[0].Plan, availability: "available"}
		}
		if err := s.saveSnapshot(points, states, now); err != nil {
			b.Fatal(err)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Rollback()
	for b.Loop() {
		a, err := learnAdaptive(tx, p)
		if err != nil {
			b.Fatal(err)
		}
		if rate, ok := a.rate(now); !ok || rate <= 0 {
			b.Fatal(rate, ok)
		}
	}
}
