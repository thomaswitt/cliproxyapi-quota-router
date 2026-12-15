package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeStatusLine(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "observations.db")
	render := func(data string, at time.Time) string {
		t.Helper()
		got, err := statusLine(strings.NewReader(data), path, at)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := render("{}", now); !strings.Contains(got, "Waiting") {
		t.Fatal(got)
	}
	reset := now.Add(4 * time.Hour)
	for i := 0; i < 3; i++ {
		data := fmt.Sprintf(`{"session_id":"do-not-retain","rate_limits":{"five_hour":{"used_percentage":%d,"resets_at":%d},"seven_day":{"used_percentage":123,"resets_at":%d}}}`, 80+i*5, reset.Unix(), reset.Unix())
		at := now.Add(time.Duration(i) * 10 * time.Minute)
		got := render(data, at)
		if !strings.HasPrefix(got, "5h ") || strings.Contains(got, "7d") || strings.Contains(got, "retain") || strings.Contains(got, "limit") != (i == 2) {
			t.Fatal(got)
		}
		if redraw := render(data, at.Add(6*time.Minute)); strings.Contains(redraw, "limit") {
			t.Fatal("redraw invented a fresh observation")
		}
	}
	db := testHistoryStore(t, path)
	points, err := db.load(now)
	if err != nil || len(points) != 3 || points[2].Account != "local" || !points[2].At.Equal(now.Add(20*time.Minute)) {
		t.Fatal(points, err)
	}
}
