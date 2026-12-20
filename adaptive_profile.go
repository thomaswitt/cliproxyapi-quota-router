package main

import (
	"database/sql"
	"maps"
	"slices"
	"sort"
	"time"
)

// One UTC profile for Monday–Friday and one for Saturday and Sunday.
type adaptiveProfile [2]demandProfile

func adaptiveDay(at time.Time) int {
	switch at.UTC().Weekday() {
	case time.Saturday, time.Sunday:
		return 1
	}
	return 0
}

func (a *adaptiveProfile) observe(from, to time.Time, pace float64) {
	for from.Before(to) {
		end := from.Truncate(24 * time.Hour).Add(24 * time.Hour)
		if end.After(to) {
			end = to
		}
		a[adaptiveDay(from)].observe(from, end, pace)
		from = end
	}
}

func (a adaptiveProfile) rate(at time.Time) (float64, bool) {
	d, hour := &a[adaptiveDay(at)], at.UTC().Hour()
	if d.elapsed[hour] < 2*time.Hour {
		return 0, false
	}
	return d.spent[hour] / d.elapsed[hour].Hours(), true
}

// Train on connected stretches of known pool policy and logging coverage.
// Slice each series *before* estimating rates so a change during an outage
// cannot be spread over the surrounding, measured time.
func learnAdaptive(tx *sql.Tx, p poolReading) (adaptiveProfile, error) {
	var a adaptiveProfile
	if p.plan == nil || len(p.plan.members) == 0 {
		return a, nil
	}
	since := p.at.Add(-4 * week)
	start := since.Add(-poolMaxGap)
	h := newQuotaHistory()
	h.policies = make(map[string][]capacityPolicy)
	edges, err := h.adaptivePeriods(tx, p, start)
	if err != nil || len(edges) == 0 {
		return a, err
	}
	series, err := adaptiveSeries(tx, p, start)
	if err != nil {
		return a, err
	}
	var from time.Time
	valid := 0
	for _, ns := range slices.Sorted(maps.Keys(edges)) {
		valid += edges[ns]
		if valid == len(p.plan.members) {
			if from.IsZero() {
				from = stateTime(ns)
			}
			continue
		}
		if from.IsZero() {
			continue
		}
		until := stateTime(ns)
		for _, m := range p.plan.members {
			s := series[m.key]
			i := sort.Search(len(s), func(i int) bool { return !s[i].At.Before(from) })
			j := sort.Search(len(s), func(i int) bool { return s[i].At.After(until) })
			h.series[seriesKey{m.key, "weekly"}] = adaptivePoints(s[i:j], until)
		}
		if from.Before(since) {
			from = since
		}
		h.sweepDemand(p.plan.members, from, until, a.observe)
		from = time.Time{}
	}
	return a, nil
}

// A confirmed 100% reading fixes consumption at zero until that reset, even
// in an earlier week. Close the interval in memory only. Any contradictory
// earlier observation takes precedence over this inference.
func adaptivePoints(points []quotaPoint, until time.Time) []quotaPoint {
	var out []quotaPoint
	start := 0
	for i, q := range points {
		if q.Used != 100 || q.Reset.Sub(q.At) > week+time.Minute ||
			i+1 < len(points) && points[i+1].At.Before(q.Reset) {
			continue
		}
		end := q.Reset.Add(-time.Nanosecond)
		if until.Before(end) {
			end = until
		}
		if end.After(q.At) {
			q.At = end
			out = append(out, points[start:i+1]...)
			out = append(out, q)
			start = i + 1
		}
	}
	if start == 0 {
		return points
	}
	return append(out, points[start:]...)
}

func adaptiveSeries(tx *sql.Tx, p poolReading, start time.Time) (map[string][]quotaPoint, error) {
	rows, err := tx.Query(`SELECT account, observed_ns, reset_ns, used FROM quota_history
		WHERE bucket BETWEEN ? AND ? AND window='weekly' AND observed_ns>=? AND observed_ns<?
		ORDER BY bucket, observed_ns`, historyBucket(start), historyBucket(p.at), start.UnixNano(), p.at.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := make(map[string][]quotaPoint)
	for rows.Next() {
		var q quotaPoint
		var at, reset int64
		if err := rows.Scan(&q.Account, &at, &reset, &q.Used); err != nil {
			return nil, err
		}
		if p.plan.Windows[q.Account] == nil {
			continue
		}
		q.Window, q.At, q.Reset = "weekly", stateTime(at), stateTime(reset)
		series[q.Account] = append(series[q.Account], q)
	}
	return series, rows.Err()
}

// Compare writer boundaries before rounding timestamps. Forecast training
// requires uninterrupted recording, while plan estimates tolerate hot reloads.
func recordingRuns(tx *sql.Tx, start, end time.Time, maxGap time.Duration) ([][2]int64, error) {
	rows, err := tx.Query(`SELECT started_ns,through_ns FROM usage_runs
		WHERE through_ns>? AND started_ns<? AND through_ns>started_ns ORDER BY started_ns`,
		start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs [][2]int64
	for rows.Next() {
		var run [2]int64
		if err := rows.Scan(&run[0], &run[1]); err != nil {
			return nil, err
		}
		if n := len(runs); n > 0 && run[0]-runs[n-1][1] <= int64(maxGap) {
			runs[n-1][1] = max(runs[n-1][1], run[1])
		} else {
			runs = append(runs, run)
		}
	}
	return runs, rows.Err()
}

// Heartbeats expire after 75 minutes or at the end of their recording run.
// Each current member contributes one vote over its valid spans. An additional
// active member makes historical pool demand incomparable with today's mix.
func (h *quotaHistory) adaptivePeriods(tx *sql.Tx, p poolReading, start time.Time) (map[int64]int, error) {
	runs, err := recordingRuns(tx, start, p.at, 0)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	rows, err := tx.Query(`SELECT account,at_ns,coalesce(weekly_limit,100),override_until_ns,weight,
			CASE WHEN disabled THEN 'disabled' ELSE availability END,
			lead(at_ns,1,?2) OVER(PARTITION BY account ORDER BY at_ns)
		FROM quota_states WHERE provider=?3 AND at_ns>=?1 AND at_ns<?2
		ORDER BY account,at_ns`, start.Add(-poolSampleTTL).UnixNano(), p.at.UnixNano(), p.provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges := make(map[int64]int)
	for rows.Next() {
		var key, state string
		var policy capacityPolicy
		var weight int
		var end int64
		if err := rows.Scan(&key, &policy.at, &policy.limit, &policy.override, &weight, &state, &end); err != nil {
			return nil, err
		}
		if state == "disabled" || state == "removed" || policy.limit == 0 && policy.override <= policy.at {
			continue
		}
		i := sort.Search(len(runs), func(i int) bool { return runs[i][1] > policy.at })
		if i == len(runs) || runs[i][0] > policy.at {
			continue
		}
		end = min(end, policy.at+int64(poolSampleTTL), runs[i][1])
		delta := 1
		if w := p.plan.Windows[key]; w == nil {
			delta = -1
		} else {
			if len(p.plan.members) > 1 && weight != w.Weight {
				continue
			}
			switch state {
			case "available", "weekly_only", "reserve":
			case "five_hour", "weekly":
				policy.limit, policy.override = 0, 0
			default:
				continue
			}
			list := h.policies[key]
			if n := len(list); n == 0 || list[n-1].limit != policy.limit || list[n-1].override != policy.override {
				h.policies[key] = append(list, policy)
			}
		}
		edges[policy.at] += delta
		if edges[policy.at] == 0 {
			delete(edges, policy.at)
		}
		edges[end] -= delta
	}
	return edges, rows.Err()
}
