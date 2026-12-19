package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	calibrationPeriod  = 14 * 24 * time.Hour
	calibrationMinimum = 3
)

type teamCalibration struct {
	Applied     bool      `json:"applied"`
	Weight      float64   `json:"weight"`
	TeamWindows int       `json:"team_windows"`
	MaxWindows  int       `json:"max_windows"`
	At          time.Time `json:"at,omitzero"`
}

func (h *quotaHistory) teamWeights(now time.Time) teamCalibration {
	if h.team.At.IsZero() || now.Before(h.team.At) || now.Sub(h.team.At) > 2*time.Hour {
		return teamCalibration{Weight: 5}
	}
	return h.team
}

// Decode the literal table only. Unknown models disqualify an interval.
func claudeRateTable() (map[string][5]float64, error) {
	src, err := assets.ReadFile("web/pricing.js")
	if err != nil {
		return nil, err
	}
	_, raw, ok := bytes.Cut(src, []byte("const claudePrices = "))
	if !ok {
		return nil, errors.New("missing Claude rates")
	}
	var rows [][]any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&rows); err != nil {
		return nil, err
	}
	out := make(map[string][5]float64)
	for _, row := range rows {
		if len(row) != 6 {
			return nil, errors.New("invalid rate table")
		}
		models, _ := row[0].(string)
		var rates [5]float64
		for i := range rates {
			n, ok := row[i+1].(float64)
			if !ok || n <= 0 {
				return nil, errors.New("invalid rate")
			}
			rates[i] = n
		}
		for _, model := range strings.Fields(models) {
			out[model] = rates
		}
	}
	return out, nil
}

// Match one complete usage bucket to its bounding quota readings. Ignore
// incomplete windows of observation, tier changes and long idle samples.
// Collapse reset timestamps that differ only by header rounding.
const calibrationSQL = `
WITH policies AS (
 SELECT account,at_ns,lead(at_ns,1,?2) OVER(PARTITION BY account ORDER BY at_ns) AS until_ns,
 plan,weight,disabled,availability FROM quota_states WHERE at_ns BETWEEN ?1 AND ?2 AND provider='claude'
), samples AS (
 SELECT account,bucket,observed_ns,reset_ns,used,
 row_number() OVER(PARTITION BY account,bucket ORDER BY observed_ns DESC,reset_ns DESC) AS position
 FROM quota_history WHERE window='five_hour' AND bucket BETWEEN ?3-1 AND ?4-1
)
SELECT b.account,b.bucket,b.reset_ns,b.used-a.used,p.weight,u.model,u.success,u.failed,u.missing_tokens,
 u.unitemized,u.cached_tokens,u.input_tokens,u.output_tokens,u.cache_read_tokens+u.extra_read_tokens,
 u.cache_creation_tokens+u.extra_write_tokens,u.cache_creation_5m_tokens,u.cache_creation_1h_tokens
 FROM samples b JOIN samples a ON a.account=b.account AND a.bucket=b.bucket-1
 JOIN policies p ON p.account=b.account AND p.at_ns<=a.observed_ns AND p.until_ns>=b.observed_ns
 JOIN usage_5m u ON u.bucket=b.bucket AND u.account=b.account AND u.provider='claude'
 WHERE a.position=1 AND b.position=1 AND p.disabled=0 AND p.availability NOT IN ('removed','disabled','unknown')
 AND (p.plan,p.weight) IN (('Team',5),('Max 20x',20))
 AND b.observed_ns-p.at_ns<=?5 AND abs(a.reset_ns-b.reset_ns)<=1000000000
 AND a.reset_ns>b.observed_ns AND a.used<=b.used AND a.used<100
 AND a.observed_ns>=b.bucket*300000000000-30000000000
 AND b.observed_ns>=(b.bucket+1)*300000000000-30000000000
 ORDER BY b.account,b.bucket`

type calibrationBucket struct {
	key            string
	bucket, reset  int64
	weight         int
	delta, cost    float64
	total, missing int64
	invalid        bool
}

type calibrationSample struct {
	key          string
	weight       int
	reset        int64
	points, cost float64
	buckets      int
}

func readTeamCalibration(ctx context.Context, db *sql.DB, now time.Time) (teamCalibration, error) {
	prices, err := claudeRateTable()
	if err != nil {
		return teamCalibration{}, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return teamCalibration{}, err
	}
	defer tx.Rollback()
	start := now.Add(-calibrationPeriod)
	runs, err := equivalentRuns(ctx, tx, start, now)
	if err != nil {
		return teamCalibration{}, err
	}
	rows, err := tx.QueryContext(ctx, calibrationSQL, start.Add(-poolSampleTTL).UnixNano(), now.UnixNano(), historyBucket(start), historyBucket(now), int64(poolSampleTTL))
	if err != nil {
		return teamCalibration{}, err
	}
	defer rows.Close()
	var samples []calibrationSample
	var current calibrationBucket
	finish := func(b calibrationBucket) {
		if b.key == "" || b.invalid || b.cost <= 0 || b.missing*100 > b.total*2 {
			return
		}
		from := b.bucket * int64(5*time.Minute)
		i := sort.Search(len(runs), func(i int) bool { return runs[i][1] > from })
		if i >= len(runs) || runs[i][0] > from || runs[i][1] < from+int64(5*time.Minute) {
			return
		}
		if n := len(samples); n == 0 || samples[n-1].key != b.key || time.Duration(samples[n-1].reset-b.reset).Abs() > time.Second {
			samples = append(samples, calibrationSample{key: b.key, reset: b.reset, weight: b.weight})
		}
		s := &samples[len(samples)-1]
		if s.weight != b.weight {
			s.weight = 0
		}
		s.cost += b.cost
		s.points += b.delta
		s.buckets++
	}
	for rows.Next() {
		var b calibrationBucket
		var model string
		var success, failed, missing, unitemized, cached int64
		var input, output, read, write, short, long float64
		if err := rows.Scan(&b.key, &b.bucket, &b.reset, &b.delta, &b.weight, &model, &success, &failed, &missing, &unitemized, &cached,
			&input, &output, &read, &write, &short, &long); err != nil {
			return teamCalibration{}, err
		}
		if b.key != current.key || b.bucket != current.bucket {
			finish(current)
			current = b
		}
		r, ok := prices[model]
		if write == 0 {
			write = short + long
		}
		cost := input*r[0] + output*r[1] + read*r[2] + (write-long)*r[3] + long*r[4]
		if !ok || unitemized > 0 || short+long > write || missing > failed || (success > 0 && cost <= 0) ||
			(cached > 0 && read+write == 0) {
			current.invalid = true
		}
		current.total += success + failed
		current.missing += missing
		current.cost += cost
	}
	if err := rows.Err(); err != nil {
		return teamCalibration{}, err
	}
	finish(current)
	return calibrateTeam(samples, now), nil
}

// Use one vote per account-window, independent of how busy its account was.
// This estimates relative short-window capacity, never a new weekly entitlement.
func calibrateTeam(samples []calibrationSample, now time.Time) teamCalibration {
	var team, baseline []float64
	for _, s := range samples {
		if s.buckets < 3 || s.points < 40 || s.points > 100 || s.cost <= 0 {
			continue
		}
		switch s.weight {
		case 5:
			team = append(team, s.cost/s.points)
		case 20:
			baseline = append(baseline, s.cost/s.points)
		}
	}
	c := teamCalibration{At: now.UTC(), TeamWindows: len(team), MaxWindows: len(baseline), Weight: 5}
	if len(team) < calibrationMinimum || len(baseline) < calibrationMinimum {
		return c
	}
	stableMedian := func(values []float64) float64 {
		slices.Sort(values)
		m := (values[(len(values)-1)/2] + values[len(values)/2]) / 2
		var close int
		for _, v := range values {
			if math.Abs(v-m) <= m*.25 {
				close++
			}
		}
		if close*3 < len(values)*2 {
			return 0
		}
		return m
	}
	t, m := stableMedian(team), stableMedian(baseline)
	if t > 0 && m > 0 && t <= m && t >= m/20 {
		c.Weight = math.Round(200*t/m) / 10
		c.Applied = true
	}
	return c
}
