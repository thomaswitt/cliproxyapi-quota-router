package main

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPacingDecisionDebouncesAndRecovers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	var trend pacingTrend
	check := func(factor, rate float64, distance time.Duration, want string) pacingDecision {
		t.Helper()
		now = now.Add(pacingPeriod)
		opt := &fiveHourOptions{GapFreeFactor: factor}
		if factor < 1 {
			opt.ReduceUntil = now.Add(3 * time.Hour)
			opt.Gaps = []interruption{{now.Add(distance), opt.ReduceUntil}}
		}
		o := &fiveHourOutlook{At: now, Rate: rate, Options: opt}
		got := trend.decide(now, pacingPool{Known: true}, o)
		if got.Action != want {
			t.Fatalf("want %s, got %+v", want, got)
		}
		return got
	}
	check(.91, 100, time.Hour, "normal")
	check(.8, 100, 91*time.Minute, "normal")
	check(.9, 100, 90*time.Minute, "normal")
	first := check(.7, 100, time.Hour, "reduce")
	if first.Baseline != 100 || *first.GapFreeFactor != .7 {
		t.Fatal(first)
	}
	second := check(.8, 80, time.Hour, "reduce")
	if second.Epoch != first.Epoch || second.Baseline != 100 || math.Abs(second.Baseline**second.GapFreeFactor-64) > 1e-8 {
		t.Fatal(second)
	}
	check(.95, 80, time.Hour, "reduce")
	slower := check(1, 54, 0, "reduce")
	if slower.Rate != 54 || math.Abs(*slower.GapFreeFactor*slower.Baseline-slower.Rate-10) > 1e-8 {
		t.Fatal(slower)
	}
	check(1, 55, 0, "reduce")
	resume := check(1, 55, 0, "recover")
	if d := check(1, 56, 0, "recover"); d.Epoch != resume.Epoch {
		t.Fatal("recovery restarts at each check")
	}
	now = now.Add(16 * time.Minute)
	check(1, 100, 0, "normal")
	check(0, 100, time.Hour, "unknown")
	check(.59, 100, time.Hour, "normal")
	now = now.Add(time.Minute)
	check(.59, 100, time.Hour, "normal")
	check(.56, 100, time.Hour, "reduce")
	if d := trend.decide(now.Add(pacingPeriod), pacingPool{Conflict: true, Known: true}, nil); d.Action != "unknown" {
		t.Fatal(d)
	}
}

func TestFirstPacingGapEndIsLocalHistoryOnly(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	options := &fiveHourOptions{
		GapFreeFactor: .8,
		Gaps: []interruption{
			{now.Add(time.Hour), now.Add(80 * time.Minute)},
			{now.Add(2 * time.Hour), now.Add(3 * time.Hour)},
		},
		ReduceUntil: now.Add(4 * time.Hour),
	}
	d := new(pacingTrend).decide(now, pacingPool{Known: true}, &fiveHourOutlook{At: now, Rate: 90, Options: options})
	if d.GapAt != options.Gaps[0].Start.Unix() || d.gapEnd != options.Gaps[0].End.Unix() || d.ReduceUntil != options.ReduceUntil.Unix() {
		t.Fatal("first gap confused with reduction deadline", d)
	}
	raw, err := json.Marshal(d)
	var wire pacingDecision
	if err != nil || json.Unmarshal(raw, &wire) != nil || wire.GapAt != d.GapAt || wire.ReduceUntil != d.ReduceUntil ||
		strings.Contains(string(raw), "gap_end") || strings.Contains(string(raw), "gapEnd") {
		t.Fatal("changed the coordinator payload", string(raw), err)
	}

	s := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	// Both an existing database and a rolled-back writer use the old shape.
	const legacy = `INSERT INTO pacing_5m VALUES (?,?,?,?,?,1,?,?,?,?,?,?,?)`
	writeLegacy := func(model string) {
		t.Helper()
		if _, err := s.db.Exec(legacy, historyBucket(now), model, d.Action, d.Reason, d.Quality,
			now.Unix(), d.GapAt, d.RetryAt, d.ReduceUntil, d.GapFreeFactor, d.Baseline, d.Rate); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec("DROP TABLE pacing_gap_ends"); err != nil {
		t.Fatal(err)
	}
	writeLegacy("before")
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	writeLegacy("after")
	snapshot := pacingSnapshot{Observed: now.Unix(), Models: map[string]pacingDecision{
		holdModel: d, siblingModel: {Quality: "blocked", Action: "hold", RetryAt: d.ReduceUntil},
	}}
	write := func() {
		t.Helper()
		if err := s.savePacing(snapshot, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	const read = `SELECT coalesce(gap_end,0) FROM pacing_5m LEFT JOIN pacing_gap_ends USING(observed_at,model) WHERE model=?`
	write()
	for _, model := range []string{"before", "after", siblingModel} {
		if usageValue(t, s, read, model) != 0 {
			t.Fatal("invented a gap end", model)
		}
	}
	later := d
	later.gapEnd += 120
	snapshot.Models[holdModel] = later
	write()
	if usageValue(t, s, read, holdModel) != d.gapEnd {
		t.Fatal("duplicate observation replaced first gap")
	}
	snapshot.Observed += 30
	write()
	if usageValue(t, s, read, holdModel) != later.gapEnd || usageValue(t, s, "SELECT count(*) FROM pacing_gap_ends") != 1 {
		t.Fatal("first gap did not follow latest check in the same bucket")
	}
	if err := s.save(nil, now.Add(storeRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, s, "SELECT count(*) FROM pacing_gap_ends") != 0 {
		t.Fatal("expired gap end retained")
	}
}

func TestPacingWriterAndWorkerReports(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := holdRouter(now, "private-name")
	r.config.HistoryEnabled, r.config.HistoryPath, r.config.PacingObserve = true, path, true
	r.config.PacingRetryAfter = false
	r.recordUsage(teamRejection("private-name", now, now.Add(time.Minute)), now)
	writer := newPacingWriter(path)
	defer writer.clear()
	writer.sample(r, s, now)
	raw, err := os.ReadFile(writer.path)
	if err != nil {
		t.Fatal(err)
	}
	var snap pacingSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Observed != now.Unix() || snap.Expires != now.Unix()+90 || snap.Version != 1 || snap.HintsEnabled || snap.MaxRetryAfterSeconds != 0 ||
		snap.Models[holdModel].Action != "hold" || snap.Models[siblingModel].Action != "unknown" || strings.Contains(string(raw), "private-name") {
		t.Fatal(string(raw))
	}
	if fi, err := os.Stat(writer.path); err != nil || !privatePacingFile(fi) {
		t.Fatal("snapshot permissions", fi, err)
	}
	for range 4 {
		r.overview(now)
		writer.sample(r, s, now.Add(time.Second))
	}
	if n := usageValue(t, s, "SELECT sum(checks) FROM pacing_5m"); n != 2 {
		t.Fatal("dashboard or tick double counted", n)
	}
	if len(r.active) != 0 || len(r.sessions) != 0 {
		t.Fatal("observation changed live traffic")
	}
	group := workerGroup{Model: holdModel, Queue: "issues", Mode: "active"}
	w := workerFeedback{Version: 1, workerStatus: workerStatus{workerGroup: group, Observed: now.Unix(), Expires: now.Unix() + 90, Waiting: 2, Open: 3, NextCheck: now.Unix() + 60}}
	b := workerBucket{At: historyBucket(now) * 300, workerGroup: group, workerTotals: workerTotals{Deferred: 22, Started: 20, Completed: 15, QuotaAborted: 1, OtherAborted: 1}}
	for i := 1; i <= 20; i++ {
		b.Waits = append(b.Waits, i)
	}
	feedback := func() {
		w.Buckets = []workerBucket{b}
		raw, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(writer.feedback, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	feedback()
	r.config.PacingRetryAfter, r.config.PacingLongRetryAfter = true, true
	writer.sample(r, s, now.Add(pacingPeriod))
	raw, err = os.ReadFile(writer.path)
	if err != nil || json.Unmarshal(raw, &snap) != nil || !snap.HintsEnabled || snap.MaxRetryAfterSeconds != 18060 {
		t.Fatal("missing long-wait capability", err, string(raw))
	}
	if got := r.pacing.status(now.Add(pacingPeriod)); got == nil || got.Waiting != 2 {
		t.Fatal("lost worker queue", got)
	}
	b.Completed++
	feedback() // same-second update must replace the original bucket
	writer.sample(r, s, now.Add(2*pacingPeriod))
	writer.sample(r, s, now.Add(3*pacingPeriod))
	if r.pacing.status(now.Add(3*pacingPeriod)) != nil {
		t.Fatal("stale worker count")
	}
	check := func(query statisticsQuery, want bool) pacingReport {
		t.Helper()
		query.Edges = []int64{historyBucket(now) * 300, historyBucket(now)*300 + 300}
		raw, _ := json.Marshal(query)
		response, err := r.statistics(raw, now.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		p := response.(statisticsReport).Pacing
		if (len(p.Workers) > 0) != want || (len(p.Checks) > 0) != want {
			t.Fatalf("%+v => %+v", query, p)
		}
		return p
	}
	p := check(statisticsQuery{Model: holdModel}, true)
	if len(p.Workers) != 1 || len(p.Checks) != 1 || p.Checks[0].Hold != 1 || p.Checks[0].Uncertain != 3 {
		t.Fatal(p)
	}
	row := p.Workers[0]
	if row.Delayed != 20 || row.WaitSeconds != 210 || row.Completed != 16 || row.QuotaAborted != 1 || row.OtherAborted != 1 ||
		row.Median == nil || *row.Median != 10.5 || row.P95 == nil || *row.P95 != 19 {
		t.Fatal(row)
	}
	check(statisticsQuery{Provider: "codex"}, false)
	check(statisticsQuery{Account: "no-match"}, false)
	b.Waits = b.Waits[:19]
	feedback()
	writer.sample(r, s, now.Add(4*pacingPeriod))
	if check(statisticsQuery{}, true).Workers[0].P95 != nil {
		t.Fatal("p95 with 19 waits")
	}
	if err := s.save(nil, now.Add(storeRetention+time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(statisticsQuery{}, false)
	r.config.PacingObserve = false
	writer.sample(r, s, now.Add(5*pacingPeriod))
	if _, err := os.Stat(writer.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disabled status still readable")
	}
}

func TestPacingFeedbackValidation(t *testing.T) {
	now := time.Now().Unix()
	file := filepath.Join(t.TempDir(), "workers.json")
	for _, bad := range []string{"{", "{}", strings.Repeat("x", maxFeedbackBytes+1)} {
		if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readWorkerFeedback(file, now); err == nil {
			t.Fatal("accepted invalid feedback")
		}
		if _, err := publishPacing(file, pacingSnapshot{}); err == nil {
			t.Fatal("overwrote unrelated private file")
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Symlink(file, file+"-link"); err != nil {
		t.Fatal(err)
	}
	if _, err := publishPacing(file+"-link", pacingSnapshot{}); err == nil {
		t.Fatal("followed symlink")
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := publishPacing(file, pacingSnapshot{}); err == nil {
		t.Fatal("replaced public file")
	}
}

func TestPacingResumeSkipsEarlierAndMixedWorkerBuckets(t *testing.T) {
	now := time.Now().UTC().Truncate(5 * time.Minute)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := holdRouter(now, "a")
	r.config.HistoryEnabled, r.config.HistoryPath, r.config.PacingObserve = true, path, true
	writer := newPacingWriter(path)
	defer writer.clear()
	group := workerGroup{Model: holdModel, Mode: "observe", Queue: "epic"}
	f := workerFeedback{Version: 1, workerStatus: workerStatus{workerGroup: group, Observed: now.Unix(), Expires: now.Unix() + 90}}
	for i := range 3 {
		f.Buckets = append(f.Buckets, workerBucket{workerGroup: group, At: now.Add(time.Duration(i-2) * 5 * time.Minute).Unix(), workerTotals: workerTotals{Started: i + 1}})
	}
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(writer.feedback, raw, 0600); err != nil {
		t.Fatal(err)
	}
	r.pacing.since = now.Add(-5*time.Minute + time.Millisecond)
	writer.sample(r, s, now)
	if n := usageValue(t, s, "SELECT sum(started) FROM worker_pacing_5m"); n != 3 {
		t.Fatalf("pre-resume totals leaked into history: %d", n)
	}
}
