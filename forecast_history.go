package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// A pool observation is recorded independently of the browser. The mix
// digest prevents comparisons across plan, membership, priority or reserve changes.
const forecastSchema = `
CREATE TABLE IF NOT EXISTS pool_forecasts (
 hour INTEGER NOT NULL, provider TEXT NOT NULL, at INTEGER NOT NULL,
 version TEXT NOT NULL, mix BLOB NOT NULL, accounts INTEGER NOT NULL,
 observed_seconds INTEGER NOT NULL, remaining REAL NOT NULL, rate REAL NOT NULL,
 next_reset INTEGER NOT NULL, empty_at INTEGER, oldest_age INTEGER NOT NULL, gap_end INTEGER,
 PRIMARY KEY(hour,provider)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS capacity_forecasts (
 hour INTEGER NOT NULL, provider TEXT NOT NULL, horizon INTEGER NOT NULL,
 mode TEXT NOT NULL, projected REAL,
 PRIMARY KEY(hour,provider,horizon)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS adaptive_forecasts (
 hour INTEGER NOT NULL, provider TEXT NOT NULL, horizon INTEGER NOT NULL,
 projected REAL, coverage REAL NOT NULL,
 PRIMARY KEY(hour,provider,horizon)
) WITHOUT ROWID;`

type poolReading struct {
	provider         string
	at, reset, empty time.Time
	observed, oldest int64
	accounts         int
	remaining, rate  float64
	mix              [32]byte
	plan             *capacityPlan
}

// Caller holds r.mu. Collect only providers for which the reported balances
// can be combined. Never silently assume equal tiers or treat missing as zero.
func (r *router) poolReadings(now time.Time) []poolReading {
	if !r.inventoryReady || !r.config.HistoryEnabled {
		return nil
	}
	var members []row
	for _, a := range r.inventory {
		rr := r.forecastRowLocked(a, now)
		if rr.inPool() {
			members = append(members, rr)
		}
	}
	sort.Slice(members, func(i, j int) bool { return members[i].ID < members[j].ID })
	h := r.trends
	if !h.resumedAt.IsZero() {
		h.series = make(map[seriesKey][]quotaPoint)
		for k, series := range r.trends.series {
			i := sort.Search(len(series), func(i int) bool { return !series[i].At.Before(h.resumedAt) })
			h.series[k] = series[i:]
		}
	}
	h.setPoolRates(members, now)
	var out []poolReading
next:
	for provider, group := range poolGroups(members) {
		for _, m := range group {
			if m.Current != nil && m.Current.At.Before(h.resumedAt) {
				continue next
			}
		}
		if p, ok := projectPool(provider, group, now); ok && p.observed >= 600 {
			if plan := planCapacity(&h, group, now); plan != nil {
				p.plan = plan
				p.observed = int64(plan.ObservedHours * 3600)
				p.rate = plan.DemandPerDay / 24
				if len(plan.Gaps) > 0 {
					p.empty = plan.Gaps[0].Start
				}
			}
			out = append(out, p)
		}
	}
	return out
}

// A balance without a shared demand profile can still score an earlier
// prediction. Leave rate and empty unset until the simulation supplies them.
func projectPool(provider string, members []row, now time.Time) (poolReading, bool) {
	p := poolReading{provider: provider, accounts: len(members), at: now}
	hash := sha256.New()
	var total float64
	for _, m := range members {
		w := m.poolBalance(now)
		if w == nil {
			return poolReading{}, false
		}
		weight := float64(m.Plan.Weight)
		if len(members) == 1 {
			weight = 1
		}
		if weight <= 0 {
			return poolReading{}, false
		}
		limit := 100.0
		if m.Policy.Limit != nil {
			limit = *m.Policy.Limit
		}
		fmt.Fprintf(hash, "%s/%s/%d/%d/%g/%t;", accountKey(m.account), m.Plan.Name, m.Plan.Weight, m.Priority, limit, m.Override)
		if m.Override {
			limit = 100
		}
		total += weight
		p.remaining += weight * max(0, limit-w.Used)
		p.observed = max(p.observed, m.Forecast.PoolSeconds)
		p.oldest = max(p.oldest, int64(now.Sub(w.At)/time.Second))
		if p.reset.IsZero() || w.Reset.Before(p.reset) {
			p.reset = w.Reset
		}
	}
	if total == 0 {
		return poolReading{}, false
	}
	copy(p.mix[:], hash.Sum(nil))
	p.remaining /= total
	return p, true
}

func (s *historyStore) savePools(readings []poolReading, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff := now.Add(-storeRetention).Unix() / 3600
	if _, err := tx.Exec("DELETE FROM adaptive_forecasts WHERE hour<?", cutoff); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM capacity_forecasts WHERE hour<?", cutoff); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM pool_forecasts WHERE hour<?", cutoff); err != nil {
		return err
	}
	for _, p := range readings {
		var empty, gapEnd any
		if !p.empty.IsZero() {
			empty = p.empty.Unix()
			// A gap reaching the seven-day horizon has no known end.
			if p.plan != nil && len(p.plan.Gaps) > 0 && p.plan.Gaps[0].End.Before(p.plan.End) {
				gapEnd = p.plan.Gaps[0].End.Unix()
			}
		}
		result, err := tx.Exec(`INSERT INTO pool_forecasts
   (hour,provider,at,version,mix,accounts,observed_seconds,remaining,rate,next_reset,empty_at,oldest_age,gap_end)
   SELECT ?,?,?,?,?,?,?,?,?,?,?,?,? WHERE ? > 0 OR EXISTS (SELECT 1 FROM usage_5m WHERE provider=?)
   ON CONFLICT(hour,provider) DO NOTHING`,
			p.at.Unix()/3600, p.provider, p.at.Unix(), pluginVersion, p.mix[:], p.accounts, p.observed, p.remaining, p.rate, p.reset.Unix(), empty, p.oldest, gapEnd, p.rate, p.provider)
		if err != nil {
			return err
		}
		written, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if p.plan == nil || written == 0 {
			continue
		}
		profile, err := learnAdaptive(tx, p)
		if err != nil {
			return err
		}
		candidate := p.plan.adaptiveProjection(profile)
		for _, hours := range []int{6, 12, 24} {
			point := p.plan.Points[hours]
			var projected any = point.Remaining
			// A five-minute timing difference can put two observations on
			// opposite sides of a reset. Keep the model but skip this score.
			for _, reset := range p.plan.Resets {
				if point.At.Sub(reset.At).Abs() <= 5*time.Minute {
					projected = nil
					break
				}
			}
			if _, err := tx.Exec("INSERT INTO capacity_forecasts(hour,provider,horizon,mode,projected) VALUES(?,?,?,?,?)",
				p.at.Unix()/3600, p.provider, hours, p.plan.Mode, projected); err != nil {
				return err
			}
			var alternative any
			if projected != nil {
				alternative = candidate.Points[hours].Remaining
			}
			if _, err := tx.Exec("INSERT INTO adaptive_forecasts(hour,provider,horizon,projected,coverage) VALUES(?,?,?,?,?)",
				p.at.Unix()/3600, p.provider, hours, alternative, adaptiveCoverage(profile, p.plan.Start, point.At)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Keep older linear forecasts separate from reset-aware projections.
type forecastScore struct {
	Provider string  `json:"provider"`
	Mode     string  `json:"mode"`
	Hours    int     `json:"hours"`
	Samples  int     `json:"samples"`
	MAE      float64 `json:"mae"`
	Bias     float64 `json:"bias"`
}

func (s *statisticsReport) readForecasts(ctx context.Context, tx *sql.Tx, edges []int64, provider string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='pool_forecasts')").Scan(&exists); err != nil || !exists {
		return err
	}
	lo, hi := edges[0], edges[len(edges)-1]
	rows, err := tx.QueryContext(ctx, `SELECT provider,at,remaining,rate,observed_seconds,next_reset,empty_at,oldest_age
 FROM pool_forecasts WHERE hour BETWEEN ?1/3600 AND ?2/3600 AND at>=?1 AND at<?2 AND (?3='' OR provider=?3) ORDER BY at DESC,provider`, lo, hi, provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var f forecastSample
		var empty sql.NullInt64
		if err := rows.Scan(&f.Provider, &f.At, &f.Remaining, &f.Rate, &f.Observed, &f.Reset, &empty, &f.Oldest); err != nil {
			return err
		}
		if seen[f.Provider] {
			continue
		}
		f.Empty = empty.Int64
		seen[f.Provider] = true
		s.PoolHistory = append(s.PoolHistory, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Paused pre-0.5 databases are opened read-only, without migrations.
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='capacity_forecasts')").Scan(&exists); err != nil {
		return err
	}
	projections := "capacity_forecasts"
	if !exists {
		projections = "(SELECT NULL AS hour,NULL AS provider,NULL AS horizon,NULL AS mode,NULL AS projected WHERE 0)"
	}
	scores, err := tx.QueryContext(ctx, `WITH horizons(h) AS (VALUES(6),(12),(24)), errors AS (
 SELECT p.provider,h,coalesce(c.mode,'linear') AS method,
 a.remaining-CASE WHEN c.mode IS NOT NULL THEN c.projected
     WHEN p.next_reset>a.at AND p.next_reset>p.at+h*3600 THEN max(0,p.remaining-p.rate*h) END AS delta
 FROM pool_forecasts p CROSS JOIN horizons JOIN pool_forecasts a ON a.hour=p.hour+h AND p.provider=a.provider AND p.mix=a.mix
 LEFT JOIN `+projections+` c ON c.hour=p.hour AND c.provider=p.provider AND c.horizon=h
 WHERE p.hour>=?1/3600 AND p.hour<=?2/3600 AND p.at>=?1 AND a.at<?2 AND p.rate>0
 AND abs(a.at-p.at-h*3600)<=300 AND (?3='' OR p.provider=?3))
 SELECT provider,method,h,count(*),avg(abs(delta)),avg(delta) FROM errors WHERE delta IS NOT NULL
 GROUP BY provider,method,h ORDER BY provider,method,h`, lo, hi, provider)
	if err != nil {
		return err
	}
	defer scores.Close()
	for scores.Next() {
		var f forecastScore
		if err := scores.Scan(&f.Provider, &f.Mode, &f.Hours, &f.Samples, &f.MAE, &f.Bias); err != nil {
			return err
		}
		s.ForecastScores = append(s.ForecastScores, f)
	}
	if err := scores.Err(); err != nil || !exists {
		return err
	}
	if err := s.readOutages(ctx, tx, lo, hi, provider); err != nil {
		return err
	}
	return s.readAdaptive(ctx, tx, lo, hi, provider)
}

type forecastSample struct {
	AdaptiveCoverage *float64 `json:"adaptive_coverage,omitempty"`
	Provider         string   `json:"provider"`
	At               int64    `json:"at"`
	Remaining        float64  `json:"remaining"`
	Rate             float64  `json:"rate"`
	Observed         int64    `json:"observed_seconds"`
	Reset            int64    `json:"next_reset"`
	Empty            int64    `json:"empty_at,omitempty"`
	Oldest           int64    `json:"oldest_age"`
}
