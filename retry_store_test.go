package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRetriesAfterReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	store := testHistoryStore(t, path)
	at := time.Unix(1800000000, 0).UTC()
	worker := sha256.Sum256([]byte("quota-worker:v1\x0011111111-2222-4333-8444-555555555555"))
	const model = "claude-opus-5-5"
	event := func(id byte, s int, status string) retryEvent {
		end := at.Add(time.Duration(s) * time.Second)
		return retryEvent{key: [32]byte{id}, kind: "prompt", model: model, worker: worker, started: end.Add(-time.Second), at: end, status: status}
	}
	reject := event(1, 0, "429")
	reject.wait = 302
	parallel := event(1, 10, "succeeded")
	parallel.started = at.Add(-time.Second)
	unlinked := event(2, 20, "429")
	unlinked.kind = "worker"
	second := event(1, 301, "429")
	second.wait = 1
	b := &usageBatch{seq: 1, start: at, through: second.at, retries: []retryEvent{reject, parallel, event(8, 15, "succeeded"), unlinked, second, event(3, 302, "429")}}
	for range 2 {
		if err := store.saveUsage(b, b.through); err != nil {
			t.Fatal(err)
		}
	}
	read := func(modelFilter string, until int64) pacingReport {
		t.Helper()
		tx, err := store.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var p pacingReport
		if err = p.readPacing(t.Context(), tx, statisticsQuery{Model: modelFilter, Edges: []int64{at.Unix(), at.Unix() + until}}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := read("", 600); len(p.Retries) != 2 || p.Retries[0].Resumed != 0 || p.Retries[1].Jobs != 0 || p.Retries[1].Responses != 1 {
		t.Fatalf("concurrent, unrelated or unverified activity: %+v", p)
	}
	store = testHistoryStore(t, path)
	b = &usageBatch{run: [16]byte{1}, seq: 1, start: second.at, through: at.Add(7 * time.Hour), retries: []retryEvent{event(1, 306, "succeeded"), event(3, 310, "canceled"), event(3, 7*3600, "succeeded")}}
	if err := store.saveUsage(b, b.through); err != nil {
		t.Fatal(err)
	}
	f := &workerFeedback{Finished: []workerEnding{{Worker: fmt.Sprintf("%x", worker), At: at.Unix() + 400, Result: "completed"}}}
	for range 2 {
		if err := store.savePacing(pacingSnapshot{}, f, at); err != nil {
			t.Fatal(err)
		}
	}
	p := read(model, 600)
	r := p.Retries[0]
	if r.Jobs != 2 || r.Responses != 3 || r.Resumed != 1 || r.Canceled != 1 || r.WithHint != 1 || *r.MedianHint != 302 || *r.MedianWait != 306 || len(p.Endings) != 1 || p.Endings[0].Completed != 1 {
		t.Fatalf("incorrect grouping: %+v", p)
	}
	if r := read("", 300).Retries[0]; r.Jobs != 1 || r.Responses != 1 || r.Resumed != 1 {
		t.Fatalf("date filter: %+v", r)
	}
	if p := read("another", 600); len(p.Retries)+len(p.Endings) != 0 {
		t.Fatal("model filter")
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), f.Finished[0].Worker) {
		t.Fatal("leaked digest")
	}
	b.seq++
	b.retries = nil
	if err := store.saveUsage(b, at.Add(storeRetention+24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if p := read("", 600); len(p.Retries) != 0 {
		t.Fatal("expired rows")
	}
}

func TestLateConcurrent429DoesNotHideFirstRecovery(t *testing.T) {
	store := testHistoryStore(t, filepath.Join(t.TempDir(), "history.db"))
	now := time.Unix(1800000000, 0)
	first := retryEvent{model: "claude-opus-5-5", kind: "prompt", key: [32]byte{1}, at: now, status: "429"}
	second, success := first, first
	second.at = now.Add(2 * time.Second)
	success.status, success.started, success.at = "succeeded", now.Add(time.Second), now.Add(3*time.Second)
	b := &usageBatch{seq: 1, start: now, through: success.at, retries: []retryEvent{success, second, first}}
	if err := store.saveUsage(b, b.through); err != nil {
		t.Fatal(err)
	}
	var count, resumed int64
	if err := store.db.QueryRow("SELECT responses, success_ns FROM retry_blocks").Scan(&count, &resumed); err != nil || count != 2 || resumed != success.at.UnixNano() {
		t.Fatalf("count=%d success=%d err=%v", count, resumed, err)
	}
}

func TestWorkerEndingValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pacing-workers.json")
	const now = 1800000000
	for _, x := range []struct {
		digest, result string
		at             int64
		ok             bool
	}{
		{strings.Repeat("a", 64), "quota_aborted", now, true},
		{"session", "completed", now, false}, {strings.Repeat("a", 64), "waiting", now, false},
		{strings.Repeat("a", 64), "completed", now + 1, false}, {strings.Repeat("a", 64), "other_aborted", now - 86401, false},
	} {
		body := fmt.Sprintf(`{"version":1,"observed_at":%d,"expires_at":%d,"model":"claude-opus-5-5","queue":"epic","mode":"observe","finished":[{"worker":%q,"result":%q,"at":%d}]}`, now, now+90, x.digest, x.result, x.at)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if f, err := readWorkerFeedback(path, now); (err == nil && f != nil) != x.ok {
			t.Fatalf("%+v: %v", x, err)
		}
	}
}
