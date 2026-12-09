package main

import (
	"maps"
	"strings"
	"time"
)

const activitySeconds = 60
const maxActivityModels = 16

// A peak holds the composition of one instant. Its counts stay immutable once recorded.
type activityLevel struct {
	total  int
	models map[string]int
}

func (l *activityLevel) add(model string, delta int) {
	if l.models == nil {
		l.models = make(map[string]int)
	}
	l.total += delta
	l.models[model] += delta
	if l.models[model] == 0 {
		delete(l.models, model)
	}
}

type activityHistory struct {
	peaks      [activitySeconds]activityLevel
	lastSecond int64
	tail       int
	size       int
	current    activityLevel
}

func newActivityHistory(now time.Time) *activityHistory {
	return &activityHistory{lastSecond: now.Unix(), size: 1}
}

func (h *activityHistory) move(now time.Time, before, after attempt) {
	if (before.ID == "") == (after.ID == "") && before.chartModel == after.chartModel {
		return
	}
	next := activityLevel{h.current.total, maps.Clone(h.current.models)}
	if before.ID != "" {
		next.add(before.chartModel, -1)
	}
	if after.ID != "" {
		next.add(after.chartModel, 1)
	}
	h.record(now, next)
}

func (h *activityHistory) record(now time.Time, next activityLevel) {
	second := now.Unix()
	if second > h.lastSecond {
		steps := min(second-h.lastSecond, int64(len(h.peaks)))
		for range steps {
			h.tail = (h.tail + 1) % len(h.peaks)
			h.peaks[h.tail] = h.current
		}
		h.size = min(len(h.peaks), h.size+int(steps))
		h.lastSecond = second
		if now.Nanosecond() == 0 {
			h.peaks[h.tail] = next
		}
	}
	// The latest composition wins when two observations share the peak.
	if next.total >= h.peaks[h.tail].total {
		h.peaks[h.tail] = next
	}
	h.current = next
}

// Advance a copy so a status read does not need the router's write lock.
func (h activityHistory) series(now time.Time) ([]int, map[string][]int) {
	h.record(now, h.current)
	totals := make([]int, h.size)
	models := make(map[string][]int)
	start := (h.tail + len(h.peaks) + 1 - h.size) % len(h.peaks)
	for i := range totals {
		peak := h.peaks[(start+i)%len(h.peaks)]
		totals[i] = peak.total
		for model, count := range peak.models {
			if models[model] == nil {
				models[model] = make([]int, h.size)
			}
			models[model][i] = count
		}
	}
	return totals, models
}

// A selection keeps its assigned chart label for its lifetime, even when it
// overflows into "". The raw requested model stays available in account.active.
func (r *router) chartModel(model string, now time.Time) string {
	model = strings.TrimSpace(model)
	if model == "" || len(model) > 256 {
		return ""
	}
	second := now.Unix()
	if _, ok := r.seenModels[model]; !ok && len(r.seenModels) >= maxActivityModels {
		for key, last := range r.seenModels {
			if last <= second-activitySeconds && r.history.current.models[key] == 0 {
				delete(r.seenModels, key)
			}
		}
		if len(r.seenModels) >= maxActivityModels {
			return ""
		}
	}
	r.seenModels[model] = second
	return model
}
