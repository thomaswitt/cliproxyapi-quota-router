package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestOutageFirstWarningPerEpisode(t *testing.T) {
	const h = 3600
	periods := []poolInterval{
		{h, 6 * h, 2, 1, false}, {6 * h, 9 * h, 2, 1, true},
		{9 * h, 12 * h, 2, 1, false}, {12 * h, 15 * h, 2, 1, true},
		{15 * h, 22 * h, 2, 1, false}, {22 * h, 24 * h, 2, 1, true},
		{24 * h, 52 * h, 2, 1, false},
	}
	forecasts := []outageForecast{
		{h, 8 * h, 9 * h, 2}, {2 * h, 6 * h, 9 * h, 2}, {4 * h, 6 * h, 9 * h, 2},
		{7 * h, 11 * h, 14 * h, 2}, // Inside an outage, not a warning.
		{10 * h, 11 * h, 15 * h, 2},
		{17 * h, 0, 0, 2}, {18 * h, 43 * h, 44 * h, 2}, // No warning within 24h.
		{25 * h, 28 * h, 30 * h, 2}, {26 * h, 28 * h, 30 * h, 2}, // One false alarm.
		{51 * h, 54 * h, 55 * h, 2}, // Still pending.
	}
	s := scoreOutages("claude", periods, forecasts, 0)
	if s.Warned != 2 || s.Missed != 1 || s.Optimistic != 1 || s.Pessimistic != 1 ||
		s.Lead != 3.5*h || s.MAE != 1.5*h || s.FalseAlarms != 1 || len(s.Recent) != 4 {
		t.Fatal(s)
	}
	if s.Recent[0].Start != 0 || s.Recent[1].Warning != 0 || s.Recent[3].Warning != h || !s.Recent[3].Recovered {
		t.Fatal(s.Recent)
	}
}

func TestOutageCensorsMissingEvidenceAndPolicyChanges(t *testing.T) {
	const h = 3600
	for name, periods := range map[string][]poolInterval{
		"missing heartbeat": {{h, 2 * h, 1, 1, false}, {3 * h, 4 * h, 1, 1, true}},
		"policy change":     {{h, 2 * h, 1, 1, false}, {2 * h, 4 * h, 1, 2, true}},
		"incomplete pool":   {{h, 2 * h, 2, 1, false}, {2 * h, 4 * h, 2, 1, true}},
		"no prior forecast": {{h, 26 * h, 1, 1, false}, {26 * h, 27 * h, 1, 1, true}},
	} {
		s := scoreOutages("claude", periods, []outageForecast{{h, 0, 0, 1}}, 0)
		if len(s.Recent) != 0 {
			t.Errorf("%s: %+v", name, s)
		}
	}
}

func TestOutageStatisticsFromTransitionsAndLegacyHistory(t *testing.T) {
	start := time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }
	now := at(240)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	members := []row{capacityFixture(start, "a", 78, 20, 3*time.Hour), capacityFixture(start, "b", 100, 20, 4*time.Hour)}
	members[0].Policy.Limit = ptr(80)
	p, _ := projectPool("claude", members, start)
	p.plan = planCapacity(nil, members, start)
	p.rate, p.empty = p.plan.DemandPerDay/24, p.plan.Gaps[0].Start
	if err := s.savePools([]poolReading{p}, now); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(1,?,?,1,0)", start.UnixNano(), now.UnixNano())
	var states quotaStateLog
	for _, minute := range []int{0, 60, 90, 120, 150, 180} {
		status := "available"
		if minute >= 90 && minute < 180 {
			status = "reserve"
		}
		states.put(quotaState{key: "a", provider: "claude", availability: status, at: at(minute).UnixNano(), limit: sql.NullFloat64{Float64: 80, Valid: true}})
		states.put(quotaState{key: "b", provider: "claude", availability: "weekly", at: at(minute).UnixNano(), weeklyBlock: now.UnixNano()})
	}
	if err := s.saveSnapshot(nil, states.pending, now); err != nil {
		t.Fatal(err)
	}
	read := func(end time.Time, provider string) []outageScore {
		t.Helper()
		query, _ := json.Marshal(statisticsQuery{Edges: []int64{at(60).Unix(), end.Unix()}, Provider: provider})
		result, err := r.statistics(query, now)
		if err != nil {
			t.Fatal(err)
		}
		return result.(statisticsReport).OutageScores
	}
	scores := read(now, "")
	if len(scores) != 1 || scores[0].Warned != 1 || scores[0].MAE != 1800 || scores[0].Lead != 5400 ||
		scores[0].Recent[0] != (outageEvent{start.Unix(), at(60).Unix(), at(180).Unix(), at(90).Unix(), at(180).Unix(), true}) {
		t.Fatal(scores)
	}
	if len(read(now, "codex")) > 0 || read(at(155), "claude")[0].Recent[0].Recovered {
		t.Fatal("wrong provider or reported recovery outside range")
	}

	// Older snapshots can still score starts. Readers never migrate the DB.
	exec("ALTER TABLE pool_forecasts DROP COLUMN gap_end")
	old := read(now, "claude")[0]
	if old.Warned != 1 || old.Recent[0].GapEnd != 0 ||
		usageValue(t, s, "SELECT count(*) FROM pragma_table_info('pool_forecasts') WHERE name='gap_end'") != 0 {
		t.Fatal(old)
	}
	if err := initHistorySchema(s.db); err != nil || read(now, "claude")[0].Warned != 1 {
		t.Fatal("migration lost a warning", err)
	}
	exec("UPDATE quota_states SET availability='five_hour' WHERE account='a' AND availability='reserve'")
	if len(read(now, "claude")[0].Recent) > 0 {
		t.Fatal("five-hour block counted as weekly exhaustion")
	}
	exec("UPDATE quota_states SET availability='reserve' WHERE account='a' AND availability='five_hour'")
	exec("UPDATE usage_runs SET through_ns=?", at(65).UnixNano())
	exec("INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped) VALUES(2,?,?,1,0)", at(68).UnixNano(), now.UnixNano())
	if len(read(now, "claude")[0].Recent) > 0 {
		t.Fatal("scored across a recording pause")
	}
}
