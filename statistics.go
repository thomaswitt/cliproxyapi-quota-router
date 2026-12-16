package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var errStatisticsRange = errors.New("invalid statistics range")

// The browser supplies local calendar boundaries, including any clock changes.
// Each slot is half-open and must contain whole five-minute buckets.
func statisticsEdges(body []byte, now time.Time) ([]int64, error) {
	var request map[string][]int64
	if len(body) > 4096 || json.Unmarshal(body, &request) != nil || len(request) != 1 {
		return nil, errStatisticsRange
	}
	const span = storeRetention + 3*time.Hour
	e := request["edges"]
	if len(e) < 2 || len(e) > 91 || e[0] < now.Add(-span).Unix() ||
		e[len(e)-1] > now.Add(27*time.Hour).Unix() ||
		e[len(e)-1]-e[0] > int64(span/time.Second) {
		return nil, errStatisticsRange
	}
	for i, edge := range e {
		if edge%300 != 0 || (i > 0 && edge <= e[i-1]) {
			return nil, errStatisticsRange
		}
	}
	return e, nil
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
func statisticsRows(ctx context.Context, tx *sql.Tx, labels map[string]string, query string, edges []int64, perSlot bool) ([]map[string]any, error) {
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
		rows, err := stmt.QueryContext(ctx, start/300, edges[slot+1]/300)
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

func statisticsUsageSQL(legacy bool) string {
	var sums []string
	for _, column := range usageColumns {
		expression := column
		if fallback, ok := legacyUsageExtras[column]; legacy && ok {
			expression = fallback
		}
		sums = append(sums, "sum("+expression+") AS "+column)
	}
	return "SELECT provider, account, model, " + strings.Join(sums, ", ") +
		" FROM usage_5m WHERE bucket >= ? AND bucket < ? GROUP BY provider, account, model ORDER BY provider, account, model"
}

const statisticsQuotaSQL = `
	SELECT account, used, observed_ns/1000000000 AS at, reset_ns/1000000000 AS reset
	FROM (SELECT account, used, observed_ns, reset_ns,
		row_number() OVER (PARTITION BY account ORDER BY observed_ns DESC, reset_ns DESC) AS position
		FROM quota_history WHERE bucket >= ? AND bucket < ? AND window='weekly')
	WHERE position=1 ORDER BY account`

const statisticsTimingSQL = `
	SELECT bin, sum(ttft) AS ttft, sum(latency) AS latency
	FROM usage_timing_5m WHERE bucket >= ? AND bucket < ? GROUP BY bin ORDER BY bin`

type statisticsReport struct {
	PoolHistory      []forecastSample `json:"pool_history"`
	ForecastScores   []forecastScore  `json:"forecast_scores"`
	Routing          []map[string]any `json:"routing"`
	RoutingSince     int64            `json:"routing_since"`
	Enabled          bool             `json:"enabled"`
	Available        bool             `json:"available"`
	From             int64            `json:"from"`
	Through          int64            `json:"through"`
	Coverage         [][2]int64       `json:"coverage"`
	RunDropped       int64            `json:"run_dropped"`
	Usage            []map[string]any `json:"usage"`
	Timing           []map[string]any `json:"timing"`
	Quota            []map[string]any `json:"quota"`
	Bindings         []bindingSummary `json:"bindings"`
	Restores         []map[string]any `json:"restores"`
	RestoreSince     int64            `json:"restore_since"`
	RestorePartial   bool             `json:"restore_partial"`
	RestoreSupported bool             `json:"restore_supported"`
}

type bindingSummary struct {
	Account  string `json:"account"`
	Saved    int64  `json:"saved"`
	Restored int64  `json:"restored"`
	LastUsed int64  `json:"last_used"`
}

// The live snapshot always uses the rolling TTL, even in a historical report.
// Only the aggregate series follows the browser's local calendar boundaries.
func (s *statisticsReport) readBindings(ctx context.Context, tx *sql.Tx, labels map[string]string, edges []int64, now time.Time, started int64) error {
	var hasBindings, hasTimes, hasHistory bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_schema WHERE name='session_bindings'),
		EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name='restored_ns'),
		EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='restore_tracking')`).Scan(&hasBindings, &hasTimes, &hasHistory); err != nil {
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
	s.RestoreSupported = started > 0 && hasTimes
	restored := "0"
	args := []any{now.Add(-bindingTTL).UnixNano(), now.UnixNano()}
	if s.RestoreSupported {
		restored = "count(*) FILTER(WHERE restored_ns BETWEEN ?3 AND observed_ns)"
		args = append(args, started)
	}
	rows, err := tx.QueryContext(ctx, `SELECT account,count(*),`+restored+`,max(observed_ns)/1000000000
		FROM session_bindings WHERE observed_ns>?1 AND observed_ns<=?2 AND account<>''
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
	rows, err := tx.QueryContext(ctx, `
		SELECT max(?1,started_ns), min(?2,through_ns), dropped
		FROM usage_runs WHERE through_ns >= ?1 AND started_ns < ?2 AND through_ns >= started_ns
		ORDER BY started_ns`, edges[0]*second, edges[len(edges)-1]*second)
	if err != nil {
		return err
	}
	defer rows.Close()
	var through int64
	for rows.Next() {
		var start, end, dropped int64
		if err := rows.Scan(&start, &end, &dropped); err != nil {
			return err
		}
		s.RunDropped += min(max(dropped, 0), math.MaxInt64-s.RunDropped)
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
	return rows.Err()
}

func (r *router) statistics(body []byte, now time.Time) (any, error) {
	edges, err := statisticsEdges(body, now)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	cfg := r.config
	labels := make(map[string]string, len(r.inventory))
	counts := make(map[string]int)
	for _, a := range r.inventory {
		key := accountKey(a)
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
		Bindings: []bindingSummary{}, Restores: []map[string]any{},
		Usage: []map[string]any{}, Timing: []map[string]any{}, Quota: []map[string]any{}}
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
	report.Quota, err = statisticsRows(ctx, tx, labels, statisticsQuotaSQL, edges, true)
	if err != nil {
		return nil, err
	}
	report.Available = true
	if err := report.readForecasts(ctx, tx, edges, ""); err != nil {
		return nil, err
	}
	if err := report.readRouting(ctx, tx, labels, edges); err != nil {
		return nil, err
	}
	if err := report.readBindings(ctx, tx, labels, edges, now, cfg.BindingRestoreStart); err != nil {
		return nil, err
	}
	var hasUsage bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='usage_runs')").Scan(&hasUsage); err != nil {
		return nil, err
	}
	if !hasUsage {
		// A paused v0.3.0 database may still contain only quota observations.
		return report, nil
	}
	if err := report.readCoverage(ctx, tx, edges); err != nil {
		return nil, err
	}
	// A paused history can still have the original five-minute counter schema.
	var legacy bool
	if err = tx.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM pragma_table_info('usage_5m') WHERE name='unitemized')").Scan(&legacy); err != nil {
		return nil, err
	}
	report.Usage, err = statisticsRows(ctx, tx, labels, statisticsUsageSQL(legacy), edges, true)
	if err != nil {
		return nil, err
	}
	report.Timing, err = statisticsRows(ctx, tx, labels, statisticsTimingSQL, edges, false)
	if err != nil {
		return nil, err
	}
	return report, nil
}
