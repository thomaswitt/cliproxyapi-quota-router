package main

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"time"
)

// All comparisons use complete five-minute UTC buckets. A mixed bucket
// proves that some requests still worked. Silence proves neither state.
const warningBuckets int64 = 90 / 5
const recoveryBuckets int64 = int64(fiveHours / (5 * time.Minute))

type warningScore struct {
	Model        string   `json:"model"`
	Incidents    int      `json:"incidents"`
	Warned       int      `json:"warned"`
	Missed       int      `json:"missed"`
	Unclear      int      `json:"unclear"`
	UnknownEnds  int      `json:"unknown_ends"`
	WeeklyOnly   int      `json:"weekly_only"`
	FalseAlarms  int      `json:"false_alarms"`
	Unverified   int      `json:"unverified"`
	StartSamples int      `json:"start_samples"`
	EndSamples   int      `json:"end_samples"`
	Lead         *float64 `json:"median_lead_seconds,omitempty"`
	FirstError   *float64 `json:"median_first_error_seconds,omitempty"`
	StartError   *float64 `json:"median_start_error_seconds,omitempty"`
	EndError     *float64 `json:"median_end_error_seconds,omitempty"`
}

type warningPoint struct {
	observed, start, end int64
}

type warningBin struct {
	success, rejected, unknown bool
	weekly, other, deferred    bool
	forecast, uncertain        bool
	alert                      warningPoint
}

type warningSeries map[int64]warningBin

// One incident lasts until success on the same model. Idle periods within
// it invalidate the end estimate instead of multiplying the incident count.
func (series warningSeries) score(model string, from, until int64, covered map[int64]bool) warningScore {
	score := warningScore{Model: model}
	var leads, initial, starts, ends []float64
	used := map[int64]bool{}
	lower, upper := from-warningBuckets-1, until+recoveryBuckets+1
	for b := lower; b < upper; b++ {
		bin := series[b]
		if !covered[b] || bin.unknown || !bin.rejected || bin.success {
			continue
		}
		end := b + 1
		continuous := true
		weeklyOnly := bin.weekly && !bin.other
		for ; end < upper; end++ {
			next := series[end]
			if !covered[end] || next.unknown || !next.rejected && !next.success {
				continuous = false
			}
			if next.success {
				break
			}
			if next.other {
				weeklyOnly = false
			}
		}
		var first, last warningPoint
		known := true
		for i := max(lower, b-warningBuckets); i < b; i++ {
			w := series[i]
			if !covered[i] || !w.forecast || w.uncertain {
				known = false
			}
			a := w.alert
			if a.observed == 0 || used[i] || !covered[i] {
				continue
			}
			used[i] = true
			// A last-second update can already reflect the first 429s in
			// the preceding, partially successful bucket.
			if a.observed > b*300-300 {
				continue
			}
			if first.observed == 0 {
				first = a
			}
			last = a
		}
		for i := b; i < end; i++ {
			if series[i].alert.observed != 0 {
				used[i] = true
			}
		}
		if b >= from && b < until {
			score.Incidents++
			if weeklyOnly {
				score.WeeklyOnly++
			}
			if !continuous || end == upper {
				score.UnknownEnds++
			}
			switch {
			case !covered[b-1] || !series[b-1].success || series[b-1].unknown:
				score.Unclear++
			case first.observed > 0:
				score.Warned++
				leads = append(leads, float64(b*300-first.observed))
				initial = append(initial, math.Abs(float64(first.start-b*300)))
				starts = append(starts, math.Abs(float64(last.start-b*300)))
				if continuous && end < upper && last.end > last.start {
					ends = append(ends, math.Abs(float64(last.end-end*300)))
				}
			case known:
				score.Missed++
			default:
				score.Unclear++
			}
		}
		b = end - 1
	}
	// A rolling series of warning updates is one alert. A false alarm requires
	// positive evidence of healthy traffic through the last 90-minute horizon.
	for b := lower; b < upper; b++ {
		if series[b].alert.observed == 0 {
			continue
		}
		first, matched := b, used[b]
		for b+1 < upper && series[b+1].alert.observed != 0 {
			b++
			matched = matched || used[b]
		}
		if matched || first < from || first >= until {
			continue
		}
		healthy := true
		for i := first; i <= b+warningBuckets; i++ {
			v := series[i]
			if !covered[i] || !v.success || v.unknown || v.rejected || v.deferred {
				healthy = false
				break
			}
		}
		if healthy {
			score.FalseAlarms++
		} else {
			score.Unverified++
		}
	}
	score.Lead, score.StartError, score.EndError = medianSeconds(leads), medianSeconds(starts), medianSeconds(ends)
	score.FirstError = medianSeconds(initial)
	score.StartSamples, score.EndSamples = len(starts), len(ends)
	return score
}

func warningCoverage(ctx context.Context, tx *sql.Tx, from, until int64) (map[int64]bool, error) {
	const bucket = int64(5 * time.Minute)
	rows, err := tx.QueryContext(ctx, `SELECT max(started_ns,?1),min(through_ns,?2)
  FROM usage_runs WHERE through_ns>?1 AND started_ns<?2 AND request_tracking=1 AND dropped=0 ORDER BY started_ns`, from*bucket, until*bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	covered := map[int64]bool{}
	var start, end int64
	for rows.Next() {
		var a, z int64
		if err := rows.Scan(&a, &z); err != nil {
			return nil, err
		}
		if a-end >= int64(time.Second) {
			start = a
		}
		end = max(end, z)
		for b := (start + bucket - 1) / bucket; b < end/bucket; b++ {
			covered[b] = true
		}
		start = max(start, end/bucket*bucket)
	}
	return covered, rows.Err()
}

func (p *pacingReport) readWarnings(ctx context.Context, tx *sql.Tx, q statisticsQuery) error {
	var ready, hasEnd bool
	if err := tx.QueryRowContext(ctx, `SELECT
  (SELECT count(*)=2 FROM sqlite_schema WHERE name IN ('routing_5m','usage_runs')) AND
  EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='request_tracking'),
  EXISTS(SELECT 1 FROM sqlite_schema WHERE name='pacing_gap_ends')`).Scan(&ready, &hasEnd); err != nil || !ready {
		return err
	}
	from, until := q.Edges[0]/300, q.Edges[len(q.Edges)-1]/300
	lo, hi := from-warningBuckets-1, until+recoveryBuckets+1
	covered, err := warningCoverage(ctx, tx, lo, hi)
	if err != nil || len(covered) == 0 {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT model,bucket,
  max(detail IN ('succeeded','succeeded_after_gate')),max(detail IN ('weekly_reserve_429','weekly_exhausted_429')),
  max(detail IN ('pacing_429','five_hour_429','other_429')),max(detail='unknown')
  FROM routing_5m WHERE bucket>=?1 AND bucket<?2 AND provider='claude' AND kind='request_outcome' AND events>0 AND (?3='' OR model=?3)
  GROUP BY model,bucket`, lo, hi, q.Model)
	if err != nil {
		return err
	}
	defer rows.Close()
	models := map[string]warningSeries{}
	var names []string
	for rows.Next() {
		var model string
		var b int64
		var point warningBin
		if err := rows.Scan(&model, &b, &point.success, &point.weekly, &point.other, &point.unknown); err != nil {
			return err
		}
		point.rejected = point.weekly || point.other
		if !pacingModel(model) {
			continue
		}
		if models[model] == nil {
			models[model] = warningSeries{}
			names = append(names, model)
		}
		models[model][b] = point
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	delays, err := tx.QueryContext(ctx, `SELECT model,bucket FROM worker_pacing_5m
		WHERE bucket>=?1 AND bucket<?2 AND (?3='' OR model=?3) AND deferred>0 AND mode='active'`, lo, hi, q.Model)
	if err != nil {
		return err
	}
	defer delays.Close()
	for delays.Next() {
		var model string
		var b int64
		if err := delays.Scan(&model, &b); err != nil {
			return err
		}
		if series := models[model]; series != nil {
			bin := series[b]
			bin.deferred = true
			series[b] = bin
		}
	}
	if err := delays.Err(); err != nil {
		return err
	}
	end, join := "0", ""
	if hasEnd {
		end, join = "coalesce(gap_end,0)", " LEFT JOIN pacing_gap_ends USING(observed_at,model)"
	}
	forecasts, err := tx.QueryContext(ctx, `SELECT model,bucket,quality,action,reason,observed_at,gap_at,`+end+
		` FROM pacing_5m`+join+` WHERE bucket>=?1 AND bucket<?2 AND (?3='' OR model=?3)`, lo, hi, q.Model)
	if err != nil {
		return err
	}
	defer forecasts.Close()
	for forecasts.Next() {
		var model, quality, action, reason string
		var b int64
		var a warningPoint
		if err := forecasts.Scan(&model, &b, &quality, &action, &reason, &a.observed, &a.start, &a.end); err != nil {
			return err
		}
		series := models[model]
		if series == nil {
			continue
		}
		bin := series[b]
		bin.forecast = bin.forecast || quality == "forecast"
		bin.uncertain = bin.uncertain || quality != "forecast"
		if quality == "forecast" && action == "reduce" && reason == "risk" && a.start > a.observed && a.start <= a.observed+warningBuckets*300 && a.observed > bin.alert.observed {
			bin.alert = a
		}
		series[b] = bin
	}
	if err := forecasts.Err(); err != nil {
		return err
	}
	slices.Sort(names)
	for _, model := range names {
		s := models[model].score(model, from, until, covered)
		if s.Incidents+s.FalseAlarms+s.Unverified > 0 {
			p.Warnings = append(p.Warnings, s)
		}
	}
	return nil
}
