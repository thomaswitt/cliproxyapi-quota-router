package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Only used by the standalone test executable. The shared library starts at
// cliproxy_plugin_init and never installs a status line or reads stdin.
func main() {
	if len(os.Args) != 3 || os.Args[1] != "--statusline" {
		return
	}
	line, err := statusLine(os.Stdin, os.Args[2], time.Now().UTC())
	if err != nil {
		fmt.Println("Local quota history unavailable")
		return
	}
	fmt.Println(line)
}

type statusWindow struct {
	Used  *float64 `json:"used_percentage"`
	Reset int64    `json:"resets_at"`
}

// Only consume the documented subscription percentages and reset times.
// A status-line redraw is not a new provider observation.
func statusLine(input io.Reader, path string, now time.Time) (string, error) {
	var data struct {
		Limits struct {
			Five statusWindow `json:"five_hour"`
			Week statusWindow `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if err := json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&data); err != nil {
		return "", err
	}
	if data.Limits.Five.Used == nil && data.Limits.Week.Used == nil {
		return "Waiting for Claude Code quota data", nil
	}
	db, err := openHistory(path)
	if err != nil {
		return "", err
	}
	defer db.close()
	points, err := db.load(now.Add(-paceWindow))
	if err != nil {
		return "", err
	}
	h := newQuotaHistory()
	for _, p := range points {
		h.add(p)
	}
	var updates []quotaPoint
	var parts []string
	draw := func(label, window string, v statusWindow, length time.Duration) {
		reset := time.Unix(v.Reset, 0).UTC()
		s, err := manualWindow(v.Used, reset, length, now)
		if err != nil || reset.After(now.Add(length+time.Minute)) {
			return
		}
		key := seriesKey{"local", window}
		series := h.series[key]
		if n := len(series); n > 0 && series[n-1].Used == s.Used && series[n-1].Reset.Equal(s.Reset) {
			s.At = series[n-1].At
		} else {
			p := quotaPoint{key.account, key.window, s.At, s.Reset, s.Used}
			updates = append(updates, p)
			h.add(p)
		}
		part := fmt.Sprintf("%s %.1f%% used", label, s.Used)
		if f := projectWindow(h.series[key], *s, 100, false, now); f != nil {
			if f.LimitAt.IsZero() {
				part += " (reset first)"
			} else {
				part += fmt.Sprintf(" (limit ~%s)", f.LimitAt.Local().Format("Mon 15:04"))
			}
		}
		parts = append(parts, part)
	}
	draw("5h", "five_hour", data.Limits.Five, fiveHours)
	draw("7d", "weekly", data.Limits.Week, week)
	if len(updates) > 0 {
		if err := db.save(updates, now); err != nil {
			return "", err
		}
	}
	if len(parts) == 0 {
		return "No current quota windows", nil
	}
	return strings.Join(parts, " · "), nil
}
