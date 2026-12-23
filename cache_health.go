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
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS cache_context_5m (
	bucket INTEGER NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL, model TEXT NOT NULL,
	idle INTEGER NOT NULL, child INTEGER NOT NULL, previous_ttl TEXT NOT NULL, evidence TEXT NOT NULL,
	eligible INTEGER NOT NULL, large INTEGER NOT NULL, large_tokens INTEGER NOT NULL,
	short_tokens INTEGER NOT NULL, long_tokens INTEGER NOT NULL,
	PRIMARY KEY(bucket,provider,account,model,idle,child,previous_ttl,evidence)
) WITHOUT ROWID;`

type cacheHealthRow struct {
	Switched      bool  `json:"switched"`
	Idle          bool  `json:"idle"`
	Eligible      int64 `json:"eligible"`
	Large         int64 `json:"large"`
	WrittenTokens int64 `json:"written_tokens"`
	LargeTokens   int64 `json:"large_tokens"`
}

type cacheContext struct {
	Idle        bool   `json:"idle"`
	Child       bool   `json:"child"`
	PreviousTTL string `json:"previous_ttl"`
	Evidence    string `json:"evidence"`
}

type cacheContextRow struct {
	cacheContext
	Model       string `json:"model"`
	Eligible    int64  `json:"eligible"`
	Large       int64  `json:"large"`
	LargeTokens int64  `json:"large_tokens"`
	ShortTokens int64  `json:"short_tokens"`
	LongTokens  int64  `json:"long_tokens"`
}

// Only the immediately preceding successful attempt can supply the TTL.
// Incomplete breakdowns and read-only hits cannot identify a cached prefix.
func cacheLifetime(t usageTotals) string {
	written := max(t.CacheCreation, t.ExtraWrite)
	if written == 0 || written-t.CacheCreation5m != t.CacheCreation1h {
		return "unknown"
	}
	if t.CacheCreation5m == 0 {
		return "1h"
	}
	if t.CacheCreation1h == 0 {
		return "5m"
	}
	return "mixed"
}

func cacheEvidence(e *usageEvent, ttl string, completed int64) cacheContext {
	c := cacheContext{Idle: e.visitGap >= 5*time.Minute, Child: e.Visit.child, PreviousTTL: ttl}
	// Starts drive the original pause groups. Require an actual idle gap
	// after completion before suggesting that a short-lived write expired.
	switch {
	case e.Totals.Switches > 0:
		c.Evidence = e.SwitchReason
	case completed > e.Visit.at.UnixNano():
		c.Evidence = "overlap"
	case ttl == "5m" && completed > 0 && e.Visit.at.UnixNano()-completed >= int64(5*time.Minute):
		c.Evidence = "possible_expiry"
	default:
		c.Evidence = "same_account"
	}
	return c
}

// A Claude cached total alone cannot distinguish reads from writes.
func cacheWriteSize(e usageEvent) string {
	t := e.Totals
	write := max(t.CacheCreation, t.ExtraWrite)
	if e.visitGap <= 0 || t.Success == 0 || max(t.Input, t.CacheRead, write) == 0 ||
		(t.Cached > 0 && t.CacheRead == 0 && write == 0) {
		return ""
	}
	// Compare without summing the input counters, which can overflow.
	if write > 0 && write-t.Input >= t.CacheRead {
		return "large"
	}
	return "small"
}

func (g *usageGroup) recordCacheHealth(e usageEvent) {
	size := cacheWriteSize(e)
	if size == "" {
		return
	}
	t := e.Totals
	write := max(t.CacheCreation, t.ExtraWrite)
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
	if g.contexts == nil {
		g.contexts = make(map[cacheContext]*cacheContextRow)
	}
	c := g.contexts[e.cacheContext]
	if c == nil {
		c = &cacheContextRow{cacheContext: e.cacheContext}
		g.contexts[e.cacheContext] = c
	}
	c.Eligible++
	c.ShortTokens += min(t.CacheCreation5m, math.MaxInt64-c.ShortTokens)
	c.LongTokens += min(t.CacheCreation1h, math.MaxInt64-c.LongTokens)
	if size == "large" {
		r.Large++
		r.LargeTokens += min(write, math.MaxInt64-r.LargeTokens)
		c.Large++
		c.LargeTokens += min(write, math.MaxInt64-c.LargeTokens)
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
	for _, c := range g.contexts {
		if _, err := tx.Exec(`INSERT INTO cache_context_5m
			(bucket,provider,account,model,idle,child,previous_ttl,evidence,eligible,large,large_tokens,short_tokens,long_tokens)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET
			eligible=eligible+excluded.eligible, large=large+excluded.large,
			large_tokens=large_tokens+min(excluded.large_tokens,9223372036854775807-large_tokens),
			short_tokens=short_tokens+min(excluded.short_tokens,9223372036854775807-short_tokens),
			long_tokens=long_tokens+min(excluded.long_tokens,9223372036854775807-long_tokens)`,
			k.bucket, k.provider, k.account, k.model, c.Idle, c.Child, c.PreviousTTL, c.Evidence,
			c.Eligible, c.Large, c.LargeTokens, c.ShortTokens, c.LongTokens); err != nil {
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
	if err := rows.Err(); err != nil {
		return err
	}
	var contexts bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='cache_context_tracking')").Scan(&contexts); err != nil || !contexts {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(min(started_ns)/1000000000,0) FROM usage_runs
		WHERE cache_context_tracking=1 AND through_ns>=? AND started_ns<?`,
		edges[0]*int64(time.Second), edges[len(edges)-1]*int64(time.Second)).Scan(&s.CacheDetailSince); err != nil {
		return err
	}
	details, err := tx.QueryContext(ctx, `SELECT model,idle,child,previous_ttl,evidence,
		sum(eligible),sum(large),sum(large_tokens),sum(short_tokens),sum(long_tokens)
		FROM cache_context_5m WHERE bucket>=? AND bucket<?`+filter+`
		GROUP BY model,idle,child,previous_ttl,evidence
		ORDER BY sum(large_tokens) DESC,sum(eligible) DESC,model,idle,child,previous_ttl,evidence`,
		append([]any{edges[0] / 300, edges[len(edges)-1] / 300}, args...)...)
	if err != nil {
		return err
	}
	defer details.Close()
	for details.Next() {
		var c cacheContextRow
		if err := details.Scan(&c.Model, &c.Idle, &c.Child, &c.PreviousTTL, &c.Evidence,
			&c.Eligible, &c.Large, &c.LargeTokens, &c.ShortTokens, &c.LongTokens); err != nil {
			return err
		}
		s.CacheContexts = append(s.CacheContexts, c)
	}
	return details.Err()
}
