package main

import "time"

// Each bucket holds the peak number of concurrent requests during one second.
type activityHistory struct {
	peaks      [60]int
	lastSecond int64
	tail       int
	size       int
	active     int
}

func newActivityHistory(now time.Time) *activityHistory {
	return &activityHistory{lastSecond: now.Unix(), size: 1}
}

func (h *activityHistory) record(now time.Time, active int) {
	second := now.Unix()
	if second > h.lastSecond {
		steps := min(second-h.lastSecond, int64(len(h.peaks)))
		for range steps {
			h.tail = (h.tail + 1) % len(h.peaks)
			h.peaks[h.tail] = h.active
		}
		h.size = min(len(h.peaks), h.size+int(steps))
		h.lastSecond = second
		if now.Nanosecond() == 0 {
			h.peaks[h.tail] = active
		}
	}
	h.peaks[h.tail] = max(h.peaks[h.tail], active)
	h.active = active
}

// Advance a copy so a status read does not need the router's write lock.
func (h activityHistory) values(now time.Time) []int {
	h.record(now, h.active)
	values := make([]int, h.size)
	start := (h.tail + len(h.peaks) + 1 - h.size) % len(h.peaks)
	n := copy(values, h.peaks[start:])
	copy(values[n:], h.peaks[:])
	return values
}
