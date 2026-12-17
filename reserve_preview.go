package main

import (
	"slices"
	"time"
)

type reservePreviewRequest struct {
	ID   string `json:"account_id"`
	Mode string `json:"mode"`
	Keep int    `json:"keep"`
}

func (q reservePreviewRequest) valid() bool {
	if q.ID == "" {
		return false
	}
	switch q.Mode {
	case "all":
		return q.Keep == 0
	case "15m", "session", "week":
		return q.Keep > 0 && q.Keep < 100
	}
	return false
}

type reservePreview struct {
	NextReset    time.Time `json:"next_reset"`
	AddedSeconds float64   `json:"added_seconds"`
	GapSeconds   float64   `json:"gap_seconds"`
}

// Only an open release dialog requests a replay. Use the same frozen demand
// and account weights as the dashboard, including other active releases.
func (r *router) previewReserve(q reservePreviewRequest, now time.Time) *reservePreview {
	_, plans := r.dashboardSnapshot(now)
	for provider, p := range plans {
		key := accountKey(account{Provider: provider, ID: q.ID})
		if _, ok := p.Windows[key]; ok {
			return p.previewRelease(key, q.Mode, q.Keep)
		}
	}
	return nil
}

func (p *capacityPlan) previewRelease(key, mode string, keep int) *reservePreview {
	if len(p.Resets) == 0 {
		return nil
	}
	i := slices.IndexFunc(p.members, func(m capacityMember) bool { return m.key == key })
	if i < 0 {
		return nil
	}
	m := p.members[i]
	limit := 100 - float64(keep)
	if m.currentLimit >= limit || m.used >= limit {
		return nil
	}
	next := p.Resets[0].At
	gap := func(plan *capacityPlan) time.Duration {
		if len(plan.Gaps) > 0 && plan.Gaps[0].Start.Before(next) {
			return next.Sub(plan.Gaps[0].Start)
		}
		return 0
	}
	extra := m.weight * (limit - max(m.used, m.currentLimit))
	run := func(end time.Time) (time.Duration, float64) {
		members := slices.Clone(p.members)
		members[i].left += extra
		alt := p.scenario()
		alt.Remaining += extra
		alt.End = end
		alt.project(members, p.rate, nil, false)
		return gap(&alt), members[i].left
	}
	// A temporary grant only saves quota spent before expiry. A continuous
	// single session can keep going if it actually claims the grant in time.
	if deadline := p.Start.Add(15 * time.Minute); (mode == "15m" || mode == "session") && deadline.Before(next) {
		_, left := run(deadline)
		if extra-left <= 1e-10 {
			extra = 0
		} else if mode == "15m" {
			extra -= left
		}
	}
	remaining, _ := run(next)
	return &reservePreview{NextReset: next, AddedSeconds: max(0, gap(p)-remaining).Seconds(), GapSeconds: remaining.Seconds()}
}
