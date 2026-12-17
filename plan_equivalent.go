package main

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"
)

// Keep prices in pricing.js. Each sample has the full model mix, even when
// the rest of the report is filtered to one model.
type planEquivalent struct {
	Account     string           `json:"account"`
	Provider    string           `json:"provider"`
	Plan        string           `json:"plan"`
	Weight      int              `json:"weight"`
	DeltaPoints float64          `json:"delta_points"`
	Usage       []map[string]any `json:"usage"`
}

// Drops and attempts without deduplication IDs are only known per run.
// Remove those ranges even if a healthy writer overlapped them on reload.
func equivalentRuns(ctx context.Context, tx *sql.Tx, start, end time.Time) ([][2]int64, error) {
	// Match the report's subsecond reload tolerance before removing known
	// losses. Even a very short run with dropped events must still split a sample.
	runs, err := recordingRuns(tx, start, end, time.Second-time.Nanosecond)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT started_ns,through_ns FROM usage_runs
		WHERE through_ns>? AND started_ns<? AND through_ns>started_ns AND (dropped>0 OR missing_ids>0)
		ORDER BY started_ns`, start.UnixNano(), end.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var clean [][2]int64
	for rows.Next() {
		var from, until int64
		if err := rows.Scan(&from, &until); err != nil {
			return nil, err
		}
		// Each excluded range is contained in exactly one merged run.
		for runs[0][1] <= from {
			clean, runs = append(clean, runs[0]), runs[1:]
		}
		if from > runs[0][0] {
			clean = append(clean, [2]int64{runs[0][0], from})
		}
		runs[0][0] = max(until, runs[0][0])
	}
	return append(clean, runs...), rows.Err()
}

// Sweep transitions, readings and unusable buckets in time order. At a shared
// boundary apply a new tier first and let a reading close the preceding good
// buckets before cutting the series. Never filter the bad model out of a sum.
const equivalentEventsSQL = `
	SELECT account,at_ns AS at,0 AS kind,
		CASE WHEN provider='claude' AND disabled=0 AND availability NOT IN ('disabled','removed','unknown')
			AND (plan,weight) IN (('Pro',1),('Max 5x',5),('Max 20x',20),('Team',5),('Team',20))
			THEN plan ELSE '' END,weight,0
	FROM quota_states WHERE at_ns>=?1 AND at_ns<=?2
	UNION ALL
	SELECT account,observed_ns,1,'',reset_ns,used FROM quota_history
	WHERE bucket BETWEEN ?3 AND ?4 AND window='weekly' AND observed_ns BETWEEN ?7 AND ?2
	UNION ALL
	SELECT account,bucket*?5,2,'',0,0 FROM usage_5m
	WHERE bucket BETWEEN ?3 AND ?4 AND (provider<>'claude' OR model IN ('',?6)
		OR missing_tokens>0 OR unitemized>0 OR success+failed=0
		OR max(input_tokens,output_tokens,cache_read_tokens,cache_creation_tokens,extra_write_tokens)=0
		OR cached_tokens>0 AND max(cache_read_tokens,cache_creation_tokens,extra_write_tokens)=0
		OR cache_creation_1h_tokens+cache_creation_5m_tokens>cache_creation_tokens+extra_write_tokens)
	ORDER BY account,at,kind`

type equivalentSegment struct {
	key    string
	plan   quotaPlan
	reset  time.Time
	lo, hi int64
	delta  float64
}

func equivalentSegments(ctx context.Context, tx *sql.Tx, now time.Time) ([]equivalentSegment, error) {
	const bucket = int64(5 * time.Minute)
	// Plan value needs multiple account-weeks even on the default Today view.
	start := now.Add(-storeRetention)
	since := start.Add(-poolSampleTTL)
	runs, err := equivalentRuns(ctx, tx, since, now)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, equivalentEventsSQL, since.UnixNano(), now.UnixNano(),
		historyBucket(start), historyBucket(now), bucket, otherModels, start.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var segments []equivalentSegment
	var key string
	var tier quotaPlan
	var through, skipUntil int64
	var first, last quotaPoint
	finish := func() {
		delta := last.Used - first.Used
		if delta < 20 && delta >= 20-1e-10 {
			delta = 20 // Decimal readings such as 32.3 - 12.3.
		}
		if !first.At.IsZero() && delta >= 20 && delta <= 100 {
			lo, hi := (first.At.UnixNano()+bucket-1)/bucket, last.At.UnixNano()/bucket
			if lo < hi {
				segments = append(segments, equivalentSegment{key, tier, first.Reset, lo, hi, delta})
			}
		}
		first, last = quotaPoint{}, quotaPoint{}
	}
	for rows.Next() {
		var account, plan string
		var at, value int64
		var kind int
		var used float64
		if err := rows.Scan(&account, &at, &kind, &plan, &value, &used); err != nil {
			return nil, err
		}
		if key != account {
			finish()
			key, tier, through, skipUntil = account, quotaPlan{}, 0, 0
		}
		switch kind {
		case 0:
			next := quotaPlan{plan, int(value)}
			if next != tier || at > through {
				finish()
			}
			tier, through = next, 0
			i := sort.Search(len(runs), func(i int) bool { return runs[i][1] > at })
			if i < len(runs) && runs[i][0] <= at {
				through = min(at+int64(poolSampleTTL), runs[i][1])
			}
		case 1:
			if tier.Name == "" || at > through || at < skipUntil || value-at > int64(week+time.Second) {
				finish()
				continue
			}
			p := quotaPoint{account, "weekly", stateTime(at), stateTime(value), used}
			if !first.At.IsZero() && (!sameTrend(last, p) || p.At.Sub(last.At) > poolMaxGap) {
				finish()
			}
			if first.At.IsZero() {
				first = p
			}
			last = p
		case 2:
			finish()
			skipUntil = at + bucket
		}
	}
	finish()
	return segments, rows.Err()
}

func (report *statisticsReport) readPlanEquivalents(ctx context.Context, tx *sql.Tx, q statisticsQuery, labels map[string]string, now time.Time) error {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*)=4 FROM sqlite_schema
		WHERE name IN ('quota_states','quota_history','usage_runs','usage_5m')`).Scan(&present); err != nil || !present {
		return err
	}
	report.PlanEquivalents = []planEquivalent{}
	if q.Provider != "" && q.Provider != "claude" {
		return nil
	}
	segments, err := equivalentSegments(ctx, tx, now)
	if err != nil {
		return err
	}
	// One estimate per account-week. A pause can leave several disconnected
	// stretches, and reset headers can be rounded a second apart.
	sort.SliceStable(segments, func(i, j int) bool {
		a, b := segments[i], segments[j]
		if a.key != b.key {
			return a.key < b.key
		}
		return a.reset.Before(b.reset)
	})
	query := statisticsUsageSQL(false, " AND account=?")
	groups := 0
	for len(segments) > 0 {
		s := segments[0]
		n := 1
		for n < len(segments) && segments[n].key == s.key && segments[n].reset.Sub(s.reset) <= time.Second {
			n++
		}
		group := segments[:n]
		segments = segments[n:]
		// An archived account can have samples but no activity on the selected dates.
		name := accountLabel(labels, s.key)
		report.Accounts[name] = "claude"
		if q.Account != "" && q.Account != name {
			continue
		}
		sort.SliceStable(group, func(i, j int) bool { return group[i].delta > group[j].delta })
		for _, candidate := range group {
			usage, err := statisticsRows(ctx, tx, labels, query,
				[]int64{candidate.lo * 300, candidate.hi * 300}, true, candidate.key)
			if err != nil {
				return err
			}
			if len(usage) == 0 {
				continue
			}
			groups += len(usage)
			if groups > 10000 {
				return errors.New("too many plan equivalent groups")
			}
			report.PlanEquivalents = append(report.PlanEquivalents, planEquivalent{name, "claude",
				candidate.plan.Name, candidate.plan.Weight, candidate.delta, usage})
			break
		}
	}
	return nil
}
