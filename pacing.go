package main

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	pacingPeriod = 30 * time.Second
	pacingTTL    = 90 * time.Second
)

// The coordinator receives rates in weighted short-window points per hour.
// It never receives the accounts, request IDs, or the host's credentials.
type pacingDecision struct {
	Quality       string   `json:"quality"`
	Action        string   `json:"action"`
	Reason        string   `json:"reason"`
	RetryAt       int64    `json:"retry_at,omitempty"`
	GapAt         int64    `json:"gap_at,omitempty"`
	gapEnd        int64    // History only. ReduceUntil can span several gaps.
	ReduceUntil   int64    `json:"reduce_until,omitempty"`
	GapFreeFactor *float64 `json:"gap_free_factor,omitempty"`
	Rate          float64  `json:"rate,omitempty"`
	Baseline      float64  `json:"baseline_rate,omitempty"`
	Epoch         int64    `json:"epoch,omitempty"`
}

type pacingSnapshot struct {
	HintsEnabled         bool                      `json:"hints_enabled"`
	MaxRetryAfterSeconds int                       `json:"max_retry_after_seconds"`
	Version              int                       `json:"version"`
	Observed             int64                     `json:"observed_at"`
	Expires              int64                     `json:"expires_at"`
	Models               map[string]pacingDecision `json:"models"`
}

type pacingMonitor struct {
	since  time.Time
	worker *workerStatus
	failed bool
}

func (m pacingMonitor) status(now time.Time) *workerStatus {
	if m.worker != nil && m.worker.Expires > now.Unix() && m.worker.Observed <= now.Unix() {
		return m.worker
	}
	return nil
}

// State belongs solely to the history writer. Each snapshot contains new
// values, so repeated dashboard reads can neither advance nor reset a streak.
type pacingTrend struct {
	last         int64
	risks, clear int
	held         pacingDecision
	recovery     int64
}

func (t *pacingTrend) decide(now time.Time, pool pacingPool, o *fiveHourOutlook) pacingDecision {
	at := now.Unix()
	if at <= t.last || at-t.last > int64((pacingPeriod+10*time.Second)/time.Second) {
		*t = pacingTrend{}
	}
	t.last = at
	if pool.Known && pool.Blocked && pool.RetryAt.After(now) {
		// A confirmed block does not require an estimate of demand.
		d := pacingDecision{Quality: "blocked", Action: "hold", Reason: pool.Reason,
			RetryAt: pool.RetryAt.Unix(), Epoch: at}
		if pool.RetryAt.Nanosecond() != 0 {
			d.RetryAt++
		}
		if t.held.Action == "hold" {
			d.Epoch = t.held.Epoch
		}
		*t = pacingTrend{last: at, held: d}
		return d
	}
	if !pool.Known || pool.Conflict || pool.Blocked || o == nil || o.Unknown > 0 ||
		o.Options == nil || o.Rate <= 0 || !o.At.Equal(now) {
		reason := "insufficient_history"
		if !pool.Known || pool.Blocked {
			reason = "unverified_pool"
		}
		if pool.Conflict {
			reason = "model_restriction"
		}
		*t = pacingTrend{}
		return pacingDecision{Quality: "unknown", Action: "unknown", Reason: reason}
	}
	opt := o.Options
	factor := opt.GapFreeFactor
	if !(factor > 0 && factor <= 1) || (len(opt.Gaps) > 0 && !opt.ReduceUntil.After(now)) {
		*t = pacingTrend{}
		return pacingDecision{Quality: "unknown", Action: "unknown", Reason: "unconfirmed_gap"}
	}
	d := pacingDecision{Quality: "forecast", Action: "normal", Reason: "covered", Rate: o.Rate,
		Baseline: o.Rate, GapFreeFactor: &factor}
	if len(opt.Gaps) > 0 {
		d.GapAt, d.ReduceUntil = opt.Gaps[0].Start.Unix(), opt.ReduceUntil.Unix()
		if opt.Gaps[0].End.After(opt.Gaps[0].Start) {
			d.gapEnd = opt.Gaps[0].End.Unix()
		}
		d.Reason = "outside_threshold"
	}
	if t.held.Action == "hold" {
		// The confirmed interval ended. A subsequent usable measurement can
		// reopen gradually, but a new risk still needs two fresh forecasts.
		t.recovery = at
		t.held = pacingDecision{}
	}
	risk := d.GapAt > 0 && d.GapAt <= at+90*60 && factor <= 0.90
	if risk {
		t.risks++
		t.clear = 0
		d.Reason = "risk"
		if t.risks >= 2 || t.held.Action == "reduce" {
			d.Action, d.Epoch = "reduce", at
			if t.held.Action == "reduce" {
				d.Epoch, d.Baseline = t.held.Epoch, t.held.Baseline
				// Keep the initial reference. Reapplying a percentage cut to
				// each successively lower baseline would compound it.
				factor = math.Min(1, o.Rate*factor/d.Baseline)
			}
			t.held, t.recovery = d, 0
		}
	} else {
		t.risks = 0
		if d.GapAt == 0 {
			t.clear++
		} else {
			t.clear = 0
		}
		if t.held.Action == "reduce" {
			if t.clear < 3 && t.held.ReduceUntil > at {
				d = t.held
				d.Rate, d.Reason = o.Rate, "confirming_recovery"
				return d
			}
			t.recovery, t.held = at, pacingDecision{}
		}
	}
	if t.recovery > 0 && at-t.recovery < 15*60 && d.Action == "normal" {
		d.Action, d.Epoch = "recover", t.recovery
	}
	return d
}

func pacingModel(model string) bool {
	return strings.HasPrefix(model, "claude-") && modelName.MatchString(model)
}

// Copy the series before simulation. A concurrent usage report can replace
// the last point in a five-minute bucket, even without appending to the slice.
func (r *router) pacingInputs(now time.Time) ([]row, quotaHistory, map[string]pacingPool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h := newQuotaHistory()
	h.team = r.trends.team
	h.policies = make(map[string][]capacityPolicy)
	pools := make(map[string]pacingPool)
	var members []row
	if !r.inventoryReady || r.inventoryError != "" || r.hostProxy == nil {
		return nil, h, pools
	}
	for _, a := range r.inventory {
		if a.Provider != "claude" || a.Disabled {
			continue
		}
		for _, model := range a.Models {
			if pacingModel(model) {
				pools[model] = pacingPool{}
			}
		}
		rr := r.forecastRowLocked(a, now)
		if !rr.inPool() {
			continue
		}
		members = append(members, rr)
		key := accountKey(a)
		h.policies[key] = slices.Clone(r.trends.policies[key])
		for _, w := range []string{"weekly", "five_hour"} {
			k := seriesKey{key, w}
			list := r.trends.series[k]
			i := sort.Search(len(list), func(i int) bool { return !list[i].At.Before(r.trends.resumedAt) })
			h.series[k] = slices.Clone(list[i:])
		}
	}
	if len(pools) > 128 || len(members) > 64 {
		return nil, h, nil
	}
	for m := range pools {
		pools[m] = r.pacingPoolLocked(m, now)
	}
	return members, h, pools
}

func (r *router) pacingSnapshot(now time.Time, trends map[string]*pacingTrend) pacingSnapshot {
	out := pacingSnapshot{Version: 1, Observed: now.Unix(), Expires: now.Add(pacingTTL).Unix(), Models: make(map[string]pacingDecision)}
	rows, h, pools := r.pacingInputs(now)
	for m := range trends {
		if _, ok := pools[m]; !ok {
			delete(trends, m)
		}
	}
	if len(pools) == 0 {
		return out
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	h.setPoolRates(rows, now)
	h.setFiveHourRates(rows, now)
	short := shortTermOutlook(rows, now.UTC(), planCapacity(&h, rows, now))
	for m, pool := range pools {
		if trends[m] == nil {
			trends[m] = &pacingTrend{}
		}
		out.Models[m] = trends[m].decide(now, pool, short)
	}
	return out
}
