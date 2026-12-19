package main

import "time"

// These are alternatives at the original pool's demand. The weekly Plans
// comparison remains a separate seven-day forecast, independent of this spike.
type fiveHourOptions struct {
	Gaps          []interruption `json:"gaps,omitempty"`
	GapFreeFactor float64        `json:"gap_free_factor"`
	ReduceUntil   time.Time      `json:"reduce_until,omitzero"`
	ExtraMax      int            `json:"extra_max"`
	ExtraTeam     int            `json:"extra_team"`
	TeamWeight    float64        `json:"team_weight"`
}

type shortDeficit struct {
	start, end time.Time
	weekly     float64
}

// Full backups have lowest priority, so they spend only in the original
// uncovered intervals. Keep both balances across later interruptions. A
// normalized weekly point and a normalized short point need not be equal.
func shortBackups(deficits []shortDeficit, rate, weeklyFull, shortFull float64) int {
	count := 0
	var weekly, short float64
	for _, d := range deficits {
		for hours := d.end.Sub(d.start).Hours(); hours > 1e-10; {
			if short <= 1e-10 || weekly <= 1e-10 {
				if count >= 64 {
					return -1
				}
				count++
				weekly, short = weeklyFull, shortFull
			}
			dt := min(hours, short/rate)
			if d.weekly > 0 {
				dt = min(dt, weekly/d.weekly)
			}
			weekly -= d.weekly * dt
			short -= rate * dt
			hours -= dt
		}
	}
	return count
}

func (o *fiveHourOutlook) options(p *capacityPlan, initial []shortMember, deficits []shortDeficit, weeklyTotal, shortTotal, teamWeight float64) *fiveHourOptions {
	options := &fiveHourOptions{TeamWeight: teamWeight, GapFreeFactor: 1}
	if len(deficits) == 0 {
		return options
	}
	// Bound repeated sweeps on very large installations; still show the gaps.
	if len(initial) > 64 {
		return nil
	}
	for _, d := range deficits {
		options.Gaps = appendGap(options.Gaps, d.start, d.end)
	}
	options.ExtraMax = shortBackups(deficits, o.Rate, 100*20/weeklyTotal, 100*20/shortTotal)
	options.ExtraTeam = shortBackups(deficits, o.Rate, 100*5/weeklyTotal, 100*teamWeight/shortTotal)
	options.ReduceUntil = deficits[len(deficits)-1].end

	// Demand returns to full speed at the reported deadline. Require the
	// rest of the window to stay covered as well, including later handoffs.
	scratch := make([]shortMember, len(initial))
	fits := func(factor float64) bool {
		copy(scratch, initial)
		return len(o.simulate(p, scratch, factor, options.ReduceUntil)) == 0
	}
	if !fits(0) {
		options.ReduceUntil = o.At.Add(fiveHours)
	}
	low, high := 0.0, 1.0
	// Keep the error below 1e-8 percentage points so rounding reductions
	// up to whole percentages never turns an exact 20% into 21%.
	for range 36 {
		mid := (low + high) / 2
		if fits(mid) {
			low = mid
		} else {
			high = mid
		}
	}
	options.GapFreeFactor = low
	return options
}
