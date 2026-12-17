package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type planLifetime struct {
	Account      string `json:"account"`
	Provider     string `json:"provider"`
	Plan         string `json:"plan"`
	Weight       int    `json:"weight"`
	Windows      int    `json:"windows"`
	TotalSeconds int64  `json:"total_seconds"`
}

// Keep a week of lead-in so a later report cannot count the same week again.
// Merge reset jitter before checking for a recent lower reading. A long
// outage could otherwise make a plan look like it lasted days longer.
const planLifetimeSQL = `
	WITH readings AS (
		SELECT account, reset_ns, min(observed_ns) AS depleted
		FROM quota_history
		WHERE bucket BETWEEN :lo AND :hi AND window='weekly' AND used=100
			AND reset_ns > :start - :sec AND reset_ns - observed_ns <= :week + :sec
		GROUP BY account, reset_ns
	), weeks AS (
		SELECT account, reset_ns, depleted, min(depleted) OVER w AS first_depleted
		FROM readings WINDOW w AS (PARTITION BY account ORDER BY reset_ns
			RANGE BETWEEN :sec PRECEDING AND :sec FOLLOWING)
	), confirmed AS (
		SELECT account, depleted, min(reset_ns) - :week AS opened
		FROM weeks WHERE depleted >= :start AND depleted < :end
			AND depleted = first_depleted
		GROUP BY account, depleted
	)
	SELECT s.account, s.provider, s.plan, s.weight, count(*), sum((c.depleted - c.opened) / :sec)
	FROM confirmed c JOIN quota_states s ON s.account=c.account AND s.at_ns=(
		SELECT max(at_ns) FROM quota_states WHERE account=c.account AND at_ns BETWEEN c.depleted-:ttl AND c.depleted
	)
	WHERE c.depleted > c.opened AND s.provider<>'' AND s.plan<>'' AND s.weight>0
		AND s.availability NOT IN ('removed','disabled')
		AND EXISTS (
			SELECT 1 FROM quota_history h
			WHERE h.bucket BETWEEN (c.depleted-:gap)/:bucket AND c.depleted/:bucket
				AND h.account=c.account AND h.window='weekly' AND h.used<100
				AND h.observed_ns>=c.depleted-:gap AND h.observed_ns<c.depleted
				AND abs(h.reset_ns - (c.opened+:week))<=:sec
		)
		AND NOT EXISTS (
			SELECT 1 FROM quota_states p WHERE p.account=s.account AND p.at_ns BETWEEN c.opened AND c.depleted
				AND p.plan<>'' AND p.weight>0 AND (p.provider,p.plan,p.weight)<>(s.provider,s.plan,s.weight)
		)
	GROUP BY s.account, s.provider, s.plan, s.weight ORDER BY s.account, s.provider, s.plan, s.weight`

func readPlanLifetimes(ctx context.Context, tx *sql.Tx, labels map[string]string, edges []int64) ([]planLifetime, error) {
	out := []planLifetime{}
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=2 FROM sqlite_schema WHERE name IN ('quota_states','quota_history')`).Scan(&present); err != nil || !present {
		return out, err
	}
	start, end := time.Unix(edges[0], 0), time.Unix(edges[len(edges)-1], 0)
	rows, err := tx.QueryContext(ctx, planLifetimeSQL,
		sql.Named("lo", historyBucket(start.Add(-week-time.Second))), sql.Named("hi", historyBucket(end.Add(-1))),
		sql.Named("start", start.UnixNano()), sql.Named("end", end.UnixNano()),
		sql.Named("gap", int64(poolMaxGap)), sql.Named("bucket", int64(5*time.Minute)),
		sql.Named("sec", int64(time.Second)), sql.Named("week", int64(week)), sql.Named("ttl", int64(poolSampleTTL)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out) >= 10000 {
			return nil, errors.New("too many plan lifetimes")
		}
		var row planLifetime
		if err := rows.Scan(&row.Account, &row.Provider, &row.Plan, &row.Weight, &row.Windows, &row.TotalSeconds); err != nil {
			return nil, err
		}
		row.Account = accountLabel(labels, row.Account)
		out = append(out, row)
	}
	return out, rows.Err()
}
