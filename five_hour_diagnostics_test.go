package main

import (
	"context"
	"maps"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestFiveHourChecksCountResultsBeforeMerge(t *testing.T) {
	r, _ := bindingFixture(t)
	now := time.Now().UTC()
	future := now.Add(time.Hour).Format(time.RFC3339)
	weekly := `"seven_day":{"utilization":1,"resets_at":"` + future + `"}`
	key := usageKey{historyBucket(now), "claude", accountKey(r.inventory["b"]), ""}
	want := make(map[routingKey]int64)
	for _, tc := range []struct{ body, detail string }{
		{`{"five_hour":{"utilization":0,"resets_at":"` + future + `"}}`, "measured"},
		{`{` + weekly + `,"five_hour":null}`, "absent"},
		{`{` + weekly + `}`, "missing"},
		{`{"seven_day":false}`, "missing"},
		{`{` + weekly + `,"five_hour":{"utilization":0}}`, "partial"},
		{`{"five_hour":{"resets_at":"` + future + `"}}`, "partial"},
		{`{"five_hour":{"utilization":"bad"}}`, "invalid"},
		{`{"five_hour":{"utilization":100,"resets_at":"2000-01-01T00:00:00Z"}}`, "stale"},
		{`{`, "invalid"},
	} {
		w, err := parseQuota("claude", []byte(tc.body), now)
		r.record(t.Context(), "b", "manual", w, err, now)
		want[routingKey{key, "", "five_hour_check", tc.detail}]++
		if !maps.Equal(r.trends.usage.routing, want) {
			t.Fatalf("check %s: got %+v, want %+v", tc.body, r.trends.usage.routing, want)
		}
	}
	if s := r.readings["b"].FiveHour; s == nil || s.Used == nil || *s.Used != 0 {
		t.Fatal("later diagnostics displaced an unexpired measurement")
	}
	r.record(t.Context(), "b", "automatic", &quotaWindows{Plan: &quotaPlan{}}, quotaUnreachable, now)
	want[routingKey{key, "", "five_hour_check", "failed"}]++
	r.inventory["c"] = account{ID: "c", Provider: "codex"}
	r.record(t.Context(), "c", "automatic", nil, quotaUnreachable, now)
	r.record(t.Context(), "b", "manual", &quotaWindows{}, nil, now)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	r.record(cancelled, "b", "manual", nil, quotaUnreachable, now)
	r.config.HistoryEnabled = false
	r.record(t.Context(), "b", "manual", nil, quotaUnreachable, now)
	if !maps.Equal(r.trends.usage.routing, want) {
		t.Fatalf("after failures: got %+v, want %+v", r.trends.usage.routing, want)
	}
}

func TestNonQuotaResponseCannotConfirmFiveHourBlock(t *testing.T) {
	w := quotaWindows{FiveHour: &sessionSample{Rejected: true, Reset: time.Now().Add(time.Hour)}}
	for _, status := range []int{400, 401, 403, 429} {
		u := usageRecord{Failed: true, ResponseHeaders: http.Header{unified + "5h-status": {"rejected"}}}
		u.Failure.StatusCode = status
		if status == 429 {
			u.ResponseHeaders.Set(unified+"overage-status", "rejected")
		}
		if u.fiveHourHeaders(w) != "failed" {
			t.Fatalf("misclassified non-quota HTTP %d", status)
		}
	}
}

func TestFiveHourHeadersCountEachClaudeAttemptOnce(t *testing.T) {
	r, _ := bindingFixture(t)
	s := testHistoryStore(t, r.config.HistoryPath)
	now := time.Now()
	const used, reset, status = unified + "5h-utilization", unified + "5h-reset", unified + "5h-status"
	future := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	want := make(map[string]int64)
	for i, tc := range []struct {
		headers http.Header
		failed  bool
		detail  string
	}{
		{http.Header{used: {"0"}, reset: {future}}, false, "measured"},
		{http.Header{status: {"rejected"}, reset: {future}}, true, "rejected"},
		{http.Header{unified + "7d-status": {"allowed"}}, false, "missing"},
		{nil, false, "missing"},
		{http.Header{status: {"allowed"}}, false, "partial"},
		{http.Header{used: {"0.01"}}, false, "partial"},
		{http.Header{used: {"private-header"}, reset: {future}}, false, "invalid"},
		{http.Header{used: {"0", "1"}, reset: {future}}, false, "invalid"},
		{http.Header{used: {"1"}, reset: {"1"}}, false, "stale"},
		{nil, true, "failed"},
	} {
		u := usageRecord{AuthID: "b", Model: "opus", Generate: true, Failed: tc.failed,
			RequestID: "private-" + strconv.Itoa(i), RequestedAt: now, ResponseHeaders: tc.headers}
		r.recordUsage(u, now)
		r.recordUsage(u, now)
		want[tc.detail]++
	}
	r.inventory["c"] = account{ID: "c", Provider: "codex"}
	r.recordUsage(usageRecord{AuthID: "c", Generate: true, Model: "codex", RequestedAt: now}, now)
	r.recordUsage(usageRecord{AuthID: "b", Generate: false, Model: "opus", RequestedAt: now}, now)
	batch := r.trends.usage.nextBatch(now, true)
	for range 2 {
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	const query = "SELECT coalesce(sum(events),0) FROM routing_5m WHERE kind='five_hour_headers'"
	var total int64
	for detail, count := range want {
		got := usageValue(t, s, query+" AND provider='claude' AND model='opus' AND account=? AND detail=?", accountKey(r.inventory["b"]), detail)
		if got != count {
			t.Fatalf("%s: got %d, want %d", detail, got, count)
		}
		total += count
	}
	if got := usageValue(t, s, query); got != total {
		t.Fatalf("unexpected header events: got %d, want %d", got, total)
	}
}
