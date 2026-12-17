package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func statisticsRequest(edges ...int64) []byte {
	data, _ := json.Marshal(map[string][]int64{"edges": edges})
	return data
}

func TestStatisticsValidatesBounds(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	n := now.Unix()
	edges := make([]int64, 92)
	for i := range edges {
		edges[i] = n - int64(len(edges)-1-i)*3600
	}
	r := testUsageRouter(filepath.Join(t.TempDir(), "missing.db"), now)
	for _, body := range [][]byte{
		nil, []byte(`{"edges": []}`), []byte("not json"), statisticsRequest(n), statisticsRequest(edges...),
		append(statisticsRequest(n-3600, n), []byte(`{}`)...),
		statisticsRequest(n-301, n), statisticsRequest(n, n), statisticsRequest(n, n-3600),
		statisticsRequest(n, n+2*86400), statisticsRequest(n-91*86400, n),
		statisticsRequest(n-90*86400, n+4*3600), make([]byte, 4097),
	} {
		if _, err := r.statistics(body, now); !errors.Is(err, errStatisticsRange) {
			t.Fatalf("invalid range returned %v", err)
		}
	}
	if _, err := r.statistics(statisticsRequest(n-90*86400-3600, n), now); err != nil {
		t.Fatal("90 days with a clock change", err)
	}
}

func TestStatisticsFilters(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	a := r.inventory["example.json"]
	b := account{ID: "second", Provider: "claude", Email: "other@example.invalid"}
	c := account{ID: "third", Provider: "codex", Email: "third@example.invalid"}
	r.inventory[b.ID], r.inventory[c.ID] = b, c
	for i, acc := range []account{a, b, c} {
		key := accountKey(acc)
		if err := s.save([]quotaPoint{
			{key, "weekly", now, now.Add(week), 10},
			{key, "five_hour", now, now.Add(time.Hour), 20},
		}, now); err != nil {
			t.Fatal(err)
		}
		r.trends.usage.recordRestore(key, now)
		for j, model := range []string{"test", "second-model"} {
			bin := 2*i + j
			at := now.Add(time.Duration(bin) * 5 * time.Minute)
			e := usageEvent{Totals: usageTotals{Success: 1}, TTFTBin: bin, LatencyBin: bin}
			r.enqueueUsage(acc, model, "", at, at, e)
		}
	}
	batch := r.trends.usage.nextBatch(now.Add(30*time.Minute), true)
	if err := s.saveUsage(batch, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	read := func(provider, account, model string) statisticsReport {
		t.Helper()
		body, err := json.Marshal(statisticsQuery{Edges: []int64{now.Unix(), now.Unix() + 3600}, Provider: provider, Account: account, Model: model})
		if err != nil {
			t.Fatal(err)
		}
		v, err := r.statistics(body, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport)
	}
	out := read("claude", b.Email, "second-model")
	if len(out.Usage) != 1 || out.Usage[0]["account"] != b.Email || len(out.Timing) != 1 || out.Timing[0]["bin"] != int64(3) ||
		!reflect.DeepEqual(out.Attempts5m, []int64{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0}) || out.RunMissingIDs != 6 {
		t.Fatal(out)
	}
	if len(out.Models) != 2 || len(out.Accounts) != 3 || len(out.FiveHour) != 1 || len(out.Quota) != 1 || len(out.Restores) != 1 || out.FiveHour[0]["account"] != b.Email {
		t.Fatal(out)
	}
	delete(r.inventory, c.ID)
	archived := read("codex", "", "")
	if len(archived.Usage) != 2 || len(archived.Quota) != 1 || !strings.HasPrefix(archived.Quota[0]["account"].(string), "Archived") {
		t.Fatal(archived)
	}
	for _, out := range []statisticsReport{read("claude", a.Email, "' OR 1=1 --"), read("codex", a.Email, ""), read("", "missing", "")} {
		if len(out.Usage)+len(out.Timing)+len(out.Attempts5m) != 0 {
			t.Fatal(out)
		}
	}
	if len(read("claude", "", "missing-model").Quota) != 2 {
		t.Fatal("model filter applied to account-wide quota")
	}
}

func TestStatisticsAccountStateAndRoutingFilters(t *testing.T) {
	s := statisticsReport{
		Accounts:      map[string]string{},
		QuotaSummary:  []quotaSummary{{Account: "A", Provider: "claude"}, {Account: "B", Provider: "codex"}},
		PlanLifetimes: []planLifetime{{Account: "A", Provider: "claude"}, {Account: "B", Provider: "codex"}, {Account: "Archive", Provider: "claude"}},
		Quota:         []map[string]any{{"account": "A"}, {"account": "B"}},
		Routing: []map[string]any{
			{"account": "A", "model": "m", "provider": "claude"},
			{"account": "B", "previous": "A", "model": "m", "provider": "claude"},
			{"account": "A", "provider": "claude"},
			{"account": "A", "model": "m", "provider": "codex"},
		},
	}
	q := statisticsQuery{Provider: "claude", Account: "A", Model: "m"}
	_, _, err := s.filter(q, map[string]string{"a": "A", "b": "B"}, nil)
	if len(s.PlanLifetimes) != 1 || s.PlanLifetimes[0].Account != "A" || s.Accounts["Archive"] != "claude" {
		t.Fatal(s.PlanLifetimes, s.Accounts)
	}
	if err != nil || len(s.Quota) != 1 || len(s.QuotaSummary) != 1 || len(s.Routing) != 1 || s.Routing[0]["account"] != "A" || s.Accounts["A"] != "claude" {
		t.Fatal(err, s)
	}
}

func TestStatisticsReadOnly(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history#.db")
	r := testUsageRouter(path, now)
	r.config.HistoryEnabled = false
	body := statisticsRequest(now.Add(-time.Hour).Unix(), now.Unix())
	read := func() statisticsReport {
		t.Helper()
		v, err := r.statistics(body, now)
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport)
	}
	if report := read(); report.Available || report.Enabled {
		t.Fatal(report)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading paused history created a file")
	}
	s := testHistoryStore(t, path)
	if report := read(); !report.Available || report.Enabled || report.From != 0 || report.Through != 0 ||
		report.Coverage == nil || report.Usage == nil || report.Timing == nil || report.Quota == nil {
		t.Fatal(report)
	}
	db, err := historyDatabase(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("DELETE FROM usage_runs"); err == nil {
		t.Fatal("statistics reader accepted writes")
	}
	if _, err = s.db.Exec("DROP TABLE usage_runs"); err != nil {
		t.Fatal(err)
	}
	if report := read(); !report.Available || report.Usage == nil {
		t.Fatal("quota-only history unavailable", report)
	}
	if runtime.GOOS != "windows" {
		r.config.HistoryPath = path + ".link"
		if err := os.Symlink(path, r.config.HistoryPath); err != nil {
			t.Fatal(err)
		}
		if _, err := r.statistics(body, now); err == nil {
			t.Fatal("followed a symlink")
		}
	}
}

func TestStatisticsCoverage(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, start)
	// Unordered, clipped and nested runs. The 200ms reload crosses a second
	// boundary. The one-second pause after that must stay visible.
	for i, run := range []struct{ fromMS, throughMS, dropped int64 }{
		{30000, 3800000, 3},
		{10100, 19000, 2},
		{-10000, 9900, 1},
		{2000, 3000, 4},
		{20000, 22000, 0},
		{21500, 24000, 0},
		{-20000, -10000, 100},
		{3600000, 3700000, 100},
	} {
		_, err := s.db.Exec("INSERT INTO usage_runs(run, started_ns, through_ns, sequence, dropped) VALUES(?, ?, ?, 1, ?)",
			[]byte{byte(i)}, start.UnixNano()+run.fromMS*1e6, start.UnixNano()+run.throughMS*1e6, run.dropped)
		if err != nil {
			t.Fatal(err)
		}
	}
	n := start.Unix()
	v, err := r.statistics(statisticsRequest(n, n+3600), start.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	report := v.(statisticsReport)
	want := [][2]int64{{n, n + 19}, {n + 20, n + 24}, {n + 30, n + 3600}}
	if !reflect.DeepEqual(report.Coverage, want) || report.From != n || report.Through != n+3600 || report.RunDropped != 10 {
		t.Fatal("wrong run coverage", report)
	}
}

func TestStatisticsLimitsCoverageIntervals(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, start)
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM n WHERE i < 10000)
		INSERT INTO usage_runs(run,started_ns,through_ns,sequence,dropped)
		SELECT i, ?1+i*2000000000, ?1+i*2000000000+1000000000, 1, 0 FROM n`, start.UnixNano()); err != nil {
		t.Fatal(err)
	}
	end := start.Add(6 * time.Hour)
	if _, err := r.statistics(statisticsRequest(start.Unix(), end.Unix()), end); err == nil {
		t.Fatal("too many intervals should fail rather than report partial coverage")
	}
}

func TestStatisticsAccountLabels(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	r.inventory["duplicate"] = account{ID: "duplicate", Provider: "codex", Email: "private@example.invalid"}
	r.inventory["unnamed"] = account{ID: "credential.json", Name: "credential.json", Provider: "claude"}
	for _, a := range r.inventory {
		r.enqueueUsage(a, "test-model", "", now, now, usageEvent{Totals: usageTotals{Success: 1}})
	}
	if err := s.saveUsage(r.trends.usage.nextBatch(now, true), now); err != nil {
		t.Fatal(err)
	}
	v, err := r.statistics(statisticsRequest(now.Unix(), now.Add(time.Hour).Unix()), now)
	if err != nil {
		t.Fatal(err)
	}
	report := v.(statisticsReport)
	names := make(map[string]bool)
	for _, row := range report.Usage {
		name := row["account"].(string)
		if name == "" || strings.Contains(name, ".json") {
			t.Fatal("unexpected account label", name)
		}
		names[name] = true
	}
	if len(names) != 3 {
		t.Fatal("duplicate account labels", names)
	}
}

func TestStatisticsCalendarSlots(t *testing.T) {
	for _, hours := range []int{23, 25} {
		path := filepath.Join(t.TempDir(), "history.db")
		s := testHistoryStore(t, path)
		start := time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC)
		middle := start.Add(time.Duration(hours) * time.Hour)
		end := middle.Add(24 * time.Hour)
		now := end.Add(time.Hour)
		r := testUsageRouter(path, now)
		a := r.inventory["example.json"]
		key := accountKey(a)
		e := usageEvent{Totals: usageTotals{Success: 1, Input: 17, Output: 3, CacheRead: 11,
			CacheCreation: 2, CacheCreation1h: 2, Cache1hReported: 1, Total: 33}, TTFTBin: 3, LatencyBin: 9}
		for _, at := range []time.Time{start.Add(-time.Minute), start, middle.Add(-time.Minute), middle, end} {
			r.enqueueUsage(a, "opus", "", at, at, e)
		}
		batch := r.trends.usage.nextBatch(now, true)
		batch.start = start.Add(-time.Hour)
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
		if err := s.save([]quotaPoint{
			{key, "weekly", start, middle, 1},
			{key, "weekly", middle.Add(-time.Minute), middle, 90},
			{key, "weekly", middle, middle.Add(week), 2},
			{key, "five_hour", middle.Add(time.Hour), middle.Add(2 * time.Hour), 71},
			{key, "weekly", end, middle.Add(week), 30},
		}, now); err != nil {
			t.Fatal(err)
		}
		read := func() statisticsReport {
			t.Helper()
			v, err := r.statistics(statisticsRequest(start.Unix(), middle.Unix(), end.Unix()), now)
			if err != nil {
				t.Fatal(err)
			}
			return v.(statisticsReport)
		}
		out := read()
		if !out.Available || !out.Enabled || out.From != start.Unix() || out.Through != end.Unix() ||
			len(out.Usage) != 2 || len(out.Quota) != 2 {
			t.Fatal(out)
		}
		for i, row := range out.Usage {
			n := int64(2 - i)
			if row["slot"] != i || row["account"] != a.Email || row["model"] != "opus" || row["provider"] != "claude" ||
				row["success"] != n || row["total_tokens"] != 33*n || row["cache_creation_1h_tokens"] != 2*n ||
				len(row) != 4+len(usageColumns) {
				t.Fatal(row)
			}
		}
		if out.Quota[0]["account"] != a.Email || out.Quota[0]["used"] != float64(90) || out.Quota[0]["reset"] != middle.Unix() ||
			out.Quota[1]["slot"] != 1 || out.Quota[1]["used"] != float64(2) || out.Quota[1]["at"] != middle.Unix() {
			t.Fatal(out.Quota)
		}
		if !reflect.DeepEqual(out.Timing, []map[string]any{
			{"bin": int64(3), "ttft": int64(3), "latency": int64(0)},
			{"bin": int64(9), "ttft": int64(0), "latency": int64(3)},
		}) {
			t.Fatal(out.Timing)
		}
		delete(r.inventory, a.ID)
		r.config.HistoryEnabled = false
		archived := read()
		raw, _ := json.Marshal(archived)
		if archived.Enabled || archived.Usage[0]["account"] != archived.Quota[0]["account"] ||
			strings.Contains(string(raw), key) || strings.Contains(string(raw), a.Email) {
			t.Fatal("archived account identity", string(raw))
		}
	}
}

func TestStatisticsBeforeAndAfterCounterUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(time.Hour)
	r := testUsageRouter(path, now)
	r.config.HistoryEnabled = false
	batch := usageBatch{seq: 1, start: now.Add(-time.Hour), through: now}
	for i, fields := range []usageTotals{
		{Success: 1, Input: 200, CacheRead: 100, CacheCreation: 10},
		{Success: 1, Input: 100, Cached: 80, CacheCreation5m: 5},
		{Success: 1, Total: 50},
	} {
		key := usageKey{historyBucket(now) - int64(i+1), "codex", "hash", "gpt-5.5"}
		batch.deltas = append(batch.deltas, usageDelta{key: key, event: usageEvent{Totals: fields}})
	}
	if err := s.saveUsage(&batch, now); err != nil {
		t.Fatal(err)
	}
	for name := range legacyUsageExtras {
		if _, err := s.db.Exec("ALTER TABLE usage_5m DROP COLUMN " + name); err != nil {
			t.Fatal(err)
		}
	}
	query := func() []map[string]any {
		t.Helper()
		value, err := r.statistics(statisticsRequest(now.Unix()-3600, now.Unix()), now)
		if err != nil {
			t.Fatal(err)
		}
		return value.(statisticsReport).Usage
	}
	before := query()
	if len(before) != 1 || before[0]["extra_read_tokens"] != int64(80) ||
		before[0]["extra_write_tokens"] != int64(5) || before[0]["unitemized"] != int64(1) {
		t.Fatal(before)
	}
	if usageValue(t, s, "SELECT count(*) FROM pragma_table_info('usage_5m') WHERE name='unitemized'") != 0 {
		t.Fatal("reading paused history must not upgrade the schema")
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, query()) {
		t.Fatal("statistics changed after upgrade")
	}
}

func TestStatisticsBindingSnapshot(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	r.config.BindingRestoreStart = now.Add(-20 * time.Minute).UnixNano()
	key := accountKey(r.inventory["example.json"])
	for i, entry := range []struct {
		age, restored time.Duration
		account       string
	}{
		{0, time.Minute, key},
		{time.Minute, 21 * time.Minute, key},
		{time.Minute, 0, key},
		{time.Hour, 0, key},
		{-time.Second, 0, key},
		{time.Second, 0, ""},
	} {
		var ns any
		if entry.restored > 0 {
			ns = now.Add(-entry.restored).UnixNano()
		}
		hash := [32]byte{byte(i + 1)}
		if _, err := s.db.Exec("INSERT INTO session_bindings(session_hash,account,observed_ns,restored_ns) VALUES(?,?,?,?)", hash[:], entry.account, now.Add(-entry.age).UnixNano(), ns); err != nil {
			t.Fatal(err)
		}
	}
	// The bindings snapshot always shows the last hour, even on Yesterday.
	read := func() statisticsReport {
		t.Helper()
		v, err := r.statistics(statisticsRequest(now.Unix()-86400, now.Unix()-82800), now)
		if err != nil {
			t.Fatal(err)
		}
		return v.(statisticsReport)
	}
	out := read()
	if !out.RestoreSupported || !reflect.DeepEqual(out.Bindings, []bindingSummary{{"private@example.invalid", 3, 1, now.Unix()}}) {
		t.Fatal(out)
	}
	delete(r.inventory, "example.json")
	r.config.HistoryEnabled = false
	raw, _ := json.Marshal(read())
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "private@example.invalid") || !strings.Contains(string(raw), "Archived") {
		t.Fatal(string(raw))
	}
	// Reading a paused, older database must neither migrate nor fail.
	if _, err := s.db.Exec("ALTER TABLE session_bindings DROP COLUMN restored_ns; ALTER TABLE usage_runs DROP COLUMN restore_tracking; DROP TABLE binding_restores_5m"); err != nil {
		t.Fatal(err)
	}
	if old := read(); old.RestoreSupported || len(old.Bindings) != 1 || old.Bindings[0].Saved != 3 || len(old.Restores) != 0 {
		t.Fatal(old)
	}
	if _, err := s.db.Exec("DROP TABLE session_bindings"); err != nil {
		t.Fatal(err)
	}
	if old := read(); len(old.Bindings) != 0 {
		t.Fatal(old)
	}
}

func TestBindingRestoreHistoryMigrationAndRetry(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, now)
	key := accountKey(r.inventory["example.json"])
	if _, err := s.db.Exec("ALTER TABLE usage_runs DROP COLUMN restore_tracking; DROP TABLE binding_restores_5m"); err != nil {
		t.Fatal(err)
	}
	stamp := now.Add(-time.Minute).UnixNano()
	if _, err := s.db.Exec("INSERT INTO session_bindings(session_hash,account,observed_ns,restored_ns) VALUES (zeroblob(32),?,?,?)", key, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := initHistorySchema(s.db); err != nil {
			t.Fatal(err)
		}
	}
	h := &r.trends.usage
	h.restoreTracking = true
	h.recordRestore(key, now)
	h.recordRestore(key, now.Add(time.Second))
	batch := h.nextBatch(now.Add(2*time.Second), false)
	for range 2 {
		if err := s.saveUsage(batch, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.saveBindings(nil, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	report, err := r.statistics(statisticsRequest(now.Unix()-3600, now.Unix(), now.Unix()+3600), now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	out := report.(statisticsReport)
	if len(out.Bindings) > 0 || out.RestoreSince != batch.start.Unix() || !reflect.DeepEqual(out.Restores, []map[string]any{
		{"account": "private@example.invalid", "slot": 0, "restored": int64(1)},
		{"account": "private@example.invalid", "slot": 1, "restored": int64(2)},
	}) {
		t.Fatal(out)
	}
	stock := &usageHistory{}
	if err := s.saveUsage(stock.nextBatch(now.Add(time.Hour), true), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		start   int64
		tracked bool
	}{
		{now.Unix(), true}, {now.Unix() + 3600, false},
	} {
		v, err := r.statistics(statisticsRequest(test.start, now.Unix()+7200), now.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		stats := v.(statisticsReport)
		if (stats.RestoreSince > 0) != test.tracked || !stats.RestorePartial {
			t.Fatal("incorrect coverage on a stock host", stats)
		}
	}
	h.writing = nil
	later := now.Add(storeRetention + time.Hour)
	if err := s.saveUsage(h.nextBatch(later, true), later); err != nil {
		t.Fatal(err)
	}
	if n := usageValue(t, s, "SELECT count(*) FROM binding_restores_5m"); n != 0 {
		t.Fatal(n)
	}
}
