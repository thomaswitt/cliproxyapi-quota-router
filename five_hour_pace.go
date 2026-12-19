package main

import (
	"math"
	"sort"
	"time"
)

const (
	shortLookback    = time.Hour
	shortHalfLife    = 30 * time.Minute
	shortMaxInterval = 15 * time.Minute
	shortMinObserved = 10 * time.Minute
)

type shortSpan struct {
	from, to time.Time
	rate     float64
}

// The short-term pool measures work over wall time. A handoff keeps the
// outgoing account's consumption; overlapping observations share a clock.
// Neither this pace nor the empirical weights affect account selection.
func (h *quotaHistory) setFiveHourRates(rows []row, now time.Time) {
	groups := make(map[string][]*row)
	for i := range rows {
		a := &rows[i]
		if a.inPool() {
			groups[a.Provider] = append(groups[a.Provider], a)
		}
	}
	since := now.Add(-shortLookback)
	team := h.teamWeights(now)
	for provider, group := range groups {
		var spans []shortSpan
		var total float64
		for _, a := range group {
			weight := float64(a.Plan.Weight)
			if provider == "claude" {
				a.Forecast.FiveHourTeamWeight = team.Weight
				if a.Plan == (quotaPlan{"Team", 5}) {
					weight = team.Weight
				}
			}
			if weight == 0 && len(group) == 1 {
				weight = 1
			}
			a.Forecast.FiveHourWeight = weight
			total += weight
			series := h.series[seriesKey{a.Forecast.PoolKey, "five_hour"}]
			for len(series) > 0 && series[len(series)-1].At.After(now) {
				series = series[:len(series)-1]
			}
			walkConsumption(series, since, shortMaxInterval, func(i int, start, end time.Time, used float64) {
				if series[i].Used < 100 {
					spans = append(spans, shortSpan{start, end, weight * used / end.Sub(start).Hours()})
				}
			})
		}
		pace := shortPoolPace(spans, now, total)
		for _, a := range group {
			a.Forecast.FiveHourPoolRate = pace
		}
	}
}

// Integrate the same exponential weight in the numerator and denominator.
// Splitting a constant-rate interval at a bucket boundary must not change it.
func shortPoolPace(spans []shortSpan, now time.Time, total float64) float64 {
	sort.Slice(spans, func(i, j int) bool { return spans[i].to.After(spans[j].to) })
	if total <= 0 || len(spans) == 0 || now.Sub(spans[0].to) > shortMinObserved {
		return -1
	}
	weight := func(t time.Time) float64 { return math.Exp2(-float64(now.Sub(t)) / float64(shortHalfLife)) }
	var spent, elapsed float64
	var observed time.Duration
	edge := spans[0].to
	for _, s := range spans {
		if edge.Sub(s.to) > shortMinObserved {
			break
		}
		spent += s.rate * (weight(s.to) - weight(s.from))
		if s.from.Before(edge) {
			end := edge
			if s.to.Before(end) {
				end = s.to
			}
			observed += end.Sub(s.from)
			elapsed += weight(end) - weight(s.from)
			edge = s.from
		}
	}
	if observed < shortMinObserved || elapsed <= 0 || spent <= 0 {
		return -1
	}
	return spent / elapsed / total
}
