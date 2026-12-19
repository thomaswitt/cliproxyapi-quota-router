package main

import (
	"math"
	"sort"
	"time"
)

const riskHorizon = time.Hour
const poolSampleTTL = 75 * time.Minute

type windowForecast struct {
	At      time.Time `json:"at"`
	Reset   time.Time `json:"reset"`
	Rate    float64   `json:"rate"`
	LimitAt time.Time `json:"limit_at,omitzero"`
	Unused  *float64  `json:"unused,omitempty"`
	Reached bool      `json:"reached,omitempty"`
}

type accountForecast struct {
	FiveHourTeamWeight float64         `json:"-"`
	FiveHourPoolRate   float64         `json:"-"`
	FiveHourWeight     float64         `json:"-"`
	PoolKey            string          `json:"pool_key,omitempty"`
	Weekly             *windowForecast `json:"weekly,omitempty"`
	FiveHour           *windowForecast `json:"five_hour,omitempty"`
	PoolSample         *sample         `json:"pool_sample,omitempty"`
	PoolRate           float64         `json:"pool_rate,omitempty"`
	PoolSeconds        int64           `json:"pool_seconds,omitempty"`
	AtRisk             bool            `json:"at_risk"`
	Class              string          `json:"class"`
	Rank               int             `json:"rank,omitempty"`
}

func (a row) inPool() bool {
	return !a.Disabled && (a.Policy.Limit == nil || *a.Policy.Limit > 0 || a.Override)
}

// A confirmed empty week cannot contribute any more quota before reset.
// Keep its original age and plan weight without extending a positive balance.
func (w *sample) validForPool(now time.Time) bool {
	return w != nil && !w.At.After(now) && w.Reset.After(now) && w.Used >= 0 && w.Used <= 100 &&
		(now.Sub(w.At) <= poolSampleTTL || w.Used == 100 && w.Reset.Sub(w.At) <= week+time.Minute)
}

func (a *row) poolBalance(now time.Time) *sample {
	w := a.Current
	if w == nil && a.WeeklyAbsentAt.IsZero() {
		w = a.Forecast.PoolSample
	}
	if !w.validForPool(now) {
		return nil
	}
	return w
}

// Each account contributes percentage points per hour over the same observed
// time. A handoff between accounts must not look like two hours of parallel use.
// The capacity simulation combines the participating tiers.
func (h *quotaHistory) setPoolRates(rows []row, now time.Time) {
	type interval struct{ start, end time.Time }
	type pool struct {
		spans   []interval
		buckets map[int64]bool
		spent   map[*row]float64
	}
	pools := make(map[string]*pool)
	since := now.Add(-week)
	for i := range rows {
		a := &rows[i]
		a.Forecast.PoolKey = ""
		a.Forecast.PoolSample, a.Forecast.PoolRate, a.Forecast.PoolSeconds = nil, 0, 0
		if !a.inPool() {
			continue
		}
		a.Forecast.PoolKey = accountKey(a.account)
		s := h.series[seriesKey{a.Forecast.PoolKey, "weekly"}]
		w := a.Current
		if w == nil && a.WeeklyAbsentAt.IsZero() && len(s) > 0 {
			// A restart can leave quiet accounts waiting for a quota check.
			// Keep the last balance separate from live readings and reserve gates.
			last := s[len(s)-1]
			saved := &sample{Used: last.Used, At: last.At, Reset: last.Reset}
			if saved.validForPool(now) {
				w = saved
			}
		}
		if w == nil || !w.Reset.After(now) || w.At.After(now) || !w.At.After(since) {
			continue
		}
		if a.Current == nil {
			a.Forecast.PoolSample = w
		}
		p := pools[a.Provider]
		if p == nil {
			p = &pool{buckets: make(map[int64]bool), spent: make(map[*row]float64)}
			pools[a.Provider] = p
		}
		p.spent[a] = 0
		// The seven-day trend uses only recorded intervals. It need not end
		// at the live balance and never extrapolates through a missing interval.
		if len(s) < 2 || s[len(s)-1].At.After(now) {
			continue
		}
		// Keep one span per uninterrupted run. Corrections can cancel usage
		// within a run, never usage from a previous week or before an outage.
		var start quotaPoint
		finish := func(end quotaPoint) {
			if !start.At.IsZero() {
				p.spans = append(p.spans, interval{start.At, end.At})
				p.spent[a] += max(0, end.Used-start.Used)
				start = quotaPoint{}
			}
		}
		for j := 1; j < len(s); j++ {
			x, y := s[j-1], s[j]
			if !y.At.After(since) {
				continue
			}
			dt := y.At.Sub(x.At)
			if dt <= 0 || dt > poolMaxGap || !sameTrend(x, y) {
				finish(x)
				continue
			}
			if start.At.IsZero() {
				start = x
				if x.At.Before(since) {
					start.At = since
					start.Used += (y.Used - x.Used) * float64(since.Sub(x.At)) / float64(dt)
				}
			}
			if len(p.buckets) < 3 && !x.At.Before(since) {
				p.buckets[historyBucket(x.At)] = true
			}
			if len(p.buckets) < 3 {
				p.buckets[historyBucket(y.At)] = true
			}
		}
		finish(s[len(s)-1])
	}
	for _, p := range pools {
		sort.Slice(p.spans, func(i, j int) bool { return p.spans[i].start.Before(p.spans[j].start) })
		var covered time.Duration
		end := since
		for _, span := range p.spans {
			if span.start.After(end) {
				end = span.start
			}
			if span.end.After(end) {
				covered += span.end.Sub(end)
				end = span.end
			}
		}
		for a, spent := range p.spent {
			a.Forecast.PoolSeconds = int64(covered / time.Second)
			if len(p.buckets) >= 3 && covered >= 10*time.Minute {
				a.Forecast.PoolRate = spent / covered.Hours()
			}
		}
	}
}

// Average percentage points per hour over continuous observations. Give recent
// intervals more weight (one-hour half-life) and never bridge a long outage.
func observedRate(series []quotaPoint) (float64, bool) {
	if len(series) < 3 {
		return 0, false
	}
	end := series[len(series)-1]
	start := end.At
	var used, hours float64
	n := 0
	for i := len(series) - 1; i > 0; i-- {
		a, b := series[i-1], series[i]
		dt := b.At.Sub(a.At)
		if dt <= 0 || dt >= time.Hour || end.At.Sub(a.At) > paceWindow || !sameWindow(a.Reset, b.Reset, b.At) || b.Used < a.Used {
			break
		}
		weight := math.Exp2(-end.At.Sub(b.At).Hours())
		used += weight * (b.Used - a.Used)
		hours += weight * dt.Hours()
		start = a.At
		n++
	}
	if n < 2 || end.At.Sub(start) < 10*time.Minute || used <= 0 {
		return 0, false
	}
	return used / hours, true
}

func projectWindow(series []quotaPoint, w sample, limit float64, rejected bool, now time.Time) *windowForecast {
	if w.At.After(now) || !w.fresh(now) {
		return nil
	}
	f := &windowForecast{At: w.At, Reset: w.Reset}
	if rejected || w.Used >= limit {
		f.LimitAt = now.UTC()
		f.Reached = true
		return f
	}
	if len(series) == 0 {
		return nil
	}
	last := series[len(series)-1]
	if !last.At.Equal(w.At) || !last.Reset.Equal(w.Reset) || last.Used != w.Used {
		return nil
	}
	rate, ok := observedRate(series)
	if !ok {
		return nil
	}
	f.Rate = rate
	left := limit - w.Used
	unused := left - rate*w.Reset.Sub(w.At).Hours()
	if unused >= 0 {
		f.Unused = &unused
	} else {
		f.LimitAt = w.At.Add(time.Duration(left / rate * float64(time.Hour)))
		if f.LimitAt.Before(now) {
			f.LimitAt = now.UTC()
		}
	}
	return f
}

func (h *quotaHistory) forecast(a row, now time.Time) accountForecast {
	var f accountForecast
	key := accountKey(a.account)
	if w := a.Current; w != nil {
		limit := 100.0
		if a.Policy.Limit != nil && !a.Override {
			limit = *a.Policy.Limit
		}
		f.Weekly = projectWindow(h.series[seriesKey{key, "weekly"}], *w, limit, false, now)
	}
	if w := a.FiveHour; w != nil && (w.Used != nil || w.Rejected) {
		s := sample{At: w.At, Reset: w.Reset}
		if w.Used != nil {
			s.Used = *w.Used
		}
		f.FiveHour = projectWindow(h.series[seriesKey{key, "five_hour"}], s, 100, w.Rejected, now)
	}
	f.Class = f.classify(a.observation, now)
	f.AtRisk = f.Class == "short"
	return f
}

func (f accountForecast) firstLimit() time.Time {
	var first time.Time
	for _, w := range []*windowForecast{f.Weekly, f.FiveHour} {
		if w != nil && !w.LimitAt.IsZero() && (first.IsZero() || w.LimitAt.Before(first)) {
			first = w.LimitAt
		}
	}
	return first
}

func fiveHourCoverage(o observation, now time.Time) string {
	if h := o.FiveHour; h != nil {
		if !h.At.After(now) && now.Before(h.At.Add(sampleTTL)) && now.Before(h.Reset) && (h.Used != nil || h.Rejected) {
			return "measured"
		}
	} else if !o.FiveHourAbsentAt.After(now) && now.Before(o.FiveHourAbsentAt.Add(sampleTTL)) {
		return "absent"
	}
	return "unknown"
}

func (f accountForecast) covers(o observation, now time.Time) bool {
	absent := func(at time.Time) bool {
		return !at.After(now) && now.Before(at.Add(sampleTTL))
	}
	return (f.Weekly != nil || (o.Current == nil && absent(o.WeeklyAbsentAt))) &&
		(f.FiveHour != nil || (o.FiveHour == nil && absent(o.FiveHourAbsentAt))) &&
		(f.Weekly != nil || f.FiveHour != nil)
}

func (f accountForecast) classify(o observation, now time.Time) string {
	// One imminent cutoff is conclusive even when the other window is unknown.
	if first := f.firstLimit(); !first.IsZero() && first.Before(now.Add(riskHorizon)) {
		return "short"
	}
	if f.covers(o, now) {
		return "sufficient"
	}
	return "unknown"
}

func (s settings) routingEnabled(provider string) bool {
	return (provider == "claude" && s.ClaudeRouting) || (provider == "codex" && s.CodexRouting)
}

func prefers(a, b *row) bool {
	f, g := a.Forecast, b.Forecast
	if f.Class != g.Class {
		return f.Class == "sufficient" || g.Class == "short"
	}
	if f.Class == "short" && !f.firstLimit().Equal(g.firstLimit()) {
		return f.firstLimit().After(g.firstLimit())
	}
	return a.Priority > b.Priority
}

// Keep the host's actual order separate from the forecast for new sessions.
func rankForecasts(rows []row, cfg settings, now time.Time) {
	groups := make(map[string][]*row)
	for i := range rows {
		a := &rows[i]
		a.Forecast.Rank = 0
		if !cfg.routingEnabled(a.Provider) || !a.canStart(now) {
			continue
		}
		groups[a.Provider] = append(groups[a.Provider], a)
	}
	for _, group := range groups {
		sort.SliceStable(group, func(i, j int) bool { return prefers(group[i], group[j]) })
		for i, a := range group {
			a.Forecast.Rank = i + 1
		}
	}
}

func (a *row) canStart(now time.Time) bool {
	if a.Disabled || a.Gate != "" || a.WeeklyBlockedUntil.After(now) || (a.Current != nil && a.Current.Used >= 100 && a.Current.Reset.After(now)) {
		return false
	}
	h := a.FiveHour
	return h == nil || !h.Reset.After(now) || (!h.Rejected && (h.Used == nil || *h.Used < 100))
}

type providerForecast struct {
	TeamCalibration *teamCalibration `json:"team_calibration,omitempty"`
	ShortTerm       *fiveHourOutlook `json:"short_term,omitempty"`
	FiveHourGap     bool             `json:"five_hour_gap,omitempty"`
	Accounts        int              `json:"accounts"`
	Estimated       int              `json:"estimated"`
	Complete        bool             `json:"complete"`
	EmptyAt         time.Time        `json:"empty_at,omitzero"`
	Until           time.Time        `json:"until,omitzero"`
}

type forecastSummary struct {
	Storage        string                       `json:"storage"`
	HorizonMinutes int                          `json:"horizon_minutes"`
	Providers      map[string]*providerForecast `json:"providers"`
}

func hasForecast(a row, now time.Time) bool {
	return a.Forecast.covers(a.observation, now) || weeklyHoldUntil(a, now).After(now) ||
		confirmedFiveHour(a.FiveHour, now) || a.Forecast.Weekly != nil && a.Forecast.Weekly.Reached
}

// Keep weekly demand, snapshot scoring and routing independent of the
// short-lived forecast. The headline reports the first interruption.
func summarizeForecast(rows []row, storage string, now time.Time, plans map[string]*capacityPlan) forecastSummary {
	summary := forecastSummary{storage, int(riskHorizon.Minutes()), map[string]*providerForecast{}}
	for provider, group := range poolGroups(rows) {
		plan := plans[provider]
		p := &providerForecast{Accounts: len(group)}
		summary.Providers[provider] = p
		for _, a := range group {
			if hasForecast(a, now) {
				p.Estimated++
			}
		}
		if plan != nil {
			p.Estimated = p.Accounts
			if len(plan.Gaps) > 0 {
				p.EmptyAt, p.Until = plan.Gaps[0].Start, plan.Gaps[0].End
			}
		}
		p.Complete = p.Estimated == p.Accounts
		p.ShortTerm = shortTermOutlook(group, now.UTC(), plan)
		if gaps := p.ShortTerm.Gaps; len(gaps) > 0 {
			first := gaps[0]
			if p.EmptyAt.IsZero() || first.Start.Before(p.EmptyAt) {
				p.EmptyAt, p.Until = first.Start, first.End
				p.FiveHourGap = true
			} else if first.Start.Equal(p.Until) {
				// A weekly reset cannot restore service during a shorter hold.
				p.Until = first.End
				p.FiveHourGap = true
			}
		}
	}
	return summary
}
