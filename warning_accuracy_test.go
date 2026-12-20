package main

import (
	"path/filepath"
	"testing"
	"time"
)

func warningFixture() (warningSeries, map[int64]bool) {
	series := warningSeries{}
	coverage := map[int64]bool{}
	for i := int64(1); i <= 240; i++ {
		coverage[i] = true
		series[i] = warningBin{success: true, forecast: true}
	}
	return series, coverage
}

func TestWarningsAcrossIncidents(t *testing.T) {
	s, c := warningFixture()
	blocked := warningBin{rejected: true}
	// Three warnings before one incident. The final update is too late
	// to score and does not erase the earlier actionable estimate.
	s[18] = warningBin{success: true, forecast: true, alert: warningPoint{18 * 300, 29 * 300, 32 * 300}}
	s[28] = warningBin{success: true, forecast: true, alert: warningPoint{28*300 + 10, 30*300 - 44, 32*300 + 14}}
	s[29] = warningBin{success: true, rejected: true, forecast: true, alert: warningPoint{30*300 - 1, 30 * 300, 32 * 300}}
	s[30], s[31] = blocked, blocked
	s[55] = warningBin{success: true, forecast: true, alert: warningPoint{55 * 300, 60*300 + 60, 61*300 + 30}}
	s[60] = blocked
	s[90] = blocked
	s[119] = warningBin{success: true, uncertain: true}
	s[120] = blocked
	s[141] = warningBin{success: true, forecast: true, alert: warningPoint{141 * 300, 142 * 300, 0}}
	s[142] = warningBin{success: true, forecast: true, alert: warningPoint{142 * 300, 143 * 300, 0}}
	s[171] = warningBin{success: true, forecast: true, alert: warningPoint{171 * 300, 172 * 300, 0}}
	delete(s, 173)
	score := s.score("opus", 10, 190, c)
	if score.Incidents != 4 || score.Warned != 2 || score.Missed != 1 || score.Unclear != 1 || score.FalseAlarms != 1 || score.Unverified != 1 {
		t.Fatalf("grouping: %+v", score)
	}
	if score.StartSamples != 2 || score.EndSamples != 2 || *score.Lead != 2550 || *score.FirstError != 180 || *score.StartError != 52 || *score.EndError != 22 {
		t.Fatalf("timing: %+v", score)
	}
}

func TestWarningBoundariesAndMissingEvidence(t *testing.T) {
	s, c := warningFixture()
	s[48] = warningBin{success: true, forecast: true, alert: warningPoint{48 * 300, 50 * 300, 54 * 300}}
	s[50], s[53] = warningBin{rejected: true}, warningBin{rejected: true}
	delete(s, 51)
	delete(s, 52)
	s[60] = warningBin{rejected: true, unknown: true}
	s[61] = warningBin{rejected: true}
	c[61] = false
	score := s.score("opus", 50, 90, c)
	if score.Incidents != 1 || score.Warned != 1 || score.UnknownEnds != 1 || score.StartSamples != 1 || score.EndSamples != 0 || score.EndError != nil {
		t.Fatalf("silence is not a second gap or a recovery: %+v", score)
	}
	if previous := s.score("opus", 25, 50, c); previous.Incidents+previous.FalseAlarms+previous.Unverified != 0 {
		t.Fatalf("double counted: %+v", previous)
	}
	if next := s.score("opus", 51, 90, c); next.Incidents != 0 {
		t.Fatalf("continuation: %+v", next)
	}
}

func TestNoCreditForLateWarningsOrFalseAlarmsForDeferredStarts(t *testing.T) {
	s, c := warningFixture()
	s[49] = warningBin{success: true, rejected: true, forecast: true, alert: warningPoint{50*300 - 10, 50 * 300, 51 * 300}}
	s[50] = warningBin{rejected: true, weekly: true}
	s[80] = warningBin{success: true, forecast: true, alert: warningPoint{80 * 300, 85 * 300, 86 * 300}}
	s[81] = warningBin{success: true, forecast: true, deferred: true}
	score := s.score("opus", 40, 100, c)
	if score.Incidents != 1 || score.WeeklyOnly != 1 || score.Missed != 1 || score.Warned != 0 || score.Unverified != 1 || score.FalseAlarms != 0 {
		t.Fatalf("late or prevented: %+v", score)
	}
}

func TestReadWarningsByModelAndLegacyHistory(t *testing.T) {
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	at := time.Unix(1800000000, 0)
	b := historyBucket(at)
	model := "claude-opus-5-5"
	batch := &usageBatch{seq: 1, start: at.Add(-time.Hour), through: at.Add(30 * time.Minute), routing: map[routingKey]int64{}}
	for i, detail := range []string{"succeeded_after_gate", "pacing_429", "weekly_reserve_429", "succeeded"} {
		batch.routing[routingKey{usageKey{b - 1 + int64(i), "claude", "", model}, "", "request_outcome", detail}] = 2
	}
	batch.routing[routingKey{usageKey{b, "claude", "", "claude-sonnet-5-5"}, "", "request_outcome", "succeeded"}] = 3
	if err := store.saveUsage(batch, batch.through); err != nil {
		t.Fatal(err)
	}
	d := pacingDecision{Quality: "forecast", Action: "reduce", Reason: "risk", GapAt: at.Unix() + 40, gapEnd: at.Unix() + 622, ReduceUntil: at.Unix() + 6000}
	if err := store.savePacing(pacingSnapshot{Observed: at.Unix() - 400, Models: map[string]pacingDecision{model: d}}, nil, at); err != nil {
		t.Fatal(err)
	}
	read := func(model string) []warningScore {
		t.Helper()
		tx, err := store.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var report pacingReport
		if err := report.readWarnings(t.Context(), tx, statisticsQuery{Model: model, Edges: []int64{at.Unix(), at.Unix() + 300}}); err != nil {
			t.Fatal(err)
		}
		return report.Warnings
	}
	if p := read(""); len(p) != 1 || p[0].Warned != 1 || *p[0].StartError != 40 || *p[0].EndError != 22 {
		t.Fatalf("scores: %+v", p)
	}
	if p := read("claude-sonnet-5-5"); len(p) != 0 {
		t.Fatalf("model leak: %+v", p)
	}
	if _, err := store.db.Exec("DROP TABLE pacing_gap_ends"); err != nil {
		t.Fatal(err)
	}
	if p := read(model); len(p) != 1 || p[0].EndError != nil || p[0].StartSamples != 1 {
		t.Fatalf("legacy end inferred from reduction: %+v", p)
	}
}
