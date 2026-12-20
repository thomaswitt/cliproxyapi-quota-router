package main

import (
	"math"
	"slices"
	"time"
)

type fiveHourOutlook struct {
	At           time.Time                 `json:"at"`
	Blocks       map[string]fiveHourBlock  `json:"blocks,omitempty"`
	Available    map[string][]interruption `json:"available,omitempty"`
	Gaps         []interruption            `json:"gaps,omitempty"`
	Unknown      int                       `json:"unknown"`
	Mixed        bool                      `json:"mixed,omitempty"`
	Rate         float64                   `json:"rate,omitempty"`
	MissingKeys  []string                  `json:"missing_keys,omitempty"`
	CoveredUntil time.Time                 `json:"covered_until,omitzero"`
	PossibleGaps []interruption            `json:"possible_gaps,omitempty"`
	Options      *fiveHourOptions          `json:"options,omitempty"`
}

type interruption struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

type fiveHourBlock struct {
	interruption
	Confirmed bool `json:"confirmed"`
}

type shortMember struct {
	capacityMember
	fiveLeft   float64
	fiveFull   float64
	fiveReset  time.Time
	weeklyHold time.Time
}

// A rejection or 100% reading remains conclusive until reset, even after
// traffic stops. Positive balances and rates need current observations.
func confirmedFiveHour(h *sessionSample, now time.Time) bool {
	return h != nil && !h.At.After(now) && h.Reset.After(now) &&
		(h.Rejected || h.Used != nil && *h.Used >= 100)
}

func weeklyHoldUntil(a row, now time.Time) time.Time {
	until := a.WeeklyBlockedUntil
	w := a.Current
	if w == nil {
		w = a.poolBalance(now)
	}
	if w != nil && !w.At.After(now) && w.Reset.After(until) &&
		(w.Used >= 100 || !a.Override && a.Policy.Limit != nil && w.Used >= *a.Policy.Limit) {
		until = w.Reset
	}
	return until
}

// A cold start can leave the weekly model unavailable even when the last
// usable account is blocked. Only intersect known limits in this case.
func (o *fiveHourOutlook) withoutPlan(rows []row) {
	start, until := o.At, o.At.Add(fiveHours)
	for _, a := range rows {
		end := a.retryWithGrace(weeklyHoldUntil(a, o.At), o.At)
		if b, ok := o.Blocks[a.Forecast.PoolKey]; ok && b.End.After(end) {
			if b.Start.After(start) {
				start = b.Start
			}
			end = b.End
		}
		if end.Before(until) {
			until = end
		}
	}
	if len(o.Blocks) > 0 && until.After(start) {
		o.Gaps = append(o.Gaps, interruption{start, until})
	}
}

func (o *fiveHourOutlook) missing(key string) {
	o.Unknown++
	o.MissingKeys = append(o.MissingKeys, key)
}

func shortWeight(a row) float64 {
	if w := a.Forecast.FiveHourWeight; w > 0 {
		return w
	}
	return float64(a.Plan.Weight)
}

// Weekly and five-hour percentage points use separate denominators. A
// measured short-window weight must never change the weekly allowance.
func shortTermOutlook(rows []row, now time.Time, plan *capacityPlan) *fiveHourOutlook {
	o := &fiveHourOutlook{At: now, Blocks: make(map[string]fiveHourBlock)}
	accounts := make(map[string]row, len(rows))
	var weeklyTotal, shortTotal, pooled float64
	teamWeight := 5.0
	for _, a := range rows {
		key := a.Forecast.PoolKey
		accounts[key] = a
		weeklyTotal += float64(a.Plan.Weight)
		shortTotal += shortWeight(a)
		if a.Forecast.FiveHourTeamWeight > 0 {
			teamWeight = a.Forecast.FiveHourTeamWeight
		} else if a.Plan.Name == "Team" && a.Plan.Weight == 5 {
			teamWeight = shortWeight(a)
		}
		if a.Forecast.FiveHourPoolRate != 0 {
			pooled = a.Forecast.FiveHourPoolRate
		}
		weekly := a.retryWithGrace(weeklyHoldUntil(a, now), now)
		h := a.FiveHour
		if confirmedFiveHour(h, now) {
			if retry := a.retryWithGrace(h.Reset, now); retry.After(weekly) {
				o.Blocks[key] = fiveHourBlock{interruption{now, retry}, true}
			}
			continue
		}
		if plan != nil || weekly.After(now) {
			continue
		}
		coverage := fiveHourCoverage(a.observation, now)
		if a.Gate == "unknown" || coverage == "unknown" {
			o.missing(key)
		} else if coverage == "measured" {
			f := a.Forecast.FiveHour
			if f == nil {
				o.Unknown++
			} else if !f.LimitAt.IsZero() && f.LimitAt.Before(f.Reset) {
				o.Blocks[key] = fiveHourBlock{interruption{f.LimitAt, f.Reset}, false}
			}
		}
	}
	if plan == nil {
		o.withoutPlan(rows)
		return o
	}
	end := now.Add(fiveHours)
	members := make([]shortMember, len(plan.members))
	var weight float64
	var available int
	for i, m := range plan.members {
		a := accounts[m.key]
		s := &members[i]
		s.capacityMember = m
		s.weeklyHold = a.WeeklyBlockedUntil
		if reset := weeklyHoldUntil(a, now); a.retryWithGrace(reset, now).After(reset) {
			s.weeklyHold = a.NextRetry
		}
		if !s.weeklyHold.Before(end) || (m.left <= 0 && (!m.reset.Before(end) || m.limit <= 0)) {
			continue
		}
		s.fiveFull = 100
		if shortTotal > 0 {
			s.fiveFull *= shortWeight(a) / shortTotal
		}
		if weight != 0 && weight != s.fiveFull {
			o.Mixed = true
		}
		weight = s.fiveFull
		if o.applyShortBalance(s, a, pooled) {
			available++
		}
	}
	if pooled > 0 {
		o.Rate = pooled
	}
	if o.Rate <= 0 {
		// Even without a short pace a *confirmed* hold can coincide with
		// depletion of the other accounts' weekly balances. Test this with
		// every unconfirmed account allowed to serve at zero short cost.
		o.Unknown += available
		for i := range members {
			m := &members[i]
			if !confirmedFiveHour(accounts[m.key].FiveHour, now) {
				m.fiveLeft = m.fiveFull
			}
		}
	} else if o.Unknown != 0 {
		o.withoutPlan(rows)
		worst := &fiveHourOutlook{At: now, Rate: o.Rate, Blocks: make(map[string]fiveHourBlock)}
		deficits := worst.simulate(plan, members, 1, time.Time{})
		// Show how far known balances stretch. Weekly limits can stop
		// coverage before the first possible five-hour gap.
		if len(deficits) == 0 {
			o.CoveredUntil = end
		} else if deficits[0].start.After(now) {
			o.CoveredUntil = deficits[0].start
		}
		o.PossibleGaps = worst.Gaps
		return o
	} else {
		o.Available = make(map[string][]interruption)
	}
	if len(rows) > 0 && rows[0].Provider == "claude" && weeklyTotal > 0 && shortTotal > 0 && o.Rate > 0 {
		deficits := o.simulate(plan, slices.Clone(members), 1, time.Time{})
		o.Options = o.options(plan, members, deficits, weeklyTotal, shortTotal, teamWeight)
	} else {
		o.simulate(plan, members, 1, time.Time{})
	}
	return o
}

// A fresh, explicitly absent window contributes one full budget. A stale
// reading contributes zero to the conditional projection until a known reset.
// Return whether this account needs a pace estimate now.
func (o *fiveHourOutlook) applyShortBalance(m *shortMember, a row, pooled float64) bool {
	h := a.FiveHour
	if h != nil && !h.At.After(o.At) && h.Reset.After(o.At) {
		m.fiveReset = h.Reset
	}
	if confirmedFiveHour(h, o.At) {
		m.fiveReset = a.retryWithGrace(h.Reset, o.At)
		return false
	}
	coverage := fiveHourCoverage(a.observation, o.At)
	if a.Gate == "unknown" || coverage == "unknown" {
		o.missing(m.key)
		if a.Gate == "unknown" {
			m.fiveReset = time.Time{}
		}
		return false
	}
	active := m.left > 0 && !m.weeklyHold.After(o.At)
	if coverage == "absent" {
		m.fiveLeft = m.fiveFull
		return active
	}
	m.fiveLeft = (100 - *h.Used) * m.fiveFull / 100
	if f := a.Forecast.FiveHour; active && f != nil && pooled >= 0 {
		rate := f.Rate * m.fiveFull / 100
		if pooled == 0 {
			o.Rate += rate
		}
		// Account-specific age correction only, not a second source of pool demand.
		m.fiveLeft -= rate * o.At.Sub(h.At).Hours()
		if m.fiveLeft <= 0 {
			o.Blocks[m.key] = fiveHourBlock{interruption{o.At, h.Reset}, false}
		}
	}
	return active
}

// Within the next five hours a known reset restores exactly one full
// short budget. Each spend step ends at a reset, hour or budget cutoff.
// Trials stop at the first unmet interval and never mutate the published plan.
func (o *fiveHourOutlook) simulate(p *capacityPlan, members []shortMember, scale float64, reduceUntil time.Time) []shortDeficit {
	var deficits []shortDeficit
	trial := !reduceUntil.IsZero()
	end := o.At.Add(fiveHours)
	for at := o.At; at.Before(end); {
		until := at.Truncate(time.Hour).Add(time.Hour)
		if until.After(end) {
			until = end
		}
		weekly, short := p.rate(at), o.Rate
		if at.Before(reduceUntil) {
			weekly *= scale
			short *= scale
			if until.After(reduceUntil) {
				until = reduceUntil
			}
		}
		var next *shortMember
		held := false
		for i := range members {
			m := &members[i]
			if m.reset.Equal(at) {
				m.left = m.limit * m.weight
			}
			if m.fiveReset.Equal(at) {
				m.fiveLeft = m.fiveFull
			}
			for _, edge := range []time.Time{m.reset, m.fiveReset, m.weeklyHold} {
				if edge.After(at) && edge.Before(until) {
					until = edge
				}
			}
			if m.left <= 0 || m.weeklyHold.After(at) {
				continue
			}
			if m.fiveLeft <= 0 {
				held = true
			} else if next == nil || spendFirst(&m.capacityMember, &next.capacityMember, at, false) {
				next = m
			}
		}
		if next == nil {
			if short > 0 || weekly > 0 {
				deficits = append(deficits, shortDeficit{at, until, weekly})
				if trial {
					return deficits
				}
			}
			if !trial && held {
				o.Gaps = appendGap(o.Gaps, at, until)
			}
			at = until
			continue
		}
		hours := until.Sub(at).Hours()
		if weekly > 0 {
			hours = min(hours, next.left/weekly)
		}
		if short > 0 {
			hours = min(hours, next.fiveLeft/short)
		}
		stop := at.Add(max(time.Nanosecond, time.Duration(math.Round(hours*float64(time.Hour)))))
		// Record every eligible account, including idle backups. A reset
		// can open a second interval that a later cutoff closes again.
		if !trial && o.Available != nil {
			for i := range members {
				m := &members[i]
				if m.left > 0 && m.fiveLeft > 0 && !m.weeklyHold.After(at) {
					o.Available[m.key] = appendGap(o.Available[m.key], at, stop)
				}
			}
		}
		next.left -= weekly * hours
		next.fiveLeft -= short * hours
		if next.left <= 1e-10 {
			next.left = 0
		}
		if next.fiveLeft <= 1e-10 {
			next.fiveLeft = 0
			if !trial && stop.Before(next.fiveReset) && (next.left > 0 || next.reset.Before(next.fiveReset)) {
				o.Blocks[next.key] = fiveHourBlock{interruption{stop, next.fiveReset}, false}
			}
		}
		at = stop
	}
	return deficits
}

func appendGap(gaps []interruption, start, end time.Time) []interruption {
	if n := len(gaps); n > 0 && gaps[n-1].End.Equal(start) {
		gaps[n-1].End = end
		return gaps
	}
	return append(gaps, interruption{start, end})
}
