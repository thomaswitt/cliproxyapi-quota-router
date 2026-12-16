package main

import (
	"sort"
	"time"
)

// Keep only policy changes, not hourly quota-state heartbeats. A reserve
// released today cannot make yesterday's blocked hours count as quiet time.
type capacityPolicy struct {
	at, override int64
	limit        float64
}

func policyFor(a account, p rule, now time.Time) capacityPolicy {
	v := capacityPolicy{at: now.UnixNano()}
	if a.Disabled {
		return v
	}
	v.limit = 100
	if p.Limit != nil {
		v.limit = *p.Limit
		if p.Until != nil {
			v.override = stateNS(*p.Until)
		}
	}
	return v
}

func (h *quotaHistory) notePolicy(key string, p capacityPolicy) {
	if h.policies == nil {
		h.policies = make(map[string][]capacityPolicy)
	}
	list := h.policies[key]
	if n := len(list); n > 0 {
		if p.at < list[n-1].at {
			return
		}
		if p.at == list[n-1].at {
			list = list[:n-1]
		}
	}
	for len(list) > 1 && list[1].at <= p.at-int64(week) {
		list = list[1:]
	}
	if n := len(list); n == 0 || p.limit != list[n-1].limit || p.override != list[n-1].override {
		list = append(list, p)
	}
	h.policies[key] = list
}

func (h *quotaHistory) policyAt(key string, at, reset time.Time, fallback float64) (limit float64, next time.Time) {
	list := h.policies[key]
	ns := at.UnixNano()
	i := sort.Search(len(list), func(i int) bool { return list[i].at > ns })
	if i < len(list) {
		next = stateTime(list[i].at)
	}
	if i == 0 {
		return fallback, next
	}
	p := list[i-1]
	if p.override > ns && sameWindow(stateTime(p.override), reset, at) {
		if next.IsZero() || p.override < next.UnixNano() {
			next = stateTime(p.override)
		}
		return 100, next
	}
	return p.limit, next
}

// Include the last policy before the rolling cutoff. A quiet account may
// have unchanged settings for the whole week.
func (s *historyStore) loadPolicies(h *quotaHistory, now time.Time) error {
	rows, err := s.db.Query(`WITH prior AS (
		SELECT account,max(at_ns) AS at_ns FROM quota_states WHERE at_ns < ?1 GROUP BY account
	)
	SELECT account,at_ns,disabled OR availability='removed',coalesce(weekly_limit,100),override_until_ns
	FROM quota_states WHERE at_ns BETWEEN ?1 AND ?2 OR (account,at_ns) IN (SELECT account,at_ns FROM prior)
	ORDER BY account,at_ns`, now.Add(-week).UnixNano(), now.UnixNano())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var p capacityPolicy
		var disabled bool
		if err := rows.Scan(&key, &p.at, &disabled, &p.limit, &p.override); err != nil {
			return err
		}
		if disabled {
			p.limit, p.override = 0, 0
		}
		h.notePolicy(key, p)
	}
	return rows.Err()
}

// Changes observed in memory take precedence while the writer is starting,
// including any transitions during a pause in SQLite recording.
func (h *quotaHistory) mergePolicies(live map[string][]capacityPolicy) {
	for key, changes := range live {
		if len(changes) == 0 {
			continue
		}
		list := h.policies[key]
		if len(list) > 0 {
			i := sort.Search(len(list), func(i int) bool { return list[i].at >= changes[0].at })
			h.policies[key] = list[:i]
		}
		for _, p := range changes {
			h.notePolicy(key, p)
		}
	}
}
