package main

import (
	"math"
	"slices"
	"sort"
	"time"
)

// All quantities are percentage points of the full weighted weekly pool.
// Five-hour limits, model restrictions and actual binding order are separate.
type capacityPlan struct {
	Start             time.Time                  `json:"start"`
	End               time.Time                  `json:"end"`
	Mode              string                     `json:"mode"`
	ObservedHours     float64                    `json:"observed_hours"`
	Remaining         float64                    `json:"remaining"`
	DemandPerDay      float64                    `json:"demand_per_day"`
	SustainablePerDay float64                    `json:"sustainable_per_day"`
	GapFreeFactor     *float64                   `json:"gap_free_factor,omitempty"`
	Unmet             float64                    `json:"unmet"`
	Unused            float64                    `json:"unused"`
	Points            []capacityPoint            `json:"points"`
	Gaps              []capacityGap              `json:"gaps"`
	Resets            []capacityReset            `json:"resets"`
	Windows           map[string]*capacityWindow `json:"windows"`
	Workweek          *capacityScenario          `json:"workweek,omitempty"`
	ResetFirst        *resetScenario             `json:"reset_first,omitempty"`
	// Private copies allow Statistics to replay the forecast after releasing the router lock.
	members []capacityMember
	hourly  [24]float64
}

type resetScenario struct {
	Unmet      float64 `json:"unmet"`
	Unused     float64 `json:"unused"`
	GapSeconds float64 `json:"gap_seconds"`
}

func (p *capacityPlan) compareResets() {
	if p == nil || len(p.members) < 2 {
		return
	}
	alt := p.scenario()
	alt.project(slices.Clone(p.members), p.rate, nil, true)
	p.ResetFirst = &resetScenario{Unmet: alt.Unmet, Unused: alt.Unused}
	for _, gap := range alt.Gaps {
		p.ResetFirst.GapSeconds += gap.End.Sub(gap.Start).Seconds()
	}
}

func (p *capacityPlan) scenario() capacityPlan {
	return capacityPlan{Start: p.Start, End: p.End, Remaining: p.Remaining, Gaps: []capacityGap{}}
}

func (p *capacityPlan) rate(at time.Time) float64 { return p.hourly[at.Hour()] }

// Average demand per calendar day and uncovered demand over the same 168h.
type capacityScenario struct {
	DemandPerDay  float64       `json:"demand_per_day"`
	GapFreeFactor *float64      `json:"gap_free_factor,omitempty"`
	Unmet         float64       `json:"unmet"`
	Gaps          []capacityGap `json:"gaps"`
}

// Each account resets at most once in the seven-day projection. Limits are
// unweighted account points. A temporary reserve release expires at Reset.
type capacityWindow struct {
	Reset       time.Time `json:"reset"`
	LimitAt     time.Time `json:"limit_at,omitzero"`
	NextLimitAt time.Time `json:"next_limit_at,omitzero"`
	Remaining   float64   `json:"remaining"`
	Limit       float64   `json:"limit"`
	NextLimit   float64   `json:"next_limit"`
	Weight      int       `json:"weight"`
	Priority    int       `json:"priority"`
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
	priority                          int
	reset                             time.Time
	weight, used, limit, currentLimit float64
	trend                             float64
	seconds                           int64
	left                              float64
}

// Use a different demand curve only after observing both busy and quiet hours.
// The profile is indexed by UTC hour so it is independent of host timezone.
type demandProfile struct {
	elapsed [24]time.Duration
	spent   [24]float64
}

func (d *demandProfile) observe(from, to time.Time, pace float64) {
	for from.Before(to) {
		boundary := from.Truncate(time.Hour).Add(time.Hour)
		if boundary.After(to) {
			boundary = to
		}
		hour := from.UTC().Hour()
		dt := boundary.Sub(from)
		d.elapsed[hour] += dt
		d.spent[hour] += pace * dt.Hours()
		from = boundary
	}
}

func (d *demandProfile) rates(p *capacityPlan) [24]float64 {
	var total, covered, daily float64
	var observed time.Duration
	for i, dt := range d.elapsed {
		observed += dt
		n := dt.Hours()
		total += d.spent[i]
		// Two nights and one workday should predict one of each. Count a
		// clock hour at most once here, but use every day to learn its pace.
		covered += min(n, 1)
		daily += d.spent[i] / max(n, 1)
	}
	var hourly [24]float64
	p.ObservedHours = observed.Hours()
	if observed < 10*time.Minute || total <= 1e-8 {
		return hourly
	}
	p.Mode = "average"
	avg := total / p.ObservedHours
	if observed >= 24*time.Hour {
		p.Mode = "hourly"
		avg = daily / covered
	}
	for i := range hourly {
		hourly[i] = avg
		if p.Mode == "hourly" {
			// Shrink the estimate toward the mean until multiple days are available.
			hourly[i] = (d.spent[i] + avg) / (d.elapsed[i].Hours() + 1)
		}
		p.DemandPerDay += hourly[i]
	}
	// Smoothing hours with unequal coverage can bias the daily total.
	// Preserve the average 24-hour consumption even after a quiet night.
	if p.Mode == "hourly" {
		scale := 24 * avg / p.DemandPerDay
		for i := range hourly {
			hourly[i] *= scale
		}
		p.DemandPerDay = 24 * avg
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
func walkConsumption(points []quotaPoint, since time.Time, maxGap time.Duration, visit func(int, time.Time, time.Time, float64)) {
	for i := 0; i+1 < len(points); {
		if !points[i+1].At.After(since) {
			i++
			continue
		}
		end := i
		for end+1 < len(points) {
			x, y := points[end], points[end+1]
			if !y.At.After(x.At) || y.At.Sub(x.At) > maxGap || !sameTrend(x, y) {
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
			visit(j, left, points[j+1].At, high-low)
			high = low
		}
		i = end + 1
	}
}

func (h *quotaHistory) intervalRates(m capacityMember, points []quotaPoint, since time.Time) []float64 {
	rates := make([]float64, len(points))
	walkConsumption(points, since, poolMaxGap, func(j int, left, right time.Time, used float64) {
		if used > 0 {
			if hours := h.spendableHours(m, points[j], left, right); hours > 0 {
				rates[j] = used / hours
			}
		}
	})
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
			d.elapsed[0] = max(d.elapsed[0], time.Duration(m.seconds)*time.Second)
		}
		d.spent[0] = rate * d.elapsed[0].Hours()
		return d
	}
	h.sweepDemand(members, now.Add(-week), now, d.observe)
	return d
}

func (h *quotaHistory) sweepDemand(members []capacityMember, since, now time.Time, observe func(time.Time, time.Time, float64)) {
	series := make([][]quotaPoint, len(members))
	rates := make([][]float64, len(members))
	for i, m := range members {
		series[i] = h.series[seriesKey{m.key, "weekly"}]
		rates[i] = h.intervalRates(m, series[i], since)
	}
next:
	for at := since; at.Before(now); {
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
			// A terminal 100% reading fixes spend at zero until reset. Other
			// accounts still need real intervals to establish pool demand.
			if len(s) == 1 && s[0].Used == 100 && m.used == 100 && s[0].Reset.Equal(m.reset) {
				if s[0].At.After(at) {
					at = s[0].At
					continue next
				}
				continue
			}
			if len(s) < 2 || s[1].At.After(now) {
				return
			}
			x, y := s[0], s[1]
			if x.At.After(at) {
				at = x.At
				continue next
			}
			dt := y.At.Sub(x.At)
			if !sameTrend(x, y) || dt > poolMaxGap && !(x.Used == 100 && y.Used == 100) {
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
			observe(at, until, pace)
		}
		at = until
	}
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
		w := a.poolBalance(now)
		if w == nil {
			return nil
		}
		limit := 100.0
		if a.Policy.Limit != nil {
			limit = *a.Policy.Limit
		}
		m := capacityMember{key: accountKey(a.account), priority: a.Priority, reset: w.Reset.UTC(), weight: float64(a.Plan.Weight),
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
	p.Windows = make(map[string]*capacityWindow, len(members))
	var trend float64
	for i := range members {
		m := &members[i]
		if m.weight <= 0 {
			return nil
		}
		w := &capacityWindow{Reset: m.reset, Remaining: max(0, m.currentLimit-m.used),
			Limit: m.currentLimit, NextLimit: m.limit, Weight: int(m.weight), Priority: m.priority}
		if w.Remaining == 0 {
			w.LimitAt = now
		}
		p.Windows[m.key] = w
		m.weight /= weight
		m.left = m.weight * w.Remaining
		p.Remaining += m.left
		p.SustainablePerDay += m.weight * m.limit / 7
		trend += m.weight * m.trend
	}
	// Reuse the pool's minimum of three distinct readings over ten minutes.
	if !(trend > 0) || math.IsInf(trend, 0) {
		return nil
	}
	d := observedDemand(h, members, now)
	p.hourly = d.rates(p)
	if p.DemandPerDay <= 0 {
		return nil
	}
	p.members = slices.Clone(members)
	p.project(members, p.rate, nil, false)
	return p
}

// Only Statistics requests these simulations, after releasing the router lock.
func (p *capacityPlan) compareSchedules(workweek *time.Location) {
	alt := p.scenario()
	total := alt.project(slices.Clone(p.members), p.rate, workweek, false)
	p.Workweek = &capacityScenario{DemandPerDay: total / 7, Unmet: alt.Unmet, Gaps: alt.Gaps,
		GapFreeFactor: p.gapFreeFactor(total, alt.Gaps, workweek)}
	p.GapFreeFactor = p.gapFreeFactor(p.DemandPerDay*7, p.Gaps, nil)
}

// At any given time the spending order is independent of demand. Increasing
// demand can only leave less quota on each account until it resets.
func (p *capacityPlan) gapFreeFactor(demand float64, gaps []capacityGap, workweek *time.Location) *float64 {
	if demand <= 0 || len(p.members) == 0 {
		return nil
	}
	budget := p.Remaining
	for _, reset := range p.Resets {
		// If any demand precedes the first usable point, even the smallest
		// positive factor leaves a gap. Do not let rounding hide that gap.
		if budget == 0 && len(gaps) > 0 && gaps[0].Start.Before(reset.At) {
			return &budget
		}
		budget += reset.Added
	}
	low, high := 0.0, budget/demand
	members := make([]capacityMember, len(p.members))
	fits := func(scale float64) bool {
		copy(members, p.members)
		trial := p.scenario()
		trial.project(members, func(at time.Time) float64 { return scale * p.rate(at) }, workweek, false)
		return trial.Unmet == 0
	}
	if high == 0 || fits(high) {
		return &high
	}
	if high >= 1 && fits(1) {
		low = 1
	}
	for range 48 {
		if high-low <= 1e-10*max(1, low) {
			break
		}
		mid := low + (high-low)/2
		if fits(mid) {
			low = mid
		} else {
			high = mid
		}
	}
	return &low
}

func spendFirst(a, b *capacityMember, at time.Time, resetFirst bool) bool {
	if !resetFirst && a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.reset.After(at) != b.reset.After(at) {
		return a.reset.After(at)
	}
	if a.reset.Equal(b.reset) {
		return a.priority > b.priority
	}
	return a.reset.Before(b.reset)
}

// The reset queue is chronological. Spending follows priority, breaking ties
// by the next expiry. A renewed account can serve again immediately.
func (p *capacityPlan) project(members []capacityMember, rate func(time.Time) float64, workweek *time.Location, resetFirst bool) float64 {
	order := make([]*capacityMember, len(members))
	for i := range members {
		order[i] = &members[i]
	}
	rank := func(at time.Time) {
		sort.SliceStable(order, func(i, j int) bool {
			return spendFirst(order[i], order[j], at, resetFirst)
		})
	}
	rank(p.Start)
	var demand float64
	left := p.Remaining
	p.Points = make([]capacityPoint, 1, 169)
	p.Points[0] = capacityPoint{p.Start, left}
	tick := p.Start.Add(time.Hour)
	for at := p.Start; at.Before(p.End); {
		until := at.Truncate(time.Hour).Add(time.Hour)
		if p.End.Before(until) {
			until = p.End
		}
		if tick.Before(until) {
			until = tick
		}
		if len(members) > 0 && members[0].reset.Before(until) {
			until = members[0].reset
		}
		pace := rate(at)
		if workweek != nil {
			// A local midnight can fall inside a UTC hour. Resets on days
			// without demand still replenish quota and end temporary overrides.
			local := at.In(workweek)
			next := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, workweek)
			if next.After(at) && next.Before(until) {
				until = next.UTC()
			}
			if local.Weekday() == time.Saturday || local.Weekday() == time.Sunday {
				pace = 0
			}
		}
		demand += pace * until.Sub(at).Hours()
		left = p.spend(order, at, until, pace)
		if len(members) > 0 && members[0].reset.Equal(until) {
			reset := capacityReset{At: until}
			for len(members) > 0 && members[0].reset.Equal(until) {
				m := &members[0]
				reset.Unused += m.left
				m.left = m.weight * m.limit
				reset.Added += m.left
				members = members[1:]
			}
			rank(until)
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
	return demand
}

// A single interval may exhaust several members. The last handoff and the
// start of a pool gap use exactly the same timestamp, even inside a minute.
func (p *capacityPlan) spend(order []*capacityMember, at, until time.Time, pace float64) float64 {
	demand := pace * until.Sub(at).Hours()
	need, cutoff := demand, at
	var left float64
	for _, m := range order {
		if need > 0 && m.left > 0 {
			used := min(need, m.left)
			need -= used
			m.left -= used
			if m.left <= 1e-10 {
				m.left = 0
				cutoff = until
				if need > 1e-10 {
					cutoff = at.Add(time.Duration(math.Round((demand - need) / pace * float64(time.Hour))))
				}
				if w := p.Windows[m.key]; w != nil {
					if m.reset.After(at) {
						w.LimitAt = cutoff
					} else {
						w.NextLimitAt = cutoff
					}
				}
			}
		}
		left += m.left
	}
	if need > 1e-10 {
		n := len(p.Gaps)
		if n > 0 && p.Gaps[n-1].End.Equal(cutoff) {
			p.Gaps[n-1].End = until
			p.Gaps[n-1].Unmet += need
		} else {
			p.Gaps = append(p.Gaps, capacityGap{cutoff, until, need})
		}
		p.Unmet += need
	}
	return left
}
