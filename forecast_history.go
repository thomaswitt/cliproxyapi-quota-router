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
// digest prevents comparisons across plan, membership or reserve changes.
const forecastSchema = `
CREATE TABLE IF NOT EXISTS pool_forecasts (
 hour INTEGER NOT NULL, provider TEXT NOT NULL, at INTEGER NOT NULL,
 version TEXT NOT NULL, mix BLOB NOT NULL, accounts INTEGER NOT NULL,
 observed_seconds INTEGER NOT NULL, remaining REAL NOT NULL, rate REAL NOT NULL,
 next_reset INTEGER NOT NULL, empty_at INTEGER, oldest_age INTEGER NOT NULL,
 PRIMARY KEY(hour,provider)
) WITHOUT ROWID;`

type poolReading struct {
	provider         string
	at, reset, empty time.Time
	observed, oldest int64
	accounts         int
	remaining, rate  float64
	mix              [32]byte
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
		for _, m := range members {
			if m.Current != nil && m.Current.At.Before(h.resumedAt) {
				return nil
			}
		}
	}
	h.setPoolRates(members, now)
	groups := make(map[string][]row)
	for _, m := range members {
		groups[m.Provider] = append(groups[m.Provider], m)
	}
	var out []poolReading
	for provider, group := range groups {
		if p, ok := projectPool(provider, group, now); ok && (p.rate > 0 || p.observed >= 600) {
			out = append(out, p)
		}
	}
	return out
}

func projectPool(provider string, members []row, now time.Time) (poolReading, bool) {
	p := poolReading{provider: provider, accounts: len(members), at: now}
	hash := sha256.New()
	var total float64
	for _, m := range members {
		w := m.Current
		if w == nil {
			w = m.Forecast.PoolSample
		}
		if w == nil || w.At.After(now) || now.Sub(w.At) > poolSampleTTL || !w.Reset.After(now) {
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
		if m.Policy.Limit != nil && !m.Override {
			limit = *m.Policy.Limit
		}
		fmt.Fprintf(hash, "%s/%s/%d/%g;", accountKey(m.account), m.Plan.Name, m.Plan.Weight, limit)
		total += weight
		p.remaining += weight * max(0, limit-w.Used)
		p.rate += weight * m.Forecast.PoolRate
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
	p.rate /= total
	if p.remaining == 0 {
		p.empty = now
	} else if p.rate > 0 && p.remaining < p.rate*p.reset.Sub(now).Hours() {
		p.empty = now.Add(time.Duration(p.remaining / p.rate * float64(time.Hour)))
	}
	return p, true
}

func (s *historyStore) savePools(readings []poolReading, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM pool_forecasts WHERE hour<?", now.Add(-storeRetention).Unix()/3600); err != nil {
		return err
	}
	for _, p := range readings {
		var empty any
		if !p.empty.IsZero() {
			empty = p.empty.Unix()
		}
		if _, err := tx.Exec(`INSERT INTO pool_forecasts
   (hour,provider,at,version,mix,accounts,observed_seconds,remaining,rate,next_reset,empty_at,oldest_age)
   SELECT ?,?,?,?,?,?,?,?,?,?,?,? WHERE ? > 0 OR EXISTS (SELECT 1 FROM usage_5m WHERE provider=?)
   ON CONFLICT(hour,provider) DO NOTHING`,
			p.at.Unix()/3600, p.provider, p.at.Unix(), pluginVersion, p.mix[:], p.accounts, p.observed, p.remaining, p.rate, p.reset.Unix(), empty, p.oldest, p.rate, p.provider); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Only score predictions made with a measurable trend, for the same pool,
// before the first reset and within five minutes of the intended horizon.
type forecastScore struct {
	Provider string  `json:"provider"`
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
	scores, err := tx.QueryContext(ctx, `WITH horizons(h) AS (VALUES(6),(12),(24))
 SELECT p.provider,h,count(*),avg(abs(a.remaining-max(0,p.remaining-p.rate*h))),avg(a.remaining-max(0,p.remaining-p.rate*h))
 FROM pool_forecasts p CROSS JOIN horizons JOIN pool_forecasts a ON a.hour=p.hour+h AND p.provider=a.provider AND p.mix=a.mix
 WHERE p.hour>=?1/3600 AND p.hour<=?2/3600 AND p.at>=?1 AND a.at<?2 AND p.rate>0 AND p.next_reset>a.at AND
 p.next_reset>p.at+h*3600 AND abs(a.at-p.at-h*3600)<=300 AND (?3='' OR p.provider=?3)
 GROUP BY p.provider,h ORDER BY p.provider,h`, lo, hi, provider)
	if err != nil {
		return err
	}
	defer scores.Close()
	for scores.Next() {
		var f forecastScore
		if err := scores.Scan(&f.Provider, &f.Hours, &f.Samples, &f.MAE, &f.Bias); err != nil {
			return err
		}
		s.ForecastScores = append(s.ForecastScores, f)
	}
	return scores.Err()
}

type forecastSample struct {
	Provider  string  `json:"provider"`
	At        int64   `json:"at"`
	Remaining float64 `json:"remaining"`
	Rate      float64 `json:"rate"`
	Observed  int64   `json:"observed_seconds"`
	Reset     int64   `json:"next_reset"`
	Empty     int64   `json:"empty_at,omitempty"`
	Oldest    int64   `json:"oldest_age"`
}
