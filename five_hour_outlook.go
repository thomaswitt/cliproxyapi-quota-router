package main

import (
	"math"
	"time"
)

type fiveHourOutlook struct {
	At      time.Time                `json:"at"`
	Blocks  map[string]fiveHourBlock `json:"blocks,omitempty"`
	Gaps    []interruption           `json:"gaps,omitempty"`
	Unknown int                      `json:"unknown"`
	Mixed   bool                     `json:"mixed,omitempty"`
	Rate    float64                  `json:"rate,omitempty"`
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
		end := weeklyHoldUntil(a, o.At)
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

// Weekly and five-hour percentage points are separate budgets. Carry the
// observed short-term demand across a handoff, scaling by relative plan
// size. A quiet fallback contributes its balance without diluting the pace.
func shortTermOutlook(rows []row, now time.Time, plan *capacityPlan) *fiveHourOutlook {
	o := &fiveHourOutlook{At: now, Blocks: make(map[string]fiveHourBlock)}
	accounts := make(map[string]row, len(rows))
	for _, a := range rows {
		key := a.Forecast.PoolKey
		accounts[key] = a
		weekly := weeklyHoldUntil(a, now)
		h := a.FiveHour
		if confirmedFiveHour(h, now) {
			if h.Reset.After(weekly) {
				o.Blocks[key] = fiveHourBlock{interruption{now, h.Reset}, true}
			}
			continue
		}
		if weekly.After(now) {
			continue
		}
		if a.Gate == "unknown" {
			o.Unknown++
			continue
		}
		switch fiveHourCoverage(a.observation, now) {
		case "unknown":
			o.Unknown++
		case "measured":
			if plan == nil {
				f := a.Forecast.FiveHour
				if f == nil {
					o.Unknown++
				} else if !f.LimitAt.IsZero() && f.LimitAt.Before(f.Reset) {
					o.Blocks[key] = fiveHourBlock{interruption{f.LimitAt, f.Reset}, false}
				}
			}
		}
	}
	if plan == nil {
		o.withoutPlan(rows)
		return o
	}
	members := make([]shortMember, len(plan.members))
	var weight float64
	var measured int
	for i, m := range plan.members {
		a := accounts[m.key]
		s := &members[i]
		s.capacityMember = m
		s.fiveLeft = math.Inf(1)
		s.weeklyHold = a.WeeklyBlockedUntil
		h := a.FiveHour
		if confirmedFiveHour(h, now) {
			s.fiveLeft, s.fiveReset = 0, h.Reset
		} else if fiveHourCoverage(a.observation, now) == "measured" {
			s.fiveLeft, s.fiveReset = (100-*h.Used)*m.weight, h.Reset
			if m.left > 0 && !s.weeklyHold.After(now) {
				if a.Gate != "unknown" {
					measured++
				}
				if f := a.Forecast.FiveHour; f != nil {
					o.Rate += m.weight * f.Rate
					// The estimate starts at the reading, not at each redraw.
					s.fiveLeft -= m.weight * f.Rate * now.Sub(h.At).Hours()
					if s.fiveLeft <= 0 {
						o.Blocks[m.key] = fiveHourBlock{interruption{now, h.Reset}, false}
					}
				}
			}
		}
		if m.left > 0 {
			if weight != 0 && weight != m.weight {
				o.Mixed = true
			}
			weight = m.weight
		}
	}
	if o.Rate == 0 {
		o.Unknown += measured
	}
	o.simulate(plan, members)
	return o
}

// Each step ends at a reset, a change in weekly pace or the selected
// account's first cutoff. Never predict a second unobserved short window.
func (o *fiveHourOutlook) simulate(p *capacityPlan, members []shortMember) {
	end := o.At.Add(fiveHours)
	for at := o.At; at.Before(end); {
		until := at.Truncate(time.Hour).Add(time.Hour)
		if until.After(end) {
			until = end
		}
		var next *shortMember
		held := false
		for i := range members {
			m := &members[i]
			if m.reset.Equal(at) {
				m.left = m.limit * m.weight
			}
			if m.fiveReset.Equal(at) {
				m.fiveLeft = math.Inf(1)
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
			if held {
				o.addGap(at, until)
			}
			at = until
			continue
		}
		weekly := p.rate(at)
		hours := until.Sub(at).Hours()
		if weekly > 0 {
			hours = min(hours, next.left/weekly)
		}
		if o.Rate > 0 {
			hours = min(hours, next.fiveLeft/o.Rate)
		}
		stop := at.Add(max(time.Nanosecond, time.Duration(math.Round(hours*float64(time.Hour)))))
		next.left -= weekly * hours
		next.fiveLeft -= o.Rate * hours
		if next.left <= 1e-10 {
			next.left = 0
		}
		if next.fiveLeft <= 1e-10 {
			next.fiveLeft = 0
			if stop.Before(next.fiveReset) && (next.left > 0 || next.reset.Before(next.fiveReset)) {
				o.Blocks[next.key] = fiveHourBlock{interruption{stop, next.fiveReset}, false}
			}
		}
		at = stop
	}
}

func (o *fiveHourOutlook) addGap(start, end time.Time) {
	if n := len(o.Gaps); n > 0 && o.Gaps[n-1].End.Equal(start) {
		o.Gaps[n-1].End = end
	} else {
		o.Gaps = append(o.Gaps, interruption{start, end})
	}
}
