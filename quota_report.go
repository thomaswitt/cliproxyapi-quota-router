package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"sort"
	"time"
)

type quotaSummary struct {
	Account  string              `json:"account"`
	Provider string              `json:"provider"`
	Seconds  map[string]int64    `json:"seconds"`
	Resets   []quotaResetSummary `json:"resets"`
}

type quotaResetSummary struct {
	At         int64   `json:"at"`
	AgeSeconds int64   `json:"age_seconds"`
	UnusedPct  float64 `json:"unused_pct"`
}

type weeklyReading struct {
	reset, observed int64
	used            float64
}

// Headers and quota checks can disagree by one second, including across a
// report boundary. Keep the final observation before testing range membership.
func lastWeeklyReadings(ctx context.Context, tx *sql.Tx, start, end int64) (map[string][]weeklyReading, error) {
	const sec = int64(time.Second)
	rows, err := tx.QueryContext(ctx, `SELECT account, reset_ns, observed_ns, used
		FROM quota_history WHERE bucket BETWEEN ? AND ? AND window='weekly'
		AND reset_ns >= ? AND reset_ns < ? AND reset_ns-observed_ns <= ?
		ORDER BY account,reset_ns,observed_ns`,
		historyBucket(stateTime(start-int64(poolSampleTTL)-sec)), historyBucket(stateTime(end+sec)),
		start-sec, end+sec, int64(poolSampleTTL))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string][]weeklyReading)
	for rows.Next() {
		var key string
		var point weeklyReading
		if err := rows.Scan(&key, &point.reset, &point.observed, &point.used); err != nil {
			return nil, err
		}
		points := result[key]
		if n := len(points); n > 0 && point.reset-points[n-1].reset <= sec {
			last := points[n-1]
			if point.observed > last.observed || point.observed == last.observed && point.used > last.used {
				points[n-1] = point
			}
			continue
		}
		result[key] = append(points, point)
	}
	return result, rows.Err()
}

func readQuotaSummary(ctx context.Context, tx *sql.Tx, labels map[string]string, edges []int64) ([]quotaSummary, error) {
	const sec = int64(time.Second)
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=3 FROM sqlite_schema WHERE name IN ('quota_states','usage_runs','quota_history')`).Scan(&present); err != nil {
		return nil, err
	}
	out := []quotaSummary{}
	if !present {
		return out, nil
	}
	start, end := edges[0]*sec, edges[len(edges)-1]*sec
	// An hourly heartbeat expires after 75 minutes. A shutdown or recording
	// pause ends the state sooner, even if the same account returns later.
	var coverage statisticsReport
	if err := coverage.readCoverage(ctx, tx, []int64{edges[0] - int64(poolSampleTTL/time.Second), edges[len(edges)-1]}); err != nil {
		return nil, err
	}
	if len(coverage.Coverage) == 0 {
		return out, nil
	}
	readings, err := lastWeeklyReadings(ctx, tx, start, end)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT account,provider,at_ns,availability,weekly_limit,override_until_ns,weekly_absent_ns,
		lead(at_ns,1,?2) OVER(PARTITION BY account ORDER BY at_ns)
		FROM quota_states WHERE at_ns>=?1 AND at_ns<?2 ORDER BY account,at_ns`, start-int64(poolSampleTTL), end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prev string
	for rows.Next() {
		var key, provider, status string
		var at, until, override, absent int64
		var limit sql.NullFloat64
		if err := rows.Scan(&key, &provider, &at, &status, &limit, &override, &absent, &until); err != nil {
			return nil, err
		}
		switch status {
		case "available", "weekly_only", "weekly", "five_hour", "reserve", "disabled", "unavailable", "unknown":
		default:
			continue
		}
		runs := coverage.Coverage
		i := sort.Search(len(runs), func(i int) bool { return runs[i][1]*sec > at })
		if i == len(runs) || runs[i][0]*sec > at {
			continue
		}
		from := max(start, at)
		until = min(until, at+int64(poolSampleTTL), runs[i][1]*sec)
		if until < from {
			continue
		}
		if key != prev || len(out) == 0 {
			if len(out) >= 10000 {
				return nil, errors.New("too many quota summaries")
			}
			out = append(out, quotaSummary{Account: accountLabel(labels, key), Provider: provider, Seconds: make(map[string]int64), Resets: []quotaResetSummary{}})
			prev = key
		}
		q := &out[len(out)-1]
		if status == "weekly_only" {
			// A missing short-term reading does not invalidate weekly reset data.
			q.Seconds["unknown"] += until - from
		} else {
			q.Seconds[status] += until - from
		}
		if status == "disabled" || status == "unknown" {
			continue
		}
		for len(readings[key]) > 0 && readings[key][0].reset <= until {
			p := readings[key][0]
			readings[key] = readings[key][1:]
			// Use the policy in force immediately before this reset.
			if p.reset < start || p.reset >= end || p.reset <= at || p.observed < runs[i][0]*sec || p.observed <= absent {
				continue
			}
			allowed := 100.0
			if limit.Valid && !sameWindow(stateTime(override), stateTime(p.reset), stateTime(p.observed)) {
				allowed = limit.Float64
			}
			q.Resets = append(q.Resets, quotaResetSummary{p.reset / sec, (p.reset - p.observed + sec - 1) / sec, math.Max(0, allowed-p.used)})
		}
	}
	for i := range out {
		for state, ns := range out[i].Seconds {
			if ns < sec {
				delete(out[i].Seconds, state)
			} else {
				out[i].Seconds[state] = ns / sec
			}
		}
	}
	out = slices.DeleteFunc(out, func(q quotaSummary) bool { return len(q.Seconds) == 0 && len(q.Resets) == 0 })
	return out, rows.Err()
}
