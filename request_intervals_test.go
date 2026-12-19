package main

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRequestIntervalsUseOnlyTrackedTimeAndFilterOutcomes(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Hour)
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := testUsageRouter(path, start)
	account := accountKey(r.inventory["example.json"])
	// Tracking starts mid-bucket, overlaps on hot reload and pauses for 3 minutes.
	for i, span := range []struct {
		from, to int
		tracked  bool
	}{{14, 20, true}, {15, 22, true}, {22, 25, false}, {25, 28, true}} {
		_, err := s.db.Exec(`INSERT INTO usage_runs(run, started_ns, through_ns, sequence,dropped,request_tracking)
			VALUES(?,?,?,1,0,?)`, []byte{byte(i)}, start.Add(time.Duration(span.from)*time.Minute).UnixNano(),
			start.Add(time.Duration(span.to)*time.Minute).UnixNano(), span.tracked)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i, event := range []struct {
		minute                       int
		account, model, kind, detail string
	}{
		{14, account, "opus", "request_outcome", "succeeded"},
		{15, account, "opus", "request_outcome", "succeeded_after_gate"},
		{19, account, "opus", "request_outcome", "weekly_reserve_429"},
		{20, account, "opus", "request_outcome", "canceled"},
		{27, account, "opus", "request_outcome", "unknown"},
		{14, account, "sonnet", "request_outcome", "succeeded"},
		{14, "another", "opus", "request_outcome", "succeeded"},
		{14, account, "opus", "retry_success", "rate_limit"},
	} {
		_, err := s.db.Exec(`INSERT INTO routing_5m(bucket,provider,account,model,previous,kind,detail,events)
			VALUES(?,'claude',?,?,'',?,?,?)`, historyBucket(start.Add(time.Duration(event.minute)*time.Minute)),
			event.account, event.model, event.kind, event.detail, i+1)
		if err != nil {
			t.Fatal(err)
		}
	}
	at := start.Unix()
	body, err := json.Marshal(statisticsQuery{Edges: []int64{at, at + 3600}, Provider: "claude",
		Account: r.inventory["example.json"].Email, Model: "opus"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.statistics(body, start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	report := out.(statisticsReport)
	want := []requestInterval{
		{at + 14*60, at + 15*60, 60, map[string]int64{"succeeded": 1}},
		{at + 15*60, at + 20*60, 300, map[string]int64{"succeeded_after_gate": 2, "weekly_reserve_429": 3}},
		{at + 20*60, at + 25*60, 120, map[string]int64{"canceled": 4}},
		{at + 25*60, at + 28*60, 180, map[string]int64{"unknown": 5}},
	}
	if !report.RequestPartial || !reflect.DeepEqual(report.RequestIntervals, want) {
		t.Fatalf("incorrect coverage or filters: %+v", report.RequestIntervals)
	}
}

func TestRequestIntervalsBoundCountAndPreserveInternalGaps(t *testing.T) {
	const minute = int64(time.Minute)
	for _, end := range []int64{40 * minute, 40*minute + 1, 24 * 60 * minute, 90 * 24 * 60 * minute} {
		intervals := requestIntervals([][2]int64{{1, minute}, {end - minute, end}})
		var elapsed int64
		for i, row := range intervals {
			elapsed += int64(row.Seconds*1e9 + .5)
			if i > 0 && (intervals[i-1].End != row.Start || row.Start%300 != 0) {
				t.Fatalf("misaligned interval: %+v", row)
			}
		}
		if len(intervals) > 8 || intervals[1].Seconds != 0 || elapsed != 2*minute-1 {
			t.Fatalf("unexpected interval count or duration: %+v", intervals)
		}
	}
}
