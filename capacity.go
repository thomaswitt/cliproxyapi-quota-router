package main

import (
	"math"
	"sort"
	"time"
)

// All quantities are percentage points of the full weighted weekly pool.
// Five-hour limits, model restrictions and actual binding order are separate.
type capacityPlan struct {
	Start             time.Time       `json:"start"`
	End               time.Time       `json:"end"`
	Mode              string          `json:"mode"`
	ObservedHours     float64         `json:"observed_hours"`
	Remaining         float64         `json:"remaining"`
	DemandPerDay      float64         `json:"demand_per_day"`
	SustainablePerDay float64         `json:"sustainable_per_day"`
	Unmet             float64         `json:"unmet"`
	Unused            float64         `json:"unused"`
	Points            []capacityPoint `json:"points"`
	Gaps              []capacityGap   `json:"gaps"`
	Resets            []capacityReset `json:"resets"`
}
type capacityPoint struct {
	At        time.Time `json:"at"`
	Remaining float64   `json:"remaining"`
}
type capacityGap struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Unmet float64   `json:"unmet"`
}
type capacityReset struct {
	At        time.Time `json:"at"`
	Unused    float64   `json:"unused"`
	Added     float64   `json:"added"`
	Remaining float64   `json:"remaining"`
}

type capacityMember struct {
	key                               string
	reset                             time.Time
	weight, used, limit, currentLimit float64
	trend                             float64
	seconds                           int64
}

// Use a different demand curve only after observing both busy and quiet hours.
// The profile is indexed by UTC hour so it is independent of host timezone.
type demandProfile struct {
	hours, spent [24]float64
}

func (d *demandProfile) observe(from, to time.Time, pace float64) {
	for from.Before(to) {
		boundary := from.Truncate(time.Hour).Add(time.Hour)
		if boundary.After(to) {
			boundary = to
		}
		hour := from.UTC().Hour()
		dt := boundary.Sub(from).Hours()
		d.hours[hour] += dt
		d.spent[hour] += pace * dt
		from = boundary
	}
}

func (d *demandProfile) rates(p *capacityPlan) [24]float64 {
	var total float64
	complete := true
	for i, n := range d.hours {
		p.ObservedHours += n
		total += d.spent[i]
		complete = complete && n >= 1
	}
	var hourly [24]float64
	if p.ObservedHours < 1.0/6 || total <= 1e-8 {
		return hourly
	}
	p.Mode = "average"
	avg := total / p.ObservedHours
	if complete && p.ObservedHours >= 36 {
		p.Mode = "hourly"
	}
	for i := range hourly {
		hourly[i] = avg
		if p.Mode == "hourly" {
			// Shrink the estimate toward the mean until multiple days are available.
			hourly[i] = (d.spent[i] + avg) / (d.hours[i] + 1)
		}
		p.DemandPerDay += hourly[i]
	}
	return hourly
}

// A policy change can split the interval between two checks. A jump after
// releasing a reserve belongs to the time the account could actually serve.
func (h *quotaHistory) spendableHours(m capacityMember, x quotaPoint, from, to time.Time) float64 {
	var elapsed time.Duration
	for from.Before(to) {
		limit, next := h.policyAt(m.key, from, x.Reset, m.limit)
		if next.IsZero() || next.After(to) {
			next = to
		}
		if x.Used < limit {
			elapsed += next.Sub(from)
		}
		from = next
	}
	return elapsed.Hours()
}

// Resolve small downward corrections against preceding increases before
// allocating demand to hours. Each continuous run contributes exactly its
// net increase. Neither a reset nor a missing stretch cancels earlier usage.
func (h *quotaHistory) intervalRates(m capacityMember, points []quotaPoint, since time.Time) []float64 {
	rates := make([]float64, len(points))
	for i := 0; i+1 < len(points); {
		if !points[i+1].At.After(since) {
			i++
			continue
		}
		end := i
		for end+1 < len(points) {
			x, y := points[end], points[end+1]
			if !y.At.After(x.At) || y.At.Sub(x.At) > poolMaxGap || !sameTrend(x, y) {
				break
			}
			end++
		}
		if i == end {
			i++
			continue
		}
		start, base := points[i].At, points[i].Used
		if start.Before(since) {
			next := points[i+1]
			base += (next.Used - base) * float64(since.Sub(start)) / float64(next.At.Sub(start))
			start = since
		}
		high := max(base, points[end].Used)
		for j := end - 1; j >= i; j-- {
			left := points[j].At
			low := max(base, min(points[j].Used, high))
			if j == i {
				left, low = start, base
			}
			if high > low {
				if hours := h.spendableHours(m, points[j], left, points[j+1].At); hours > 0 {
					rates[j] = (high - low) / hours
				}
			}
			high = low
		}
		i = end + 1
	}
	return rates
}

// Sweep the non-overlapping reading intervals of each member together. A gap
// on even one account is unknown usage. A fully depleted pool conceals demand.
// Never learn either as an hour of sleep.
func observedDemand(h *quotaHistory, members []capacityMember, now time.Time) demandProfile {
	var d demandProfile
	if h == nil {
		var rate float64
		for _, m := range members {
			rate += m.trend * m.weight
			d.hours[0] = max(d.hours[0], float64(m.seconds)/3600)
		}
		d.spent[0] = rate * d.hours[0]
		return d
	}
	series := make([][]quotaPoint, len(members))
	rates := make([][]float64, len(members))
	for i, m := range members {
		series[i] = h.series[seriesKey{m.key, "weekly"}]
		rates[i] = h.intervalRates(m, series[i], now.Add(-week))
	}
next:
	for at := now.Add(-week); at.Before(now); {
		until := now
		var pace float64
		available := false
		for i, m := range members {
			s := series[i]
			for len(s) >= 2 && !s[1].At.After(at) {
				s = s[1:]
				rates[i] = rates[i][1:]
			}
			series[i] = s
			if len(s) < 2 || s[1].At.After(now) {
				return d
			}
			x, y := s[0], s[1]
			if x.At.After(at) {
				at = x.At
				continue next
			}
			dt := y.At.Sub(x.At)
			if dt > poolMaxGap || !sameTrend(x, y) {
				at = y.At
				continue next
			}
			if y.At.Before(until) {
				until = y.At
			}
			limit, change := h.policyAt(m.key, at, x.Reset, m.limit)
			if !change.IsZero() && change.Before(until) {
				until = change
			}
			if x.Used < limit {
				available = true
				pace += m.weight * rates[i][0]
			}
		}
		if available {
			d.observe(at, until, pace)
		}
		at = until
	}
	return d
}

func poolGroups(rows []row) map[string][]row {
	groups := make(map[string][]row)
	for _, a := range rows {
		if a.inPool() {
			groups[a.Provider] = append(groups[a.Provider], a)
		}
	}
	return groups
}

func (h *quotaHistory) capacity(rows []row, now time.Time) map[string]*capacityPlan {
	plans := make(map[string]*capacityPlan)
	for provider, group := range poolGroups(rows) {
		if p := planCapacity(h, group, now); p != nil {
			plans[provider] = p
		}
	}
	return plans
}

func planCapacity(h *quotaHistory, rows []row, now time.Time) *capacityPlan {
	now = now.UTC()
	var members []capacityMember
	var weight float64
	for _, a := range rows {
		if !a.inPool() {
			continue
		}
		w := a.Current
		if w == nil && a.WeeklyAbsentAt.IsZero() {
			w = a.Forecast.PoolSample
		}
		if w == nil || w.At.After(now) || now.Sub(w.At) > poolSampleTTL || !w.Reset.After(now) ||
			!(w.Used >= 0 && w.Used <= 100) {
			return nil
		}
		limit := 100.0
		if a.Policy.Limit != nil {
			limit = *a.Policy.Limit
		}
		m := capacityMember{key: accountKey(a.account), reset: w.Reset.UTC(), weight: float64(a.Plan.Weight),
			used: w.Used, limit: limit, currentLimit: limit, trend: a.Forecast.PoolRate, seconds: a.Forecast.PoolSeconds}
		if a.Override {
			m.currentLimit = 100
		}
		members = append(members, m)
		weight += m.weight
	}
	if len(members) == 0 {
		return nil
	}
	if len(members) == 1 {
		members[0].weight, weight = 1, 1
	}
	sort.Slice(members, func(i, j int) bool {
		a, b := members[i], members[j]
		if a.reset.Equal(b.reset) {
			return a.key < b.key
		}
		return a.reset.Before(b.reset)
	})
	p := &capacityPlan{Start: now, End: now.Add(week), Gaps: []capacityGap{}, Resets: []capacityReset{}}
	var trend float64
	for i := range members {
		m := &members[i]
		if m.weight <= 0 {
			return nil
		}
		m.weight /= weight
		p.Remaining += m.balance()
		p.SustainablePerDay += m.weight * m.limit / 7
		trend += m.weight * m.trend
	}
	// Reuse the pool's minimum of three distinct readings over ten minutes.
	if !(trend > 0) || math.IsInf(trend, 0) {
		return nil
	}
	d := observedDemand(h, members, now)
	hourly := d.rates(p)
	if p.DemandPerDay <= 0 {
		return nil
	}
	p.project(members, hourly)
	return p
}

func (m capacityMember) balance() float64 { return m.weight * max(0, m.currentLimit-m.used) }

// Spend the soonest-expiring balance first. The next window of each account
// lasts beyond the horizon, so renewed capacity is always spent last.
func (p *capacityPlan) project(members []capacityMember, hourly [24]float64) {
	left := p.Remaining
	var spent float64
	p.Points = make([]capacityPoint, 1, 169)
	p.Points[0] = capacityPoint{p.Start, left}
	tick := p.Start.Add(time.Hour)
	for at := p.Start; at.Before(p.End); {
		until := at.Truncate(time.Hour).Add(time.Hour)
		if tick.Before(until) {
			until = tick
		}
		if len(members) > 0 && members[0].reset.Before(until) {
			until = members[0].reset
		}
		pace := hourly[at.Hour()]
		demand := pace * until.Sub(at).Hours()
		if shortage := demand - left; shortage > 1e-9 {
			start := at.Add(time.Duration(left / pace * float64(time.Hour)))
			n := len(p.Gaps)
			if n > 0 && p.Gaps[n-1].End.Equal(start) {
				p.Gaps[n-1].End = until
				p.Gaps[n-1].Unmet += shortage
			} else {
				p.Gaps = append(p.Gaps, capacityGap{start, until, shortage})
			}
			p.Unmet += shortage
		}
		spent += min(left, demand)
		left = max(0, left-demand)
		if len(members) > 0 && members[0].reset.Equal(until) {
			reset := capacityReset{At: until}
			for len(members) > 0 && members[0].reset.Equal(until) {
				m := members[0]
				reset.Unused += max(0, m.balance()-spent)
				spent = max(0, spent-m.balance())
				reset.Added += m.weight * m.limit
				members = members[1:]
			}
			left = max(0, left-reset.Unused) + reset.Added
			reset.Remaining = left
			p.Unused += reset.Unused
			p.Resets = append(p.Resets, reset)
		}
		if until.Equal(tick) {
			p.Points = append(p.Points, capacityPoint{tick, left})
			tick = tick.Add(time.Hour)
		}
		at = until
	}
}
