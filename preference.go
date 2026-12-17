package main

import "time"

type affinityCandidate struct {
	ID, Provider string
	Priority     int
}

type affinityReply struct {
	Handled bool
	AuthID  string `json:",omitempty"`
}

// Outcomes describe binding decisions. Delivery is best effort, so the three
// outcome counters may add up to less than Suggested.
type preferenceStats struct {
	Evaluated     uint64 `json:"evaluated"`
	Suggested     uint64 `json:"suggested"`
	LowerPriority uint64 `json:"lower_priority"`
	Applied       uint64 `json:"applied"`
	Superseded    uint64 `json:"superseded"`
	Unbound       uint64 `json:"unbound"`
}

func (r *router) recordBindingOutcome(provider, result, selectionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Routing can be switched off while an earlier recommendation is in flight.
	stats := r.preferences[provider]
	if !r.config.BindingOutcomesSupported || stats.Applied+stats.Superseded+stats.Unbound >= stats.Suggested {
		return
	}
	switch result {
	case "applied":
		stats.Applied++
	case "superseded":
		stats.Superseded++
	case "unbound":
		stats.Unbound++
	default:
		return
	}
	r.preferences[provider] = stats
	now := time.Now()
	r.routeEvent(now, provider, "", "", "", "outcome", result)
	r.linkSelection(selectionID, selectionReport{at: now, provider: provider, outcome: result})
}

func (r *router) forecastRowLocked(a account, now time.Time) row {
	rr := row{account: a, observation: r.readings[a.ID], Policy: r.config.Accounts[a.ID]}
	rr.Gate, rr.Override = decision(rr.Policy, rr.Current, now)
	rr.Forecast = r.trends.forecast(rr, now)
	return rr
}

// Only the host knows which credentials can serve this model. Never expand its
// candidate set or call back into the host while a pick is in progress.
func (r *router) preferBinding(candidates []affinityCandidate, now time.Time) affinityReply {
	if len(candidates) < 2 {
		return affinityReply{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	provider := candidates[0].Provider
	if !r.config.Enabled || !r.config.RoutingSupported || !r.config.routingEnabled(provider) || !r.inventoryReady {
		return affinityReply{}
	}

	top := candidates[0].Priority
	rows := make([]row, 0, len(candidates))
	var best *row
	for _, c := range candidates {
		a, known := r.inventory[c.ID]
		if !known || c.ID == "" || c.Provider != provider || a.Provider != provider {
			return affinityReply{}
		}
		// Priority can change between inventory scans.
		a.Priority = c.Priority
		top = max(top, c.Priority)
		rows = append(rows, r.forecastRowLocked(a, now))
		cur := &rows[len(rows)-1]
		if !cur.canStart(now) {
			continue
		}
		if best == nil || prefers(cur, best) || (!prefers(best, cur) && cur.ID < best.ID) {
			best = cur
		}
	}
	stats := r.preferences[provider]
	stats.Evaluated++
	reply := affinityReply{}
	if best != nil {
		// Leave equivalent first choices to the host's configured strategy.
		for i := range rows {
			cur := &rows[i]
			if cur.Priority == top && (!cur.canStart(now) || prefers(best, cur)) {
				reply = affinityReply{Handled: true, AuthID: best.ID}
				stats.Suggested++
				if best.Priority < top {
					stats.LowerPriority++
				}
				break
			}
		}
	}
	r.preferences[provider] = stats
	detail, selected := "native", ""
	if reply.Handled {
		detail = "suggested"
		selected = accountKey(best.account)
		if best.Priority < top {
			detail = "lower_priority"
		}
	}
	r.routeEvent(now, provider, selected, "", "", "evaluation", detail)
	if r.config.saveBindings() {
		if comparison := compareResetOrder(rows, best, reply.Handled, now); comparison != "" {
			r.routeEvent(now, provider, "", "", "", "reset_comparison", comparison)
		} else {
			r.routeEvent(now, provider, "", "", "", "reset_excluded", resetExclusion(rows, now))
		}
	}
	return reply
}

// One reason per excluded decision. Count distinct candidates at each
// step, so the first step leaving fewer than two is order-independent.
func resetExclusion(rows []row, now time.Time) string {
	var available, reset, runway, windows, current int
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		a := &rows[i]
		if !a.canStart(now) || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		available++
		if a.Current == nil || !a.Current.Reset.After(now) {
			continue
		}
		reset++
		if a.Forecast.Class == "short" {
			continue
		}
		runway++
		if fiveHourCoverage(a.observation, now) == "unknown" {
			continue
		}
		windows++
		if a.Current.fresh(now) {
			current++
		}
	}
	switch {
	case available == 0:
		return "none_available"
	case available == 1:
		return "only_one"
	case reset < 2:
		return "missing_reset"
	case runway < 2:
		return "short_runway"
	case windows < 2:
		return "five_hour_unknown"
	case current < 2:
		return "weekly_stale"
	default:
		return "missing_pace"
	}
}

// Only weekly resets affect this ordering. The existing sufficient class
// already checks the 60-minute horizon for every applicable window.
func compareResetOrder(rows []row, best *row, handled bool, now time.Time) string {
	if best == nil || best.Forecast.Class != "sufficient" || best.Forecast.Weekly == nil || !best.Forecast.Weekly.Reset.After(now) {
		return ""
	}
	first := best
	var comparable, tied bool
	for i := range rows {
		a := &rows[i]
		if a.ID == best.ID || !a.canStart(now) || a.Forecast.Class != "sufficient" {
			continue
		}
		tied = tied || a.Priority == best.Priority
		if a.Forecast.Weekly == nil || !a.Forecast.Weekly.Reset.After(now) {
			continue
		}
		comparable = true
		reset, earliest := a.Forecast.Weekly.Reset, first.Forecast.Weekly.Reset
		if reset.Before(earliest) || reset.Equal(earliest) &&
			(a.Priority > first.Priority || a.Priority == first.Priority && a.ID < first.ID) {
			first = a
		}
	}
	if !comparable {
		return ""
	}
	// A deferral reveals no host choice. Only compare against a unique
	// priority leader, keeping those counts apart from explicit advice.
	if !handled && tied {
		return "tie"
	}
	result := "same"
	if first.ID != best.ID {
		result = "different"
	}
	if !handled {
		return "native_" + result
	}
	return result
}
