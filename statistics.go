package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"
)

var errStatisticsRange = errors.New("invalid statistics range")

type statisticsQuery struct {
	Projects        bool    `json:"projects"`
	ProgressProject string  `json:"progress_project,omitempty"`
	Edges           []int64 `json:"edges"`
	Provider        string  `json:"provider"`
	Account         string  `json:"account"`
	Model           string  `json:"model"`
}

// The browser supplies local calendar boundaries, including any clock changes.
// Each slot is half-open and must contain whole five-minute buckets.
func (request *statisticsQuery) parse(body []byte, now time.Time) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if len(body) > 4096 || d.Decode(request) != nil || d.Decode(new(any)) != io.EOF ||
		len(request.Provider) > 64 || len(request.Account) > 1024 || len(request.Model) > 128 {
		return errStatisticsRange
	}
	if request.ProgressProject != "" && (!request.Projects || !projectID.MatchString(request.ProgressProject) ||
		request.Account != "" || request.Model != "" || (request.Provider != "" && request.Provider != "claude")) {
		return errStatisticsRange
	}
	const span = storeRetention + 3*time.Hour
	e := request.Edges
	if len(e) < 2 || len(e) > 91 || e[0] < now.Add(-span).Unix() ||
		e[len(e)-1] > now.Add(27*time.Hour).Unix() ||
		e[len(e)-1]-e[0] > int64(span/time.Second) {
		return errStatisticsRange
	}
	for i, edge := range e {
		if edge%300 != 0 || (i > 0 && edge <= e[i-1]) {
			return errStatisticsRange
		}
	}
	return nil
}

// Disambiguate duplicate labels and give archived accounts a stable name
// without exposing the database key.
func statisticsLabel(name, key string) string {
	id := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s · %x", name, id[:4])
}

func accountLabel(labels map[string]string, key string) string {
	if labels[key] == "" {
		labels[key] = statisticsLabel("Archived", key)
	}
	return labels[key]
}

// Each statement scans an indexed bucket range. Grouping one slot at a time
// keeps temporary SQLite sorting space independent of the number of days.
func statisticsRows(ctx context.Context, tx *sql.Tx, labels map[string]string, query string, edges []int64, perSlot bool, args ...any) ([]map[string]any, error) {
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	if !perSlot {
		edges = []int64{edges[0], edges[len(edges)-1]}
	}
	out := []map[string]any{}
	for slot, start := range edges[:len(edges)-1] {
		rows, err := stmt.QueryContext(ctx, append([]any{start / 300, edges[slot+1] / 300}, args...)...)
		if err != nil {
			return nil, err
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			return nil, err
		}
		values, dest := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		for rows.Next() {
			if len(out) >= 10000 {
				rows.Close()
				return nil, errors.New("too many statistics groups")
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			item := make(map[string]any, len(columns)+1)
			for i, column := range columns {
				item[column] = values[i]
			}
			if perSlot {
				account, _ := item["account"].(string)
				item["account"] = accountLabel(labels, account)
				item["slot"] = slot
			}
			out = append(out, item)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func usageSums(legacy bool) string {
	var sums []string
	for _, column := range usageColumns {
		expression := column
		if fallback, ok := legacyUsageExtras[column]; legacy && ok {
			expression = fallback
		}
		sums = append(sums, "sum("+expression+") AS "+column)
	}
	return strings.Join(sums, ", ")
}

func statisticsUsageSQL(legacy bool, filter string) string {
	return "SELECT provider, account, model, " + usageSums(legacy) +
		" FROM usage_5m WHERE bucket >= ? AND bucket < ?" + filter + " GROUP BY provider, account, model ORDER BY provider, account, model"
}

const statisticsQuotaSQL = `
	SELECT account, used, observed_ns/1000000000 AS at, reset_ns/1000000000 AS reset
	FROM (SELECT account, used, observed_ns, reset_ns,
		row_number() OVER (PARTITION BY account ORDER BY observed_ns DESC, reset_ns DESC) AS position
		FROM quota_history WHERE bucket >= ? AND bucket < ? AND window=?)
	WHERE position=1 ORDER BY account`

const statisticsTimingSQL = `
	SELECT bin, sum(ttft) AS ttft, sum(latency) AS latency
	FROM usage_timing_5m WHERE bucket >= ? AND bucket < ?`

type statisticsReport struct {
	Projects         *projectReport    `json:"projects,omitempty"`
	Refusals         []map[string]any  `json:"refusals"`
	Pacing           pacingReport      `json:"pacing"`
	CacheResumptions []cacheResumeRow  `json:"cache_resumptions"`
	CacheHealth      []cacheHealthRow  `json:"cache_health"`
	CacheHealthSince int64             `json:"cache_health_since"`
	CacheContexts    []cacheContextRow `json:"cache_contexts"`
	CacheDetailSince int64             `json:"cache_context_since"`
	QuotaSummary     []quotaSummary    `json:"quota_summary"`
	PlanLifetimes    []planLifetime    `json:"plan_lifetimes"`
	PlanEquivalents  []planEquivalent  `json:"plan_equivalents"`
	PoolHistory      []forecastSample  `json:"pool_history"`
	ForecastScores   []forecastScore   `json:"forecast_scores"`
	OutageScores     []outageScore     `json:"outage_scores"`
	AdaptiveScores   []adaptiveScore   `json:"adaptive_scores"`
	Routing          []map[string]any  `json:"routing"`
	HostStarted      int64             `json:"host_started,omitempty"`
	RestartWindows   []restartWindow   `json:"restart_windows,omitempty"`
	RoutingSince     int64             `json:"routing_since"`
	RequestSince     int64             `json:"request_outcome_since"`
	RequestPartial   bool              `json:"request_outcome_partial"`
	RequestIntervals []requestInterval `json:"request_intervals,omitempty"`
	OutcomeCoverage  string            `json:"outcome_coverage,omitempty"`
	Enabled          bool              `json:"enabled"`
	Available        bool              `json:"available"`
	From             int64             `json:"from"`
	Through          int64             `json:"through"`
	Coverage         [][2]int64        `json:"coverage"`
	RunDropped       int64             `json:"run_dropped"`
	RunDuplicates    int64             `json:"run_duplicates"`
	RunMissingIDs    int64             `json:"run_missing_ids"`
	Accounts         map[string]string `json:"accounts"`
	Models           []string          `json:"models"`
	Attempts5m       []int64           `json:"attempts_5m"`
	Usage            []map[string]any  `json:"usage"`
	Timing           []map[string]any  `json:"timing"`
	Quota            []map[string]any  `json:"quota"`
	FiveHour         []map[string]any  `json:"five_hour"`
	Bindings         []bindingSummary  `json:"bindings"`
	Restores         []map[string]any  `json:"restores"`
	RestoreSince     int64             `json:"restore_since"`
	RestorePartial   bool              `json:"restore_partial"`
	RestoreSupported bool              `json:"restore_supported"`
}

type bindingSummary struct {
	Account  string `json:"account"`
	Saved    int64  `json:"saved"`
	Restored int64  `json:"restored"`
	LastUsed int64  `json:"last_used"`
}

// The live snapshot always uses the rolling TTL, even in a historical report.
// Only the aggregate series follows the browser's local calendar boundaries.
func (s *statisticsReport) readBindings(ctx context.Context, tx *sql.Tx, labels map[string]string, edges []int64, now time.Time, cfg settings) error {
	var hasBindings, hasTimes, hasHistory, hasNative bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='session_bindings'),
		EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name='restored_ns'),
		EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='restore_tracking'),
		EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name='native')`).Scan(&hasBindings, &hasTimes, &hasHistory, &hasNative); err != nil {
		return err
	}
	if hasHistory {
		if err := tx.QueryRowContext(ctx, `SELECT
			coalesce(min(started_ns) FILTER (WHERE restore_tracking=1)/1000000000,0),
			count(*) FILTER (WHERE restore_tracking=0)>0
			FROM usage_runs WHERE through_ns >= ? AND started_ns < ?`,
			edges[0]*int64(time.Second), edges[len(edges)-1]*int64(time.Second)).Scan(&s.RestoreSince, &s.RestorePartial); err != nil {
			return err
		}
		var err error
		s.Restores, err = statisticsRows(ctx, tx, labels, `SELECT account,sum(restored) AS restored FROM binding_restores_5m
			WHERE bucket>=? AND bucket<? GROUP BY account ORDER BY account`, edges, true)
		if err != nil {
			return err
		}
	}
	if !hasBindings {
		return nil
	}
	s.RestoreSupported = cfg.supportsRestore() && hasTimes
	if cfg.NativeRestore && !hasNative {
		return nil
	}
	restored := "0"
	args := []any{now.Add(-bindingTTL).UnixNano(), now.UnixNano()}
	if s.RestoreSupported {
		restored = "count(*) FILTER(WHERE restored_ns BETWEEN ?3 AND observed_ns)"
		args = append(args, cfg.BindingRestoreStart)
	}
	active := ""
	if cfg.NativeRestore {
		active = " AND native IS NOT NULL AND json_extract(native,'$.expires_ns')>?2"
	} else if hasNative {
		active = " AND native IS NULL"
	}
	rows, err := tx.QueryContext(ctx, `SELECT account,count(*),`+restored+`,max(observed_ns)/1000000000
		FROM session_bindings WHERE observed_ns>?1 AND observed_ns<=?2 AND account<>''`+active+`
		GROUP BY account ORDER BY count(*) DESC, account LIMIT 10001`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b bindingSummary
		if err := rows.Scan(&b.Account, &b.Saved, &b.Restored, &b.LastUsed); err != nil {
			return err
		}
		if len(s.Bindings) >= 10000 {
			return errors.New("too many binding groups")
		}
		b.Account = accountLabel(labels, b.Account)
		s.Bindings = append(s.Bindings, b)
	}
	return rows.Err()
}

// Merge at nanosecond precision before rounding for display. A subsecond gap
// during hot reload is not a recording outage. Drops are only known for whole
// runs, so run_dropped can include events outside the selected time range.
func (s *statisticsReport) readCoverage(ctx context.Context, tx *sql.Tx, edges []int64) error {
	const second = int64(time.Second)
	tracking := "0"
	if s.RequestSince != 0 {
		tracking = "request_tracking"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT max(?1,started_ns), min(?2,through_ns), dropped, duplicates, missing_ids, `+tracking+`
		FROM usage_runs WHERE through_ns >= ?1 AND started_ns < ?2 AND through_ns >= started_ns
		ORDER BY started_ns`, edges[0]*second, edges[len(edges)-1]*second)
	if err != nil {
		return err
	}
	defer rows.Close()
	var through int64
	var recorded [][2]int64
	for rows.Next() {
		var start, end, dropped, duplicates, missing int64
		var tracked bool
		if err := rows.Scan(&start, &end, &dropped, &duplicates, &missing, &tracked); err != nil {
			return err
		}
		if tracked && end > start {
			// Several hot reloads can overlap. Count each recorded second once.
			n := len(recorded)
			if n == 0 || start > recorded[n-1][1] {
				if n >= 10000 {
					return errors.New("too many request tracking intervals")
				}
				recorded = append(recorded, [2]int64{start, end})
			} else {
				recorded[n-1][1] = max(recorded[n-1][1], end)
			}
		}
		s.RunDropped += min(max(dropped, 0), math.MaxInt64-s.RunDropped)
		s.RunDuplicates += min(max(duplicates, 0), math.MaxInt64-s.RunDuplicates)
		s.RunMissingIDs += min(max(missing, 0), math.MaxInt64-s.RunMissingIDs)
		if len(s.Coverage) == 0 || start-through >= second {
			if len(s.Coverage) >= 10000 {
				return errors.New("too many recording intervals")
			}
			s.Coverage = append(s.Coverage, [2]int64{start / second, end / second})
		}
		through = max(through, end)
		s.Coverage[len(s.Coverage)-1][1] = through / second
	}
	if len(s.Coverage) > 0 {
		s.From = s.Coverage[0][0]
		s.Through = through / second
	}
	s.RequestIntervals = requestIntervals(recorded)
	return rows.Err()
}

// Collect choices independently of the selected filters. This also resolves
// providers for archived accounts that appear in the requested period.
func (s *statisticsReport) choices(ctx context.Context, tx *sql.Tx, labels, providers map[string]string, edges []int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT provider, account, model FROM usage_5m
		WHERE bucket >= ? AND bucket < ? LIMIT 10001`, edges[0]/300, edges[len(edges)-1]/300)
	if err != nil {
		return err
	}
	defer rows.Close()
	models := map[string]bool{}
	for n := 0; rows.Next(); n++ {
		if n >= 10000 {
			return errors.New("too many statistics choices")
		}
		var provider, account, model string
		if err := rows.Scan(&provider, &account, &model); err != nil {
			return err
		}
		accountLabel(labels, account)
		providers[account] = provider
		if s.Projects != nil && provider != "claude" {
			continue
		}
		if !models[model] {
			s.Models = append(s.Models, model)
			models[model] = true
		}
	}
	// A terminal gate rejection can be the only trace of a requested
	// model. Keep it selectable even when no provider attempt ran.
	for _, row := range s.Routing {
		if s.Projects != nil && row["provider"] != "claude" {
			continue
		}
		if row["kind"] == "request_outcome" {
			if account := row["account"].(string); account != "" {
				s.Accounts[account] = row["provider"].(string)
			}
			if model := row["model"].(string); model != "" && !models[model] {
				s.Models = append(s.Models, model)
				models[model] = true
			}
		}
	}
	slices.Sort(s.Models)
	return rows.Err()
}

// Use the same filter for counters, histogram bins and heatmap buckets.
// Only account-wide series ignore the model. Never broaden an unknown name.
func (s *statisticsReport) filter(q statisticsQuery, labels, providers map[string]string) (string, []any, error) {
	var where string
	var args []any
	account := ""
	// A retired account may have state history without any usage in this range.
	for _, row := range s.QuotaSummary {
		s.Accounts[row.Account] = row.Provider
	}
	for _, row := range s.PlanLifetimes {
		s.Accounts[row.Account] = row.Provider
	}
	seen := map[string]bool{}
	for key, label := range labels {
		if seen[label] {
			return "", nil, errors.New("ambiguous statistics account")
		}
		seen[label] = true
		s.Accounts[label] = cmp.Or(providers[key], s.Accounts[label])
		if label == q.Account {
			account = key
		}
	}
	if q.Provider != "" {
		where += " AND provider=?"
		args = append(args, q.Provider)
	}
	if q.Account != "" {
		where += " AND account<>'' AND account=?"
		args = append(args, account)
	}
	if q.Model != "" {
		where += " AND model=?"
		args = append(args, q.Model)
	}
	exclude := func(name string) bool {
		return q.Account != "" && name != q.Account || q.Provider != "" && s.Accounts[name] != q.Provider
	}
	s.Bindings = slices.DeleteFunc(s.Bindings, func(b bindingSummary) bool { return exclude(b.Account) })
	omit := func(row map[string]any) bool { return exclude(row["account"].(string)) }
	s.Restores = slices.DeleteFunc(s.Restores, omit)
	s.Quota = slices.DeleteFunc(s.Quota, omit)
	s.FiveHour = slices.DeleteFunc(s.FiveHour, omit)
	s.QuotaSummary = slices.DeleteFunc(s.QuotaSummary, func(r quotaSummary) bool {
		return q.Account != "" && q.Account != r.Account || q.Provider != "" && q.Provider != r.Provider
	})
	s.PlanLifetimes = slices.DeleteFunc(s.PlanLifetimes, func(r planLifetime) bool {
		return q.Account != "" && q.Account != r.Account || q.Provider != "" && q.Provider != r.Provider
	})
	s.Routing = slices.DeleteFunc(s.Routing, func(r map[string]any) bool { return !q.matchesRoute(r) })
	return where, args, nil
}

func (q statisticsQuery) matchesRoute(r map[string]any) bool {
	return (q.Provider == "" || q.Provider == r["provider"]) && (q.Account == "" || q.Account == r["account"]) &&
		(q.Model == "" || q.Model == r["model"])
}

// At most 90 days of counts. The browser maps UTC buckets to local hours
// including clock changes and time zones offset by fractions of an hour.
func (s *statisticsReport) heatmap(ctx context.Context, tx *sql.Tx, edges []int64, filter string, args []any) error {
	from, to := edges[0]/300, edges[len(edges)-1]/300
	rows, err := tx.QueryContext(ctx, `SELECT bucket, sum(success + failed) FROM usage_5m
		WHERE bucket >= ? AND bucket < ?`+filter+" GROUP BY bucket", append([]any{from, to}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	s.Attempts5m = make([]int64, to-from)
	for rows.Next() {
		var at, count int64
		if err := rows.Scan(&at, &count); err != nil {
			return err
		}
		s.Attempts5m[at-from] = count
	}
	return rows.Err()
}

func (r *router) statistics(body []byte, now time.Time) (any, error) {
	var q statisticsQuery
	if err := q.parse(body, now); err != nil {
		return nil, err
	}
	edges := q.Edges
	r.mu.RLock()
	cfg := r.config
	hostStart := r.restore.hostStart
	worker := r.pacing.status(now)
	if cfg.NativeRestore {
		// The official host supplies its own boundary on the first callback.
		cfg.BindingRestoreStart = cmp.Or(r.restore.hostStart, r.startedAt).UnixNano()
	}
	labels := make(map[string]string, len(r.inventory))
	providers := make(map[string]string, len(r.inventory))
	counts := make(map[string]int)
	for _, a := range r.inventory {
		key := accountKey(a)
		providers[key] = a.Provider
		name := cmp.Or(a.Email, a.Name)
		if name == "" || name == a.ID {
			name = statisticsLabel("Account", key)
		}
		labels[key] = name
		counts[name]++
	}
	r.mu.RUnlock()
	for key, name := range labels {
		if counts[name] > 1 {
			labels[key] = statisticsLabel(name, key)
		}
	}

	report := statisticsReport{Enabled: cfg.Enabled && cfg.HistoryEnabled, Coverage: [][2]int64{},
		Refusals: []map[string]any{},
		Accounts: map[string]string{}, Models: []string{}, FiveHour: []map[string]any{},
		Bindings: []bindingSummary{}, Restores: []map[string]any{},
		Usage: []map[string]any{}, Timing: []map[string]any{}, Quota: []map[string]any{}}
	if q.Projects && cfg.projectsEnabled() {
		if q.Provider == "" {
			q.Provider = "claude"
		}
		report.Projects = newProjectReport(cfg)
	}
	db, err := historyDatabase(cfg.HistoryPath, true)
	if err != nil || db == nil {
		return report, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// All rows and the coverage timestamps must reflect the same writer commit.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	report.Available = true
	if report.Projects != nil {
		if err := report.Projects.readProgress(ctx, tx, q, cfg.ProjectAliases, now); err != nil {
			return nil, err
		}
	}
	if report.Projects == nil {
		report.Quota, err = statisticsRows(ctx, tx, labels, statisticsQuotaSQL, edges, true, "weekly")
		if err != nil {
			return nil, err
		}
		report.FiveHour, err = statisticsRows(ctx, tx, labels, statisticsQuotaSQL, edges, true, "five_hour")
		if err != nil {
			return nil, err
		}
		if err := report.Pacing.readPacing(ctx, tx, q); err != nil {
			return nil, err
		}
		if worker != nil && q.Account == "" && (q.Provider == "" || q.Provider == "claude") &&
			(q.Model == "" || q.Model == worker.Model) && edges[0] <= now.Unix() && now.Unix() < edges[len(edges)-1] {
			report.Pacing.Current = worker
		}
		report.QuotaSummary, err = readQuotaSummary(ctx, tx, labels, edges)
		if err != nil {
			return nil, err
		}
		report.PlanLifetimes, err = readPlanLifetimes(ctx, tx, labels, edges)
		if err != nil {
			return nil, err
		}
		if err := report.readForecasts(ctx, tx, edges, q.Provider); err != nil {
			return nil, err
		}
		if err := report.readRouting(ctx, tx, labels, edges); err != nil {
			return nil, err
		}
		if err := report.readBindings(ctx, tx, labels, edges, now, cfg); err != nil {
			return nil, err
		}
	}
	var hasUsage bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='usage_runs')").Scan(&hasUsage); err != nil {
		return nil, err
	}
	var legacy bool
	if hasUsage {
		if err := report.choices(ctx, tx, labels, providers, edges); err != nil {
			return nil, err
		}
		// A paused history can still have the original five-minute counter schema.
		if err = tx.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM pragma_table_info('usage_5m') WHERE name='unitemized')").Scan(&legacy); err != nil {
			return nil, err
		}
		if !legacy && report.Projects == nil {
			if err := report.readPlanEquivalents(ctx, tx, q, labels, now); err != nil {
				return nil, err
			}
		}
	}
	filter, args, err := report.filter(q, labels, providers)
	if err != nil {
		return nil, err
	}
	if !hasUsage {
		// A paused v0.3.0 database may still contain only quota observations.
		return report, nil
	}
	if err := report.readCoverage(ctx, tx, edges); err != nil {
		return nil, err
	}
	if cfg.NativeRestore && !legacy && report.Projects == nil && !hostStart.IsZero() &&
		hostStart.Unix() >= edges[0] && hostStart.Unix() < edges[len(edges)-1] {
		if err := report.readRestartWindows(ctx, tx, labels, q, hostStart, now, filter, args); err != nil {
			return nil, err
		}
	}
	report.Usage, err = statisticsRows(ctx, tx, labels, statisticsUsageSQL(legacy, filter), edges, true, args...)
	if err != nil {
		return nil, err
	}
	if err := report.readRefusals(ctx, tx, edges, filter, args, cfg); err != nil {
		return nil, err
	}
	if report.Projects != nil {
		if err := report.Projects.read(ctx, tx, report.Usage, edges, filter, args, cfg.ProjectAliases); err != nil {
			return nil, err
		}
		return report, nil
	}
	if err := report.readRequestIntervals(ctx, tx, filter, args); err != nil {
		return nil, err
	}
	if err := report.readCacheHealth(ctx, tx, edges, filter, args); err != nil {
		return nil, err
	}
	if err := report.readCacheResumptions(ctx, tx, edges, filter, args); err != nil {
		return nil, err
	}
	if len(report.Usage) > 0 {
		if err := report.heatmap(ctx, tx, edges, filter, args); err != nil {
			return nil, err
		}
	}
	report.Timing, err = statisticsRows(ctx, tx, labels, statisticsTimingSQL+filter+" GROUP BY bin ORDER BY bin", edges, false, args...)
	if err != nil {
		return nil, err
	}
	return report, nil
}
