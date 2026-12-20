package main

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"time"
)

const warningHorizon = 24 * 3600

type outageScore struct {
	Provider    string        `json:"provider"`
	Warned      int           `json:"warned"`
	Missed      int           `json:"missed"`
	FalseAlarms int           `json:"false_alarms"`
	Optimistic  int           `json:"optimistic"`
	Pessimistic int           `json:"pessimistic"`
	MAE         float64       `json:"mae_seconds"`
	Lead        float64       `json:"lead_seconds"`
	Recent      []outageEvent `json:"recent"`
}

type outageEvent struct {
	Warning   int64 `json:"warning,omitempty"`
	Projected int64 `json:"projected,omitempty"`
	GapEnd    int64 `json:"gap_end,omitempty"`
	Start     int64 `json:"start,omitempty"`
	Through   int64 `json:"through,omitempty"`
	Recovered bool  `json:"recovered,omitempty"`
}

type outageForecast struct {
	at, start, end int64
	accounts       int
}

// Keep the membership and policy at the time of each observation. A pool
// becoming empty because an account was disabled isn't a forecasting error.
type outageMember struct {
	policy capacityPolicy
	plan   quotaPlan
	rank   int
	state  string
	until  int64
}

type poolInterval struct {
	from, until          int64
	accounts, generation int
	empty                bool
}

func (i poolInterval) follows(prev poolInterval) bool {
	return prev.until == i.from && prev.generation == i.generation
}

type poolTimeline struct {
	members    map[string]outageMember
	at         int64
	generation int
	intervals  []poolInterval
}

// A weekly outage needs positive evidence on every eligible account.
// A five-hour block or an unavailable provider alone proves neither outcome.
func (t *poolTimeline) advance(until int64) {
	p := poolInterval{from: t.at, until: until, accounts: len(t.members), generation: t.generation}
	t.at = until
	if p.from >= p.until || p.accounts == 0 {
		return
	}
	blocked, available := 0, false
	for _, m := range t.members {
		p.until = min(p.until, m.until)
		switch m.state {
		case "reserve", "weekly":
			blocked++
		case "available", "weekly_only":
			available = true
		}
	}
	p.empty = blocked == p.accounts
	if p.until <= p.from || !available && !p.empty {
		return
	}
	if n := len(t.intervals); n > 0 {
		prev := &t.intervals[n-1]
		if p.follows(*prev) && prev.empty == p.empty {
			prev.until = p.until
			return
		}
	}
	t.intervals = append(t.intervals, p)
}

func (t *poolTimeline) update(key string, m outageMember) {
	prev, ok := t.members[key]
	if m.state == "removed" || m.state == "disabled" || m.policy.limit == 0 && m.policy.override <= t.at {
		if ok {
			delete(t.members, key)
			t.generation++
		}
		return
	}
	if !ok || prev.policy != m.policy || prev.rank != m.rank || prev.plan != m.plan {
		t.generation++
	}
	t.members[key] = m
}

// Use transitions instead of inferring the time of a gap from two hourly
// balances. Stop at a recording break or an overdue inventory heartbeat.
func poolIntervals(ctx context.Context, tx *sql.Tx, provider string, runs [][2]int64) ([]poolInterval, error) {
	const sec = int64(time.Second)
	rows, err := tx.QueryContext(ctx, `SELECT account,at_ns,priority,plan,weight,availability,
		coalesce(weekly_limit,100),override_until_ns,weekly_block_ns FROM quota_states
		WHERE provider=? AND at_ns>=? AND at_ns<? ORDER BY at_ns`, provider, runs[0][0]*sec, runs[len(runs)-1][1]*sec)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	t := poolTimeline{members: map[string]outageMember{}}
	for rows.Next() {
		var key string
		var m outageMember
		var at, blocked, override int64
		if err := rows.Scan(&key, &at, &m.rank, &m.plan.Name, &m.plan.Weight, &m.state, &m.policy.limit, &override, &blocked); err != nil {
			return nil, err
		}
		at /= sec
		for at >= runs[0][1] {
			t.advance(runs[0][1])
			clear(t.members)
			t.generation++
			runs = runs[1:]
		}
		if at < runs[0][0] {
			continue
		}
		t.advance(at)
		m.until = at + int64(poolSampleTTL/time.Second)
		if blocked > 0 {
			m.until = min(m.until, blocked/sec)
		}
		if override/sec > at {
			m.policy.override = override / sec
			m.until = min(m.until, m.policy.override)
		}
		t.update(key, m)
	}
	t.advance(runs[0][1])
	return t.intervals, rows.Err()
}

// Match the first 24-hour warning to the next observed gap, once per
// episode. A false alarm requires 24 complete hours without a gap.
func scoreOutages(provider string, periods []poolInterval, forecasts []outageForecast, lo int64) outageScore {
	s := outageScore{Provider: provider}
	for i, p := range periods {
		if p.empty {
			continue
		}
		hasGap := i+1 < len(periods) && periods[i+1].follows(p) && periods[i+1].empty
		var event outageEvent
		var eligible bool
		var suppressUntil int64
		for len(forecasts) > 0 && forecasts[0].at < p.until {
			f := forecasts[0]
			forecasts = forecasts[1:]
			if f.at < p.from || f.accounts != p.accounts {
				continue
			}
			deadline := f.at + warningHorizon
			warned := f.start >= f.at && f.start <= deadline
			if deadline < p.until {
				if warned && deadline >= lo && f.at >= suppressUntil {
					s.FalseAlarms++
					s.Recent = append(s.Recent, outageEvent{Warning: f.at, Projected: f.start, GapEnd: f.end})
					suppressUntil = deadline
				}
				continue
			}
			if hasGap && p.until >= lo {
				eligible = true
				if warned && event.Warning == 0 {
					event = outageEvent{Warning: f.at, Projected: f.start, GapEnd: f.end}
				}
			}
		}
		if !eligible {
			continue
		}
		gap := periods[i+1]
		event.Start, event.Through = gap.from, gap.until
		event.Recovered = i+2 < len(periods) && periods[i+2].follows(gap) && !periods[i+2].empty
		s.Recent = append(s.Recent, event)
		if event.Warning == 0 {
			s.Missed++
			continue
		}
		s.Warned++
		s.MAE += math.Abs(float64(event.Projected - event.Start))
		s.Lead += float64(event.Start - event.Warning)
		if event.Projected > event.Start {
			s.Optimistic++
		} else if event.Projected < event.Start {
			s.Pessimistic++
		}
	}
	if s.Warned > 0 {
		s.MAE /= float64(s.Warned)
		s.Lead /= float64(s.Warned)
	}
	slices.Reverse(s.Recent)
	s.Recent = s.Recent[:min(len(s.Recent), 10)]
	return s
}

func (s *statisticsReport) readOutages(ctx context.Context, tx *sql.Tx, lo, hi int64, provider string) error {
	var present, hasEnd bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=2,
		EXISTS(SELECT 1 FROM pragma_table_info('pool_forecasts') WHERE name='gap_end')
		FROM sqlite_schema WHERE name IN ('quota_states','usage_runs')`).Scan(&present, &hasEnd); err != nil || !present {
		return err
	}
	// A warning issued yesterday can predict today's first outage.
	var coverage statisticsReport
	since := lo - warningHorizon
	if err := coverage.readCoverage(ctx, tx, []int64{since - int64(poolSampleTTL/time.Second), hi}); err != nil || len(coverage.Coverage) == 0 {
		return err
	}
	end := "0"
	if hasEnd {
		end = "coalesce(p.gap_end,0)"
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.provider,p.at,p.accounts,coalesce(p.empty_at,0),`+end+`
		FROM pool_forecasts p JOIN capacity_forecasts c USING(hour,provider)
		WHERE c.horizon=24 AND p.rate>0 AND p.remaining>0 AND p.hour BETWEEN ?1/3600 AND ?2/3600
		AND p.at>=?1 AND p.at<?2 AND (?3='' OR p.provider=?3) ORDER BY p.at`, since, hi, provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	forecasts := map[string][]outageForecast{}
	for rows.Next() {
		var name string
		var f outageForecast
		if err := rows.Scan(&name, &f.at, &f.accounts, &f.start, &f.end); err != nil {
			return err
		}
		forecasts[name] = append(forecasts[name], f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, name := range []string{"claude", "codex"} {
		if len(forecasts[name]) == 0 {
			continue
		}
		periods, err := poolIntervals(ctx, tx, name, coverage.Coverage)
		if err != nil {
			return err
		}
		s.OutageScores = append(s.OutageScores, scoreOutages(name, periods, forecasts[name], lo))
	}
	return nil
}
