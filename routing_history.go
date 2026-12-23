package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"time"
)

// Events use a closed vocabulary. Missing dimensions stay empty, e.g. a
// provider-level advisor callback doesn't identify a model or session.
const routingSchema = `
CREATE TABLE IF NOT EXISTS routing_runs (
 run BLOB PRIMARY KEY, started_ns INTEGER NOT NULL, outcomes INTEGER NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS routing_5m (
 bucket INTEGER NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL,
 model TEXT NOT NULL, previous TEXT NOT NULL, kind TEXT NOT NULL, detail TEXT NOT NULL,
 events INTEGER NOT NULL,
 PRIMARY KEY(bucket,provider,account,model,previous,kind,detail)
) WITHOUT ROWID;`

type routingKey struct {
	usageKey
	previous, kind, detail string
}

type restartWindow struct {
	Start         int64            `json:"start"`
	Switches      int64            `json:"switches"`
	Continuations int64            `json:"continuations"`
	Routing       []map[string]any `json:"routing"`
}

// Keep the bucket containing the restart separate from the next two. It
// can also contain traffic from the previous host process. A plugin reload
// alone must never establish a new host start time.
func (s *statisticsReport) readRestartWindows(ctx context.Context, tx *sql.Tx, labels map[string]string, q statisticsQuery, hostStart, now time.Time, filter string, args []any) error {
	s.HostStarted = hostStart.Unix()
	first := historyBucket(hostStart) * 300
	for start := first; start <= first+600 && start < now.Unix() && start < q.Edges[len(q.Edges)-1]; start += 300 {
		var part statisticsReport
		if err := part.readRouting(ctx, tx, labels, []int64{start, start + 300}); err != nil {
			return err
		}
		w := restartWindow{Start: start}
		for _, row := range part.Routing {
			switch row["kind"] {
			case "request_outcome", "switch", "switch_cache", "quota_recovery", "startup_wait":
				if q.matchesRoute(row) {
					w.Routing = append(w.Routing, row)
				}
			}
		}
		if len(w.Routing) == 0 {
			continue
		}
		err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(session_switches),0),coalesce(sum(continuations),0)
			FROM usage_5m WHERE bucket=?`+filter, append([]any{start / 300}, args...)...).Scan(&w.Switches, &w.Continuations)
		if err != nil {
			return err
		}
		s.RestartWindows = append(s.RestartWindows, w)
	}
	return nil
}

func (s *statisticsReport) readRouting(ctx context.Context, tx *sql.Tx, labels map[string]string, edges []int64) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT count(*)=3 FROM sqlite_schema WHERE name IN ('routing_5m','routing_runs','usage_runs')").Scan(&exists); err != nil || !exists {
		return err
	}
	// A database can span several host versions. Current capabilities do not
	// tell us whether an older decision could have received a host report.
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(min(r.started_ns)/1000000000,0),
		CASE WHEN coalesce(max(r.outcomes),0)=0 THEN 'unavailable'
		     WHEN min(coalesce(r.outcomes,0))=0 THEN 'partial' ELSE 'supported' END
		FROM usage_runs u LEFT JOIN routing_runs r ON r.run=u.run
		WHERE u.through_ns>=? AND u.started_ns<?`,
		edges[0]*int64(time.Second), edges[len(edges)-1]*int64(time.Second)).Scan(&s.RoutingSince, &s.OutcomeCoverage); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('usage_runs') WHERE name='request_tracking')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		if err := tx.QueryRowContext(ctx, `SELECT
			coalesce(min(started_ns) FILTER (WHERE request_tracking=1)/1000000000,0),
			count(*) FILTER (WHERE request_tracking=0)>0
			FROM usage_runs WHERE through_ns>=? AND started_ns<?`,
			edges[0]*int64(time.Second), edges[len(edges)-1]*int64(time.Second)).Scan(&s.RequestSince, &s.RequestPartial); err != nil {
			return err
		}
	}
	rows, err := statisticsRows(ctx, tx, labels, `SELECT provider,account,model,previous,kind,detail,sum(events) AS events
 FROM routing_5m WHERE bucket>=? AND bucket<? AND kind!='failover' GROUP BY provider,account,model,previous,kind,detail
 ORDER BY kind,events DESC,provider,account,model,previous,detail`, edges, false)
	if err != nil {
		return err
	}
	// Older versions counted a sticky host flag on every later success. Only
	// recorded transitions between successful visits establish a switch.
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='cache_health_5m')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		legacy, err := statisticsRows(ctx, tx, labels, legacySwitchCacheSQL, edges, false)
		if err != nil {
			return err
		}
		rows = append(rows, legacy...)
	}
	for _, row := range rows {
		for _, field := range []string{"account", "previous"} {
			if id, _ := row[field].(string); id != "" {
				row[field] = accountLabel(labels, id)
			}
		}
	}
	s.Routing = rows
	return nil
}

// Historical cache counts lack a source account. Attribute them only when
// the whole five-minute group has a single source and no newer per-pair data.
const legacySwitchCacheSQL = `
WITH pairs AS (
 SELECT bucket,provider,account,model,min(previous) AS previous
 FROM routing_5m WHERE bucket>=? AND bucket<? AND provider='claude'
   AND kind IN ('switch','switch_cache')
 GROUP BY bucket,provider,account,model
 HAVING min(previous)=max(previous) AND min(previous)<>'' AND sum(kind='switch_cache')=0
)
SELECT provider,account,model,previous,'switch_cache' AS kind,'legacy' AS detail,
 sum(eligible) AS events,sum(large) AS large
 FROM pairs JOIN cache_health_5m USING(bucket,provider,account,model)
 WHERE switched=1 GROUP BY provider,account,model,previous`

func failureClass(code int) string {
	switch code {
	case 401, 403:
		return "authentication"
	case 429:
		return "rate_limit"
	case 408, 504:
		return "timeout"
	case 499:
		return "cancelled"
	}
	if code >= 500 && code <= 599 {
		return "server"
	}
	if code >= 400 && code <= 499 {
		return "other_client"
	}
	return "unknown"
}

// Call under r.mu. In-flight callbacks must respect pauses and history changes.
func (r *router) routeEvent(now time.Time, provider, account, model, previous, kind, detail string) {
	if !r.config.saveBindings() || now.Before(r.trends.resumedAt) || (provider != "claude" && provider != "codex") {
		return
	}
	h := &r.trends.usage
	if model != "" && !modelName.MatchString(model) {
		model = otherModels
	}
	k := routingKey{usageKey{historyBucket(now), provider, account, model}, previous, kind, detail}
	if h.routing == nil {
		h.routing = make(map[routingKey]int64)
	}
	if len(h.routing) >= maxPendingUsage && h.routing[k] == 0 {
		h.dropped++
		return
	}
	h.routing[k]++
}

func writeRoute(tx *sql.Tx, k routingKey, n int64) error {
	_, err := tx.Exec(`INSERT INTO routing_5m(bucket,provider,account,model,previous,kind,detail,events)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET events=events+excluded.events`,
		k.bucket, k.provider, k.account, k.model, k.previous, k.kind, k.detail, n)
	return err
}

// Usage-derived events share the attempt's deduplication and commit boundary.
func writeAttemptEvents(tx *sql.Tx, k usageKey, e usageEvent) error {
	if k.provider == "claude" && e.fiveHourHeaders != "" {
		if err := writeRoute(tx, routingKey{k, "", "five_hour_headers", e.fiveHourHeaders}, 1); err != nil {
			return err
		}
	}
	if e.retryAfter != "" && e.Totals.Success > 0 {
		if err := writeRoute(tx, routingKey{k, "", "retry_success", e.retryAfter}, 1); err != nil {
			return err
		}
	}
	if e.Totals.Failed > 0 {
		if e.ErrorClass == "" {
			e.ErrorClass = "unknown"
		}
		if err := writeRoute(tx, routingKey{k, "", "failure", e.ErrorClass}, e.Totals.Failed); err != nil {
			return err
		}
	}
	if e.Totals.Switches > 0 {
		if size := cacheWriteSize(e); k.provider == "claude" && size != "" {
			if err := writeRoute(tx, routingKey{k, e.PreviousAccount, "switch_cache", size}, 1); err != nil {
				return err
			}
		}
		if e.SwitchReason == "" {
			e.SwitchReason = "unknown"
		}
		return writeRoute(tx, routingKey{k, e.PreviousAccount, "switch", e.SwitchReason}, e.Totals.Switches)
	}
	return nil
}

type selectionReport struct {
	provider, account, model, outcome string
	failed                            bool
	at                                time.Time
}

// The observer is asynchronous. Join the two callbacks in either order and
// discard the identifier. A missing callback is never inferred as a failure.
func (r *router) linkSelection(id string, part selectionReport) {
	if id == "" || len(id) > 128 || !r.config.BindingOutcomesSupported || !r.config.saveBindings() {
		return
	}
	h := &r.trends.usage
	if h.selections == nil {
		h.selections = make(map[[32]byte]selectionReport)
	}
	key := sha256.Sum256([]byte(part.provider + "\x00" + id))
	prior, exists := h.selections[key]
	if !exists || part.at.Sub(prior.at) > time.Hour {
		if len(h.selections) >= maxPendingUsage {
			for k, v := range h.selections {
				if part.at.Sub(v.at) > time.Hour {
					delete(h.selections, k)
				}
			}
			if len(h.selections) >= maxPendingUsage {
				h.dropped++
				return
			}
		}
		h.selections[key] = part
		return
	}
	if (prior.outcome == "") == (part.outcome == "") {
		return
	}
	delete(h.selections, key)
	if part.outcome != "" {
		prior, part = part, prior
	}
	result := "succeeded"
	if part.failed {
		result = "failed"
	}
	r.routeEvent(part.at, part.provider, part.account, part.model, "", "execution", prior.outcome+"_"+result)
}

// A completed request on the original account is distinct from a confirmed
// restoration. Only compare once, when an eligible saved identity returns.
func (r *router) recordReturn(p bindingPoint, provider string, now time.Time) {
	old, known := r.restore.before[p.Key]
	if !known || p.At.IsZero() || p.At.Before(old.At) {
		return
	}
	delete(r.restore.before, p.Key)
	if p.At.Sub(old.At) >= bindingTTL || !r.config.saveBindings() {
		return
	}
	detail := "changed"
	if p.Restored {
		detail = "confirmed"
	} else if old.Account == p.Account {
		detail = "same_account"
	}
	if provider == "" {
		provider = p.restoreProvider
	}
	r.routeEvent(now, provider, p.Account, "", old.Account, "return", detail)
}

// Request intervals share the outcome filters and the SQLite bucket boundaries.
// Keep the chart small even for 90 days. The two outside intervals and any
// internal pauses contribute only their actual recorded time to the rate.
type requestInterval struct {
	Start    int64            `json:"start"`
	End      int64            `json:"end"`
	Seconds  float64          `json:"seconds"`
	Outcomes map[string]int64 `json:"outcomes"`
}

func requestIntervals(runs [][2]int64) []requestInterval {
	if len(runs) == 0 {
		return nil
	}
	const bucket = int64(5 * time.Minute)
	const second = int64(time.Second)
	first, last := runs[0][0]/bucket, runs[len(runs)-1][1]
	// Use a whole number of five-minute buckets even at a partial edge.
	buckets := (last-1)/bucket - first + 1
	step := (buckets + 7) / 8
	var result []requestInterval
	for start := first * bucket; start < last; start += step * bucket {
		end := min(start+step*bucket, last)
		var observed int64
		for _, span := range runs {
			observed += max(0, min(span[1], end)-max(span[0], start))
		}
		result = append(result, requestInterval{
			Start: max(start, runs[0][0]) / second, End: (end-1)/second + 1,
			Seconds: float64(observed) / float64(second), Outcomes: make(map[string]int64),
		})
	}
	return result
}

func (s *statisticsReport) readRequestIntervals(ctx context.Context, tx *sql.Tx, filter string, args []any) error {
	if len(s.RequestIntervals) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `SELECT detail,sum(events) FROM routing_5m
		WHERE bucket>=? AND bucket<? AND kind='request_outcome'`+filter+` GROUP BY detail`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, interval := range s.RequestIntervals {
		rows, err := stmt.QueryContext(ctx, append([]any{interval.Start / 300, (interval.End + 299) / 300}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var detail string
			var count int64
			if err := rows.Scan(&detail, &count); err != nil {
				rows.Close()
				return err
			}
			interval.Outcomes[detail] = count
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}
