package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanEquivalentCompleteBucketsAndAllModels(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, start)
	a := r.inventory["example.json"]
	key := accountKey(a)
	var states quotaStateLog
	states.put(quotaState{key: key, at: start.UnixNano(), provider: "claude", plan: quotaPlan{"Max 20x", 20}, availability: "available"})
	reset := at(22)
	if err := s.saveSnapshot([]quotaPoint{
		{key, "weekly", at(0), reset, 75},
		{key, "weekly", at(21), reset, 95},
		{key, "weekly", at(23), reset.Add(week), 1},
		{key, "weekly", at(47), reset.Add(week - time.Second), 41},
	}, states.pending, at(60)); err != nil {
		t.Fatal(err)
	}
	batch := usageBatch{start: start, through: at(60), seq: 1}
	add := func(m int, model string, totals usageTotals) {
		batch.deltas = append(batch.deltas, usageDelta{key: usageKey{historyBucket(at(m)), "claude", key, model},
			digest: [32]byte{byte(m + 1)}, event: usageEvent{Totals: totals}})
	}
	const opus, sonnet = "claude-opus-5-5", "claude-sonnet-5-5"
	add(0, opus, usageTotals{Success: 1, Input: 1})
	add(21, opus, usageTotals{Success: 1, Input: 12345}) // reset bisects the bucket
	add(25, opus, usageTotals{Success: 1, Input: 40})
	add(30, opus, usageTotals{Success: 1, CacheCreation1h: 50})
	add(35, sonnet, usageTotals{Failed: 1, Output: 20})
	add(46, opus, usageTotals{Success: 1, Input: 12345}) // incomplete last bucket
	if err := s.saveUsage(&batch, at(60)); err != nil {
		t.Fatal(err)
	}
	read := func(from int, provider, name string) statisticsReport {
		t.Helper()
		body, _ := json.Marshal(statisticsQuery{Edges: []int64{at(from).Unix(), at(60).Unix()}, Provider: provider, Account: name, Model: opus})
		v, err := r.statistics(body, at(60))
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport)
	}
	report := read(0, "claude", a.Email)
	got := report.PlanEquivalents
	if len(report.Usage) != 1 || len(got) != 2 || got[0].DeltaPoints != 20 || got[0].Usage[0]["input_tokens"] != int64(1) ||
		got[1].Account != a.Email || got[1].Provider != "claude" || got[1].Plan != "Max 20x" || got[1].Weight != 20 ||
		got[1].DeltaPoints != 40 || len(got[1].Usage) != 2 || got[1].Usage[0]["input_tokens"] != int64(40) ||
		got[1].Usage[0]["extra_write_tokens"] != int64(50) || got[1].Usage[1]["model"] != sonnet ||
		got[1].Usage[1]["output_tokens"] != int64(20) || got[1].Usage[1]["failed"] != int64(1) {
		t.Fatal(got)
	}
	late := read(50, "claude", a.Email)
	if len(late.Usage) != 0 || len(late.PlanEquivalents) != 2 {
		t.Fatal("only plan value should retain the earlier samples", late)
	}
	if len(read(0, "codex", "").PlanEquivalents) != 0 ||
		len(read(0, "", "missing").PlanEquivalents) != 0 {
		t.Fatal("ignored provider or account filter")
	}
	delete(r.inventory, a.ID)
	archived := read(50, "", "").PlanEquivalents
	data, _ := json.Marshal(archived)
	if len(archived) != 2 || !strings.HasPrefix(archived[0].Account, "Archived") || strings.Contains(string(data), key) {
		t.Fatal(string(data))
	}
	name := archived[0].Account
	if filtered := read(50, "claude", name); filtered.Accounts[name] != "claude" || len(filtered.PlanEquivalents) != 2 {
		t.Fatal("archived account outside selected dates cannot be filtered", filtered)
	}
	// A different account exceeds the per-report model limit outside the
	// selected dates. Filtering the archived account must skip that aggregation.
	states.put(quotaState{key: "other", at: start.UnixNano(), provider: "claude", plan: quotaPlan{"Max 20x", 20}, availability: "available"})
	if err := s.saveSnapshot([]quotaPoint{
		{"other", "weekly", at(0), reset, 75},
		{"other", "weekly", at(21), reset, 95},
	}, states.pending, at(60)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO usage_5m SELECT (SELECT min(bucket) FROM usage_5m),'claude','other','model-'||i,
			1,0,0,0,100` + strings.Repeat(",0", len(usageColumns)-5) + ` FROM n`); err != nil {
		t.Fatal(err)
	}
	if got := read(50, "claude", name).PlanEquivalents; len(got) != 2 || got[0].Account != name {
		t.Fatal("unrelated usage affected the selected account")
	}
}

func TestPlanEquivalentRollingWindow(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, start)
	key := accountKey(r.inventory["example.json"])
	var states quotaStateLog
	states.put(quotaState{key: key, at: start.UnixNano(), provider: "claude", plan: quotaPlan{"Max 20x", 20}, availability: "available"})
	end := start.Add(time.Hour)
	if err := s.saveSnapshot([]quotaPoint{
		{key, "weekly", start, start.Add(week), 10},
		{key, "weekly", end, start.Add(week), 35},
	}, states.pending, end); err != nil {
		t.Fatal(err)
	}
	batch := usageBatch{start: start, through: end, seq: 1, deltas: []usageDelta{{
		key:    usageKey{historyBucket(start), "claude", key, "claude-opus-5-5"},
		digest: [32]byte{1},
		event:  usageEvent{Totals: usageTotals{Success: 1, Input: 10}},
	}}}
	if err := s.saveUsage(&batch, end); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		now  time.Time
		want int
	}{
		{end.Add(-time.Nanosecond), 0},
		{end, 1},
		{start.Add(storeRetention), 1},
		{start.Add(storeRetention + time.Nanosecond), 0},
	} {
		from := tc.now.Truncate(time.Hour)
		out, err := r.statistics(statisticsRequest(from.Unix(), from.Add(time.Hour).Unix()), tc.now)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(out.(statisticsReport).PlanEquivalents); got != tc.want {
			t.Errorf("at %v got %d samples, want %d", tc.now, got, tc.want)
		}
	}
}

func TestPlanEquivalentSegments(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	at := func(m int) time.Time { return start.Add(time.Duration(m) * time.Minute) }
	for _, tc := range []struct {
		name, mutation string
		points         float64
	}{
		{"clean", "", 60},
		{"deduplicated", "UPDATE usage_runs SET duplicates=1", 60},
		{"missing", "UPDATE usage_5m SET missing_tokens=1 WHERE model='middle'", 30},
		{"unitemized", "UPDATE usage_5m SET unitemized=1 WHERE model='middle'", 30},
		{"ambiguous model", "UPDATE usage_5m SET model='Other models' WHERE model='middle'", 30},
		{"ambiguous cache", "UPDATE usage_5m SET cached_tokens=7 WHERE model='middle'", 30},
		{"inconsistent writes", "UPDATE usage_5m SET cache_creation_1h_tokens=7 WHERE model='middle'", 30},
		{"dropped", "UPDATE usage_runs SET dropped=1", 0},
		{"missing IDs", "UPDATE usage_runs SET missing_ids=1", 0},
		{"dirty overlap", `INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
			SELECT 'overlap',started_ns+1200000000000,started_ns+1500000000000,1,1 FROM usage_runs`, 30},
		{"subsecond reload", `UPDATE usage_runs SET through_ns=started_ns+1200000000000;
			INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
			SELECT 'next',through_ns+999999999,started_ns+3600000000000,1,0 FROM usage_runs`, 60},
		{"one second pause", `UPDATE usage_runs SET through_ns=started_ns+1200000000000;
			INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
			SELECT 'next',through_ns+1000000000,started_ns+3600000000000,1,0 FROM usage_runs`, 30},
		{"short dirty run", `INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
			SELECT 'overlap',started_ns+1200000000000,started_ns+1200000000001,1,1 FROM usage_runs`, 30},
		{"reload with missing usage", `UPDATE usage_5m SET missing_tokens=1 WHERE model='middle';
			UPDATE usage_runs SET through_ns=started_ns+1200000000000;
			INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
			SELECT 'next',through_ns+1,started_ns+3600000000000,1,0 FROM usage_runs`, 30},
		{"plan change and back", "UPDATE quota_states SET plan='Team' WHERE priority=1", 30},
		{"disabled", "UPDATE quota_states SET disabled=1 WHERE priority=1", 30},
		{"unknown tier", "UPDATE quota_states SET plan='private label'", 0},
		{"20.00 decimal points", "UPDATE quota_history SET used=CASE WHEN used=60 THEN 32.3 ELSE 12.3 END", 20},
		{"19.99 decimal points", "UPDATE quota_history SET used=CASE WHEN used=60 THEN 32.29 ELSE 12.3 END", 0},
		{"larger segment has no usage", "UPDATE usage_5m SET missing_tokens=1 WHERE model='middle'; DELETE FROM usage_5m WHERE model='after'", 20},
		{"insufficient net", "UPDATE quota_history SET used=used/4", 0},
		{"no proxy usage", "DELETE FROM usage_5m", 0},
		{"no plan history", "DROP TABLE quota_states", -1},
		{"legacy", "ALTER TABLE usage_5m DROP COLUMN unitemized", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.db")
			s := testHistoryStore(t, path)
			r := testUsageRouter(path, start)
			var states quotaStateLog
			for i, m := range []int{0, 21, 25} {
				states.put(quotaState{key: "a", at: at(m).UnixNano(), provider: "claude", priority: i,
					plan: quotaPlan{"Max 5x", 5}, availability: "available"})
			}
			reset := start.Add(week)
			if err := s.saveSnapshot([]quotaPoint{
				{"a", "weekly", at(0), reset, 0}, {"a", "weekly", at(20), reset, 20},
				{"a", "weekly", at(25), reset.Add(-time.Second), 30}, {"a", "weekly", at(50), reset, 60},
			}, states.pending, at(60)); err != nil {
				t.Fatal(err)
			}
			batch := usageBatch{start: start, through: at(60), seq: 1}
			for i, name := range []string{"before", "middle", "after"} {
				batch.deltas = append(batch.deltas, usageDelta{key: usageKey{historyBucket(at(20 * i)), "claude", "a", name},
					digest: [32]byte{byte(i + 1)}, event: usageEvent{Totals: usageTotals{Success: 1, Input: 123}}})
			}
			if err := s.saveUsage(&batch, at(60)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(tc.mutation); err != nil {
				t.Fatal(err)
			}
			out, err := r.statistics(statisticsRequest(start.Unix(), at(60).Unix()), at(60))
			if err != nil {
				t.Fatal(err)
			}
			got := out.(statisticsReport).PlanEquivalents
			if (got == nil) != (tc.points < 0) || tc.points <= 0 && len(got) > 0 ||
				tc.points > 0 && (len(got) != 1 || got[0].DeltaPoints != tc.points) ||
				tc.points == 30 && (len(got[0].Usage) != 1 || got[0].Usage[0]["model"] != "after") {
				t.Fatalf("want %v points, got %+v", tc.points, got)
			}
		})
	}
}

// Exercise the entire statistics request, including the five-second timeout.
// Six accounts report a weekly reading and usage in every five-minute bucket.
func BenchmarkPlanEquivalents90Days(b *testing.B) {
	path := filepath.Join(b.TempDir(), "history.db")
	s, err := openHistory(path)
	if err != nil {
		b.Fatal(err)
	}
	defer s.close()
	start := time.Now().UTC().Truncate(24 * time.Hour).Add(-storeRetention)
	end := start.Add(storeRetention)
	r := testUsageRouter(path, start)
	if err := s.saveUsage(&usageBatch{start: start, through: end, seq: 1}, end); err != nil {
		b.Fatal(err)
	}
	if _, err := s.db.Exec(`WITH RECURSIVE
		n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i+1<90*288),
		names(id) AS (VALUES(1),(2),(3),(4),(5),(6))
		INSERT INTO quota_history SELECT ?1+i,printf('%064d',id),'weekly',
			(?1+(i/2016+1)*2016)*300000000000,(?1+i)*300000000000,(i%2016)*99.0/2016
		FROM n CROSS JOIN names`, historyBucket(start)); err != nil {
		b.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO quota_states SELECT account,observed_ns,'claude',
			0,0,0,NULL,0,'Max 20x',20,'available',0,0,0,0,0,0,'',0,0,0,0
		FROM quota_history WHERE bucket%12=0;
		INSERT INTO usage_5m SELECT bucket,'claude',account,'claude-opus-5-5',
			1,0,0,0,100` + strings.Repeat(",0", len(usageColumns)-5) + ` FROM quota_history`); err != nil {
		b.Fatal(err)
	}
	var edges []int64
	for at := start; !at.After(end); at = at.Add(24 * time.Hour) {
		edges = append(edges, at.Unix())
	}
	body := statisticsRequest(edges...)
	b.ReportAllocs()
	for b.Loop() {
		data, err := r.statistics(body, end)
		if err != nil {
			b.Fatal(err)
		}
		if got := len(data.(statisticsReport).PlanEquivalents); got != 13*6 {
			b.Fatalf("expected 78 account weeks, got %d", got)
		}
	}
}
