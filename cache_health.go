package main

import (
	"context"
	"database/sql"
	"math"
	"time"
)

const cacheHealthSchema = `
CREATE TABLE IF NOT EXISTS cache_health_5m (
	bucket INTEGER NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL, model TEXT NOT NULL,
	switched INTEGER NOT NULL, idle INTEGER NOT NULL,
	eligible INTEGER NOT NULL, large INTEGER NOT NULL, written_tokens INTEGER NOT NULL, large_tokens INTEGER NOT NULL,
	PRIMARY KEY(bucket,provider,account,model,switched,idle)
) WITHOUT ROWID;`

type cacheHealthRow struct {
	Switched      bool  `json:"switched"`
	Idle          bool  `json:"idle"`
	Eligible      int64 `json:"eligible"`
	Large         int64 `json:"large"`
	WrittenTokens int64 `json:"written_tokens"`
	LargeTokens   int64 `json:"large_tokens"`
}

// Only writeVisit establishes a positive gap against a committed, successful
// start. A Claude cached total alone cannot distinguish reads from writes.
func (g *usageGroup) recordCacheHealth(e usageEvent) {
	t := e.Totals
	write := max(t.CacheCreation, t.ExtraWrite)
	if e.visitGap <= 0 || t.Success == 0 || max(t.Input, t.CacheRead, write) == 0 ||
		(t.Cached > 0 && t.CacheRead == 0 && write == 0) {
		return
	}
	i := 0
	if t.Switches > 0 {
		i += 2
	}
	if e.visitGap >= 5*time.Minute {
		i++
	}
	r := &g.cache[i]
	r.Switched, r.Idle = t.Switches > 0, e.visitGap >= 5*time.Minute
	r.Eligible++
	r.WrittenTokens += min(write, math.MaxInt64-r.WrittenTokens)
	// Compare without summing the input counters, which can overflow.
	if write > 0 && write-t.Input >= t.CacheRead {
		r.Large++
		r.LargeTokens += min(write, math.MaxInt64-r.LargeTokens)
	}
}

func (g *usageGroup) saveCacheHealth(tx *sql.Tx, k usageKey) error {
	for _, r := range g.cache {
		if r.Eligible == 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO cache_health_5m
			(bucket,provider,account,model,switched,idle,eligible,large,written_tokens,large_tokens)
			VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET
			eligible=eligible+excluded.eligible, large=large+excluded.large,
			written_tokens=written_tokens+min(excluded.written_tokens,9223372036854775807-written_tokens),
			large_tokens=large_tokens+min(excluded.large_tokens,9223372036854775807-large_tokens)`,
			k.bucket, k.provider, k.account, k.model, r.Switched, r.Idle, r.Eligible, r.Large, r.WrittenTokens, r.LargeTokens); err != nil {
			return err
		}
	}
	return nil
}

func (s *statisticsReport) readCacheHealth(ctx context.Context, tx *sql.Tx, edges []int64, filter string, args []any) error {
	s.CacheHealth = []cacheHealthRow{}
	var tracking bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='cache_tracking')").Scan(&tracking); err != nil || !tracking {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(min(started_ns)/1000000000,0) FROM usage_runs
		WHERE cache_tracking=1 AND through_ns>=? AND started_ns<?`,
		edges[0]*int64(time.Second), edges[len(edges)-1]*int64(time.Second)).Scan(&s.CacheHealthSince); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT switched,idle,sum(eligible),sum(large),sum(written_tokens),sum(large_tokens)
		FROM cache_health_5m WHERE bucket>=? AND bucket<?`+filter+`
		GROUP BY switched,idle ORDER BY switched,idle`, append([]any{edges[0] / 300, edges[len(edges)-1] / 300}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r cacheHealthRow
		if err := rows.Scan(&r.Switched, &r.Idle, &r.Eligible, &r.Large, &r.WrittenTokens, &r.LargeTokens); err != nil {
			return err
		}
		s.CacheHealth = append(s.CacheHealth, r)
	}
	return rows.Err()
}
