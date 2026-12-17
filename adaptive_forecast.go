package main

import (
	"context"
	"database/sql"
	"slices"
	"time"
)

// Use the same initial balances, spending order and renewals for both methods.
// Only the time profile can differ. This projection stays in the history writer.
func (p *capacityPlan) adaptiveProjection(profile adaptiveProfile) capacityPlan {
	candidate := p.scenario()
	candidate.End = p.Start.Add(24 * time.Hour)
	candidate.project(slices.Clone(p.members), func(at time.Time) float64 {
		if rate, covered := profile.rate(at); covered {
			return rate
		}
		return p.rate(at)
	}, nil, false)
	return candidate
}

// The first snapshot of the hour can arrive after the hour boundary.
func adaptiveCoverage(profile adaptiveProfile, from, to time.Time) float64 {
	var covered time.Duration
	for at := from; at.Before(to); {
		end := at.Truncate(time.Hour).Add(time.Hour)
		if end.After(to) {
			end = to
		}
		if _, ok := profile.rate(at); ok {
			covered += end.Sub(at)
		}
		at = end
	}
	return float64(covered) / float64(to.Sub(from))
}

type adaptiveScore struct {
	Provider      string  `json:"provider"`
	Hours         int     `json:"hours"`
	Period        string  `json:"period"`
	Samples       int     `json:"samples"`
	BaselineMAE   float64 `json:"baseline_mae"`
	CandidateMAE  float64 `json:"candidate_mae"`
	BaselineBias  float64 `json:"baseline_bias"`
	CandidateBias float64 `json:"candidate_bias"`
	Coverage      float64 `json:"coverage"`
	FirstAt       int64   `json:"first_at"`
	LastAt        int64   `json:"last_at"`
}

func (s *statisticsReport) readAdaptive(ctx context.Context, tx *sql.Tx, lo, hi int64, provider string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='adaptive_forecasts')").Scan(&exists); err != nil || !exists {
		return err
	}
	for i := range s.PoolHistory {
		f := &s.PoolHistory[i]
		if err := tx.QueryRowContext(ctx, "SELECT coverage FROM adaptive_forecasts WHERE hour=? AND provider=? AND horizon=24", f.At/3600, f.Provider).Scan(&f.AdaptiveCoverage); err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	// Both errors use exactly the same observation. A missing projection
	// (including a target near a reset) excludes the pair from both means.
	rows, err := tx.QueryContext(ctx, `WITH pairs AS (
		SELECT p.provider, c.horizon, p.at,
			CASE WHEN strftime('%w',p.at,'unixepoch') IN ('0','6') THEN 'weekend' ELSE 'weekday' END AS period,
			a.remaining-c.projected AS base, a.remaining-d.projected AS candidate, d.coverage
		FROM pool_forecasts p
		JOIN capacity_forecasts c USING (hour,provider)
		JOIN adaptive_forecasts d USING (hour,provider,horizon)
		JOIN pool_forecasts a ON a.hour=p.hour+c.horizon AND a.provider=p.provider AND a.mix=p.mix
		WHERE p.hour BETWEEN ?1/3600 AND ?2/3600 AND p.at>=?1 AND a.at<?2
		AND p.rate>0 AND c.projected IS NOT NULL AND d.projected IS NOT NULL
		AND abs(a.at-p.at-c.horizon*3600)<=300 AND (?3='' OR p.provider=?3)
	), periods AS (
		SELECT * FROM pairs UNION ALL
		SELECT provider,horizon,at,'all',base,candidate,coverage FROM pairs
	)
	SELECT provider,horizon,period,count(*),avg(abs(base)),avg(abs(candidate)),avg(base),avg(candidate),
		avg(coverage),min(at),max(at) FROM periods
	GROUP BY provider,horizon,period ORDER BY provider,horizon,period`, lo, hi, provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var score adaptiveScore
		if err := rows.Scan(&score.Provider, &score.Hours, &score.Period, &score.Samples,
			&score.BaselineMAE, &score.CandidateMAE, &score.BaselineBias, &score.CandidateBias,
			&score.Coverage, &score.FirstAt, &score.LastAt); err != nil {
			return err
		}
		s.AdaptiveScores = append(s.AdaptiveScores, score)
	}
	return rows.Err()
}
