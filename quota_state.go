package main

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// The same relative sizes as the dashboard. Never persist free-form metadata.
type quotaPlan struct {
	Name   string `json:"name"`
	Weight int    `json:"weight"`
}

// The host can report a runtime refresh even when no OAuth exchange took
// place. Only the login timestamp saved with the Claude credentials can
// resume checks. A file change triggers a local reread, never a quota check.
func (r *router) readClaudeMetadata(list []account, now time.Time) map[string]quotaPlan {
	plans := map[string]quotaPlan{}
	for i, a := range list {
		if a.Provider != "claude" || a.Source != "file" || a.AccountType == "api_key" || a.ID == "" {
			continue
		}
		r.mu.RLock()
		prev, o := r.inventory[a.ID], r.readings[a.ID]
		r.mu.RUnlock()
		list[i].LastRefresh = prev.LastRefresh
		changed := (o.authPaused() || o.lastCheckDenied()) && !a.ModTime.Equal(prev.ModTime)
		if a.Disabled || a.Index == "" || (!changed && now.Before(o.nextPlanRead)) {
			continue
		}
		var data struct {
			JSON struct {
				Org   string `json:"organization_type"`
				Tier  string `json:"rate_limit_tier"`
				Login string `json:"last_refresh"`
			} `json:"json"`
		}
		if hostCall("host.auth.get", map[string]string{"auth_index": a.Index}, &data) == nil {
			plans[a.ID] = claudeQuotaPlan(data.JSON.Org, data.JSON.Tier)
			login, err := time.Parse(time.RFC3339, data.JSON.Login)
			if err == nil && !login.After(now) {
				list[i].LastRefresh = login
			} else {
				list[i].LastRefresh = time.Time{}
			}
		} else if changed {
			list[i].ModTime = prev.ModTime
		}
	}
	return plans
}

func claudeQuotaPlan(org, tier string) quotaPlan {
	tier = "_" + strings.ToLower(strings.TrimSpace(tier))
	var p quotaPlan
	switch {
	case strings.HasSuffix(tier, "_claude_max_20x"):
		p = quotaPlan{"Max 20x", 20}
	case strings.HasSuffix(tier, "_claude_max_5x"):
		p = quotaPlan{"Max 5x", 5}
	}
	switch strings.ToLower(strings.TrimSpace(org)) {
	case "claude_team":
		p.Name = "Team"
	case "claude_pro":
		if p.Weight == 0 {
			p = quotaPlan{"Pro", 1}
		}
	case "claude_max":
		if p.Weight == 0 {
			p.Name = "Max"
		}
	}
	return p
}

func quotaCheckFailure(err error) string {
	switch {
	case errors.Is(err, noWindow):
		return "missing_window"
	case errors.Is(err, invalidQuota):
		return "invalid_reading"
	case strings.HasPrefix(err.Error(), "Quota service returned HTTP "):
		switch err.Error() {
		case quotaRateLimited:
			return "rate_limited"
		case "Quota service returned HTTP 401", "Quota service returned HTTP 403":
			return "authentication"
		}
		return "http"
	case err.Error() == "Quota service is unreachable":
		return "unreachable"
	default:
		return "other"
	}
}

// A state transition is separate from utilization. In particular a missing
// window, an exhausted account and a failed check are three different events.
const quotaStateSchema = `
CREATE TABLE IF NOT EXISTS quota_states (
	account TEXT NOT NULL, at_ns INTEGER NOT NULL, provider TEXT NOT NULL,
	priority INTEGER NOT NULL, disabled INTEGER NOT NULL, unavailable INTEGER NOT NULL,
	weekly_limit REAL, override_until_ns INTEGER NOT NULL,
	plan TEXT NOT NULL, weight INTEGER NOT NULL, availability TEXT NOT NULL,
	weekly_absent_ns INTEGER NOT NULL, five_absent_ns INTEGER NOT NULL,
	rejected_ns INTEGER NOT NULL, rejected_reset_ns INTEGER NOT NULL,
	last_success_ns INTEGER NOT NULL, last_error_ns INTEGER NOT NULL, error_class TEXT NOT NULL,
	refresh_after_ns INTEGER NOT NULL, next_check_ns INTEGER NOT NULL, weekly_block_ns INTEGER NOT NULL,
	auth_paused_ns INTEGER,
	PRIMARY KEY(account, at_ns)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS quota_states_time ON quota_states(at_ns);`

type quotaState struct {
	weeklyBlock                                       int64
	key, provider, availability                       string
	at                                                int64
	priority                                          int
	disabled, unavailable                             bool
	limit                                             sql.NullFloat64
	override                                          int64
	plan                                              quotaPlan
	weeklyAbsent, fiveAbsent, rejected, rejectedReset int64
	success, failure                                  int64
	authPaused                                        int64
	class                                             string
	after, next                                       int64
}

func stateNS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	// A provider can send a Retry-After beyond the Unix nanosecond range.
	if t.After(time.Unix(0, 1<<63-1)) {
		return 1<<63 - 1
	}
	return t.UnixNano()
}

func stateTime(ns int64) time.Time {
	if ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

func quotaStateAt(a account, o observation, p rule, now time.Time) quotaState {
	s := quotaState{key: accountKey(a), provider: a.Provider, at: now.UnixNano(), priority: a.Priority,
		disabled: a.Disabled, unavailable: a.Unavailable, plan: o.Plan,
		weeklyAbsent: stateNS(o.WeeklyAbsentAt), fiveAbsent: stateNS(o.FiveHourAbsentAt),
		success: stateNS(o.LastCheckSuccess), failure: stateNS(o.LastCheckError), class: o.LastCheckErrorClass,
		authPaused: stateNS(o.AuthPausedAt),
		after:      stateNS(o.RefreshAfter), next: stateNS(o.NextAutoRefresh)}
	if p.Limit != nil {
		s.limit = sql.NullFloat64{Float64: *p.Limit, Valid: true}
	}
	if p.Until != nil {
		s.override = stateNS(*p.Until)
	}
	h := o.FiveHour
	if confirmedFiveHour(h, now) {
		s.rejected, s.rejectedReset = stateNS(h.At), stateNS(h.Reset)
	}
	if o.WeeklyBlockedUntil.After(now) {
		s.weeklyBlock = stateNS(o.WeeklyBlockedUntil)
	}
	if o.Current != nil && o.Current.Used >= 100 && o.Current.Reset.After(now) {
		s.weeklyBlock = stateNS(o.Current.Reset)
	}
	gate, _ := decision(p, o.Current, now)
	switch {
	case a.Disabled:
		s.availability = "disabled"
	case s.weeklyBlock > 0:
		s.availability = "weekly"
	case gate == "limit":
		s.availability = "reserve"
	case s.rejectedReset > 0:
		s.availability = "five_hour"
	case a.Unavailable:
		s.availability = "unavailable"
	case gate == "unknown" || !o.Current.validForPool(now):
		s.availability = "unknown"
	case a.Provider == "claude" && fiveHourCoverage(o, now) != "measured":
		// Weekly capacity is still known. It cannot establish that the account
		// can serve traffic now, even when no five-hour window was reported.
		s.availability = "weekly_only"
	default:
		s.availability = "available"
	}
	return s
}

type stateKey struct {
	account string
	at      int64
}
type quotaStateLog struct {
	latest  map[string]quotaState
	pending map[stateKey]quotaState
	startup map[string]quotaState
}

func (l *quotaStateLog) put(s quotaState) {
	if l.latest == nil {
		l.latest = make(map[string]quotaState)
	}
	if prev, ok := l.latest[s.key]; ok {
		if s.at < prev.at {
			return
		}
		// A stream moves the next automatic check on every response. Keep
		// the latest schedule without creating a row for every request.
		cmp := s
		cmp.at, cmp.next = prev.at, prev.next
		if cmp == prev && s.at-prev.at < int64(time.Hour) {
			if prev.next == s.next {
				return
			}
			s.at = prev.at
		}
	}
	if l.pending == nil {
		l.pending = make(map[stateKey]quotaState)
	}
	k := stateKey{s.key, s.at}
	if _, exists := l.pending[k]; !exists && len(l.pending) >= maxPendingPoints {
		return
	}
	l.latest[s.key] = s
	l.pending[k] = s
}

func (r *router) noteQuotaState(a account, o observation, now time.Time) {
	r.trends.notePolicy(accountKey(a), policyFor(a, r.config.Accounts[a.ID], now))
	if !r.config.HistoryEnabled || r.config.HistoryPath == "" || now.Before(r.trends.resumedAt) {
		return
	}
	if at := r.trends.resumedAt; !at.IsZero() {
		prev := r.trends.states.latest[accountKey(a)]
		if o.Current != nil && o.Current.At.Before(at) {
			o.Current = nil
		}
		if o.FiveHour != nil && o.FiveHour.At.Before(at) {
			o.FiveHour = nil
		}
		if o.LastCheckError.Before(at) && prev.failure != stateNS(o.LastCheckError) {
			o.LastCheckError = time.Time{}
			o.LastCheckErrorClass = ""
		}
		if o.authPaused() && o.AuthPausedAt.Before(at) {
			o.AuthPausedAt = stateTime(prev.authPaused)
		}
		if o.LastCheckSuccess.Before(at) && prev.success != stateNS(o.LastCheckSuccess) {
			o.LastCheckSuccess = time.Time{}
		}
		if o.WeeklyAbsentAt.Before(at) && prev.weeklyAbsent != stateNS(o.WeeklyAbsentAt) {
			o.WeeklyAbsentAt = time.Time{}
		}
		if o.FiveHourAbsentAt.Before(at) && prev.fiveAbsent != stateNS(o.FiveHourAbsentAt) {
			o.FiveHourAbsentAt = time.Time{}
		}
		if o.LastCheckSuccess.Before(at) && o.LastCheckError.Before(at) {
			o.RefreshAfter = stateTime(prev.after)
			if o.Current == nil {
				o.NextAutoRefresh = stateTime(prev.next)
			}
		}
	}
	r.trends.states.put(quotaStateAt(a, o, r.config.Accounts[a.ID], now))
}

func (r *router) noteInventoryStates(now time.Time) {
	for id, a := range r.inventory {
		r.noteQuotaState(a, r.readings[id], now)
	}
}

func saveQuotaStates(tx *sql.Tx, batch map[stateKey]quotaState, now time.Time) error {
	cut := now.Add(-storeRetention).UnixNano()
	if _, err := tx.Exec("DELETE FROM quota_states WHERE at_ns < ?", cut); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	st, err := tx.Prepare(`INSERT OR REPLACE INTO quota_states(account,at_ns,provider,priority,disabled,unavailable,
		weekly_limit,override_until_ns,plan,weight,availability,weekly_absent_ns,five_absent_ns,
		rejected_ns,rejected_reset_ns,last_success_ns,last_error_ns,error_class,refresh_after_ns,next_check_ns,weekly_block_ns,auth_paused_ns)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, s := range batch {
		if s.at < cut || s.at > now.UnixNano() {
			continue
		}
		if _, err := st.Exec(s.key, s.at, s.provider, s.priority, s.disabled, s.unavailable, s.limit, s.override,
			s.plan.Name, s.plan.Weight, s.availability, s.weeklyAbsent, s.fiveAbsent, s.rejected, s.rejectedReset,
			s.success, s.failure, s.class, s.after, s.next, s.weeklyBlock, s.authPaused); err != nil {
			return err
		}
	}
	return nil
}

// Read only the checkpoint fields before the first inventory scan. A missing
// file or older schema means no checkpoint. Startup never waits on the writer.
func loadQuotaStates(path string, now time.Time) map[string]quotaState {
	db, err := historyDatabase(path, true)
	if err != nil || db == nil {
		return nil
	}
	defer db.Close()
	// Startup reads before the writer migrates the database. For older
	// checkpoints, count distinct checks, not repeated copies of one error.
	var hasPause bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('quota_states') WHERE name='auth_paused_ns')").Scan(&hasPause); err != nil {
		return nil
	}
	pause := "NULL"
	if hasPause {
		pause = "s.auth_paused_ns"
	}
	rows, err := db.Query(`WITH latest AS (
		SELECT account,max(at_ns) AS at_ns FROM quota_states WHERE at_ns BETWEEN ? AND ? GROUP BY account
	)
	SELECT account,plan,weight,weekly_absent_ns,five_absent_ns,
		rejected_ns,rejected_reset_ns,last_success_ns,last_error_ns,error_class,refresh_after_ns,next_check_ns,weekly_block_ns,
		coalesce(`+pause+`, CASE WHEN s.provider='claude' AND s.error_class='authentication'
			AND s.last_error_ns>s.last_success_ns AND (
				SELECT p.error_class='authentication' AND p.last_error_ns>s.last_success_ns
				FROM quota_states p WHERE p.account=s.account AND p.at_ns<s.at_ns AND p.last_error_ns<s.last_error_ns
				ORDER BY p.at_ns DESC LIMIT 1
			) THEN s.last_error_ns ELSE 0 END),
		EXISTS(SELECT 1 FROM quota_history h WHERE h.account=s.account AND h.window='weekly'
			AND h.bucket>=? AND h.observed_ns>=? AND h.observed_ns<=? AND h.reset_ns>?)
		FROM quota_states s JOIN latest USING(account,at_ns) WHERE availability<>'removed'
		ORDER BY at_ns DESC LIMIT ?`, now.Add(-storeRetention).UnixNano(), now.UnixNano(),
		historyBucket(now.Add(-poolSampleTTL)), now.Add(-poolSampleTTL).UnixNano(), now.UnixNano(), now.UnixNano(), maxPendingPoints)
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := make(map[string]quotaState)
	for rows.Next() {
		var s quotaState
		var recent bool
		if err := rows.Scan(&s.key, &s.plan.Name, &s.plan.Weight, &s.weeklyAbsent, &s.fiveAbsent, &s.rejected, &s.rejectedReset,
			&s.success, &s.failure, &s.class, &s.after, &s.next, &s.weeklyBlock, &s.authPaused, &recent); err != nil {
			return nil
		}
		if !recent || s.weeklyAbsent != 0 {
			s.next = 0
		}
		result[s.key] = s
	}
	if rows.Err() != nil {
		return nil
	}
	return result
}

// Only negative facts may affect admission. A saved percentage never goes
// into Current, even when it is recent enough to display in the pool.
func (r *router) recoverQuotaState(a account, now time.Time) {
	key := accountKey(a)
	s, ok := r.trends.states.startup[key]
	if !ok {
		return
	}
	delete(r.trends.states.startup, key)
	o := r.readings[a.ID]
	if o.Current != nil || !o.LastCheckSuccess.IsZero() || !o.LastCheckError.IsZero() {
		return
	}
	o.LastCheckSuccess, o.LastCheckError, o.LastCheckErrorClass = stateTime(s.success), stateTime(s.failure), s.class
	o.AuthPausedAt = stateTime(s.authPaused)
	o.Plan = s.plan
	o.WeeklyAbsentAt = stateTime(s.weeklyAbsent)
	if s.weeklyBlock > now.UnixNano() {
		o.WeeklyBlockedUntil = stateTime(s.weeklyBlock)
	}
	o.FiveHourAbsentAt = stateTime(s.fiveAbsent)
	if s.rejected > 0 && s.rejectedReset > now.UnixNano() {
		o.FiveHour = &sessionSample{At: stateTime(s.rejected), Reset: stateTime(s.rejectedReset), Rejected: true}
		o.FiveHourSource = "saved"
	}
	o.RefreshAfter = stateTime(s.after)
	if !o.authPaused() && r.config.Accounts[a.ID].Limit == nil {
		o.NextAutoRefresh = stateTime(s.next)
	}
	if !o.authPaused() && o.RefreshAfter.After(now) && o.RefreshAfter.After(o.NextAutoRefresh) {
		o.NextAutoRefresh = o.RefreshAfter
	}
	r.readings[a.ID] = o
}
