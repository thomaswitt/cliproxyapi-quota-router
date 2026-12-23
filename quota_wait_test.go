package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func waitingRouter(ids ...string) *router {
	r := newRouter()
	r.config = settings{Enabled: true, AutoRefresh: true, Accounts: map[string]rule{}}
	r.inventoryReady, r.hostProxy = true, new(string)
	for _, id := range ids {
		r.inventory[id] = account{ID: id, Provider: "claude"}
		r.config.Accounts[id] = rule{Limit: ptr(80)}
	}
	return r
}

func assertRetryResponse(t *testing.T, response any) time.Duration {
	t.Helper()
	res, ok := response.(map[string]any)
	if !ok || res["StatusCode"] != http.StatusServiceUnavailable || res["TerminateScope"] != "credential" {
		t.Fatalf("want scoped 503, got %v", response)
	}
	h := res["ResponseHeaders"].(http.Header)
	seconds, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || seconds < 5 || seconds > 30 || h.Get("X-Should-Retry") != "true" {
		t.Fatalf("invalid retry response %v", h)
	}
	return time.Duration(seconds) * time.Second
}

func TestWaitBudgetAcrossAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a", "b", "c")
		start := time.Now()
		go func() {
			time.Sleep(6 * time.Second)
			r.record(t.Context(), "a", "automatic", nil, quotaUnreachable, time.Now())
		}()
		for _, id := range []string{"a", "b", "c"} {
			assertRetryResponse(t, r.intercept("same", id, "model", time.Now()))
		}
		if elapsed := time.Since(start); elapsed != 10*time.Second {
			t.Fatalf("waited %v across three candidates", elapsed)
		}
		r.handle("request.complete", []byte(`{"RequestID":"same","Outcome":"rejected"}`))
		if len(r.budgets) != 0 || r.waiting != 0 || len(r.active) != 0 {
			t.Fatal("request cleanup leaked state")
		}
	})
}

func TestRefreshSharedThroughShortOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		start := time.Now()
		const clients = 15
		var workers sync.WaitGroup
		results := make(chan any, clients)
		send := func(round int) {
			for i := range clients {
				workers.Go(func() {
					id := fmt.Sprintf("%d-%d", round, i)
					results <- r.intercept(id, "a", "model", time.Now())
					r.handle("request.complete", []byte(fmt.Sprintf(`{"RequestID":%q,"Outcome":"done"}`, id)))
				})
			}
			synctest.Wait()
			if r.waiting != clients {
				t.Fatalf("round %d has %d waiting", round, r.waiting)
			}
		}
		send(1)
		if jobs := r.dueRefreshes(time.Now()); len(jobs) != 1 {
			t.Fatalf("wanted one check for %d callers, got %v", clients, jobs)
		}
		// The provider times out at 8 s, comes back at 15 s. Each client
		// honors the one retry requested in the 503, on a fresh HTTP request.
		time.Sleep(8 * time.Second)
		r.record(t.Context(), "a", "automatic", nil, quotaUnreachable, time.Now())
		workers.Wait()
		var retry time.Duration
		for range clients {
			retry = assertRetryResponse(t, <-results)
			if retry != 30*time.Second {
				t.Fatalf("retry %v would race the hard cooldown", retry)
			}
		}
		time.Sleep(7 * time.Second)
		if jobs := r.dueRefreshes(time.Now()); len(jobs) != 0 {
			t.Fatal("retried ahead of cooldown")
		}
		time.Sleep(retry - 7*time.Second)
		send(2)
		time.Sleep(time.Until(r.readings["a"].NextAutoRefresh))
		if jobs := r.dueRefreshes(time.Now()); len(jobs) != 1 {
			t.Fatalf("wanted one retry, got %v", jobs)
		}
		time.Sleep(50 * time.Millisecond)
		r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{12, start.Add(week), time.Now()}}, nil, time.Now())
		workers.Wait()
		for range clients {
			if result := <-results; result != (struct{}{}) {
				t.Fatalf("retry blocked: %v", result)
			}
		}
		if len(r.budgets) != 0 || len(r.active) != 0 || r.waiting != 0 {
			t.Fatal("worker state leaked")
		}
	})
}

func TestQuotaWaitInterrupted(t *testing.T) {
	for _, event := range []string{"cancelled", "stopped", "disabled", "removed", "proxy", "passive", "reserve"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := waitingRouter("a")
				start := time.Now()
				result := make(chan any, 1)
				go func() { result <- r.intercept("req", "a", "model", start) }()
				synctest.Wait()
				time.Sleep(2 * time.Second)
				switch event {
				case "cancelled":
					r.handle("request.complete", []byte(`{"RequestID":"req","Outcome":"cancelled"}`))
					r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{12, start.Add(week), time.Now()}}, nil, time.Now())
				case "stopped":
					r.stop()
				case "disabled", "removed":
					r.mu.Lock()
					// A late reading and an inventory change can both arrive
					// before the waiter reacquires the lock.
					r.readings["a"] = observation{Current: &sample{12, start.Add(week), time.Now()}}
					inventory := map[string]account{}
					if event == "disabled" {
						inventory["a"] = account{ID: "a", Provider: "claude", Disabled: true}
					}
					r.replaceInventory(inventory, time.Now())
					r.mu.Unlock()
				case "proxy":
					r.mu.Lock()
					r.setHostProxyLocked(nil)
					r.mu.Unlock()
				case "passive":
					r.recordUsage(usageRecord{AuthID: "a", RequestedAt: time.Now(), ResponseHeaders: http.Header{
						"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.12"},
						"Anthropic-Ratelimit-Unified-7d-Reset":       {strconv.FormatInt(start.Add(week).Unix(), 10)},
					}}, time.Now())
				case "reserve":
					r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{80, start.Add(week), time.Now()}}, nil, time.Now())
				}
				got := <-result
				if time.Since(start) != 2*time.Second || r.waiting != 0 {
					t.Fatalf("late wakeup after %v", time.Since(start))
				}
				if event == "passive" {
					if got != (struct{}{}) || r.active["req"].ID != "a" {
						t.Fatal("traffic reading failed to release worker")
					}
					return
				}
				if len(r.active) != 0 {
					t.Fatal("late callback left phantom active request")
				}
				if event == "reserve" {
					resp := got.(map[string]any)
					if resp["StatusCode"] != 429 || resp["ResponseHeaders"].(http.Header).Get("Retry-After") != "" {
						t.Fatal("new reserve reading did not produce normal denial")
					}
				} else {
					assertRetryResponse(t, got)
				}
			})
		})
	}
}

func TestNoUnnecessaryWait(t *testing.T) {
	r := waitingRouter("a")
	r.config.AutoRefresh = false
	assertRetryResponse(t, r.intercept("manual", "a", "model", time.Now()))
	r.config.AutoRefresh = true
	assertRetryResponse(t, r.intercept("", "a", "model", time.Now()))
	r.record(t.Context(), "a", "automatic", nil, &quotaBackoff{time.Hour}, time.Now())
	assertRetryResponse(t, r.intercept("limited", "a", "model", time.Now()))
	if len(r.budgets) != 0 || len(r.wake) != 0 {
		t.Fatal("waited or requested a check with no practical way to use it")
	}
}

func TestTemporaryQuotaBackoff(t *testing.T) {
	r := waitingRouter("a")
	at := time.Now().UTC()
	for _, bounds := range [][2]int{{30, 33}, {54, 66}, {108, 132}, {270, 300}, {270, 300}} {
		r.record(context.Background(), "a", "automatic", nil, quotaUnreachable, at)
		o := r.readings["a"]
		if delay := o.NextAutoRefresh.Sub(at).Seconds(); delay < float64(bounds[0]) || delay > float64(bounds[1]) {
			t.Fatalf("delay %v outside %v", delay, bounds)
		}
		at = o.NextAutoRefresh
	}
	r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{12, at.Add(week), at}}, nil, at)
	if delay := r.readings["a"].NextAutoRefresh.Sub(at); delay < 45*time.Minute || delay > 75*time.Minute {
		t.Fatalf("no normal schedule after recovery: %v", delay)
	}
	r.record(t.Context(), "a", "automatic", nil, &temporaryQuotaError{status: 503}, at)
	if delay := r.readings["a"].NextAutoRefresh.Sub(at); delay < 30*time.Second || delay > 33*time.Second {
		t.Fatalf("did not restart transient backoff: %v", delay)
	}
	r.record(t.Context(), "a", "automatic", nil, &temporaryQuotaError{status: 503, delay: time.Hour}, at)
	if o := r.readings["a"]; !o.NextAutoRefresh.Equal(at.Add(time.Hour)) || !o.RefreshAfter.Equal(o.NextAutoRefresh) {
		t.Fatal("lost server backoff")
	}
}

func TestWaitForQuotaAtStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		r.starting = true
		r.inventoryReady = false
		r.hostProxy = nil
		start := time.Now()
		go func() {
			time.Sleep(time.Second)
			r.mu.Lock()
			r.setHostProxyLocked(new(string))
			r.inventoryReady = true
			r.starting = false
			r.mu.Unlock()
			time.Sleep(time.Second)
			r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{42, start.Add(week), time.Now()}}, nil, time.Now())
		}()
		if got := r.intercept("req", "a", "model", start); got != (struct{}{}) || time.Since(start) != 2*time.Second {
			t.Fatalf("startup request got %v after %v", got, time.Since(start))
		}
	})
}

func TestNativeStartupWait(t *testing.T) {
	for _, outcome := range []string{"verified", "timeout", "check_error", "blocked", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := waitingRouter("a")
				r.config.NativeRestore = true
				r.config.HistoryEnabled, r.config.HistoryPath = true, "fixture"
				a := r.inventory["a"]
				r.inventoryReady, r.starting = false, true
				r.inventoryError = "Unable to load connections"
				start := time.Now()
				result := make(chan any, 1)
				go func() { result <- r.intercept("req", "a", "opus", start) }()
				waiting := func() bool {
					synctest.Wait()
					r.mu.RLock()
					defer r.mu.RUnlock()
					return r.waiting == 1
				}
				if !waiting() {
					t.Fatal("a failed startup inventory scan allowed fallback")
				}
				time.Sleep(5 * time.Second)
				r.mu.Lock()
				r.inventoryReady, r.starting = true, false
				r.inventoryError = ""
				r.notifyQuotaWaiters()
				r.mu.Unlock()
				if !waiting() {
					t.Fatal("wait ended before the quota check")
				}
				detail := "retry"
				wantTime := 5 * time.Second
				switch outcome {
				case "timeout":
					wantTime = quotaWaitLimit
				case "cancelled":
					detail = "interrupted"
					r.handle("request.complete", []byte(`{"RequestID":"req","Outcome":"cancelled"}`))
				case "check_error":
					r.record(t.Context(), "a", "automatic", nil, quotaUnreachable, time.Now())
				case "verified", "blocked":
					detail = outcome
					balance := &sample{12, start.Add(week), time.Now()}
					if outcome == "blocked" {
						balance.Used = 80
					}
					r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: balance}, nil, time.Now())
				}
				reply := <-result
				if elapsed := time.Since(start); elapsed != wantTime || r.waiting != 0 {
					t.Fatalf("waited %v, want %v", elapsed, wantTime)
				}
				key := usageKey{historyBucket(time.Now()), a.Provider, accountKey(a), "opus"}
				if r.trends.usage.routing[routingKey{key, "", "startup_wait", detail}] != 1 {
					t.Fatalf("missing startup diagnosis %s", detail)
				}
				if outcome == "verified" {
					if reply != (struct{}{}) || r.active["req"].ID != a.ID {
						t.Fatalf("eligible request denied: %v", reply)
					}
					return
				}
				reject := reply.(map[string]any)
				if len(r.active) != 0 {
					t.Fatal("unverified account admitted")
				}
				if outcome == "blocked" {
					if reject["TerminateScope"] != "credential" || reject["StatusCode"] != 429 {
						t.Fatalf("confirmed block no longer allows failover: %v", reject)
					}
				} else if reject["TerminateScope"] != "request" || reject["StatusCode"] != 503 ||
					reject["ResponseHeaders"].(http.Header).Get("Retry-After") == "" {
					t.Fatalf("unresolved startup must prevent fallback and request a retry: %v", reject)
				}
			})
		})
	}
}

func TestFiveHourBlockDuringStartupWait(t *testing.T) {
	for _, mode := range []string{"full", "rejected", "reset", "warm"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := waitingRouter("a")
				r.config.NativeRestore = true
				r.config.HistoryEnabled, r.config.HistoryPath = true, "fixture"
				if mode == "warm" {
					r.startedAt = time.Now().Add(-startupQuotaWindow)
				}
				go func() {
					time.Sleep(time.Second)
					now := time.Now()
					h := &sessionSample{At: now, Used: ptr(100), Reset: now.Add(time.Hour)}
					if mode == "rejected" {
						h.Used, h.Rejected = nil, true
					} else if mode == "reset" {
						h.Reset = now
					}
					r.record(t.Context(), "a", "automatic", &quotaWindows{
						Weekly: &sample{12, now.Add(week), now}, FiveHour: h,
					}, nil, now)
				}()
				reply := r.intercept("req", "a", "opus", time.Now())
				if mode == "warm" || mode == "reset" {
					if reply != (struct{}{}) {
						t.Fatalf("unexpected block: %v", reply)
					}
					return
				}
				res, ok := reply.(map[string]any)
				if !ok || res["StatusCode"] != 429 || res["TerminateScope"] != "credential" || len(r.active) != 0 {
					t.Fatalf("five-hour block must allow normal fallback: %v", reply)
				}
				var body struct {
					Error struct{ Type, Message string }
				}
				if err := json.Unmarshal(res["ResponseBody"].([]byte), &body); err != nil ||
					body.Error.Type != "five_hour_limit" || body.Error.Message != "This connection has reached its five-hour limit." {
					t.Fatalf("misleading quota error: %+v", body)
				}
				observed := r.trends.usage.requests[sha256.Sum256([]byte("req"))]
				key := usageKey{historyBucket(time.Now()), "claude", accountKey(r.inventory["a"]), "opus"}
				if observed == nil || observed.rejection != "five_hour_429" ||
					r.trends.usage.routing[routingKey{key, "", "startup_wait", "blocked"}] != 1 {
					t.Fatal("five-hour block missing from startup diagnostics")
				}
				if got := observed.detail("rejected", http.StatusTooManyRequests); got != "five_hour_429" {
					t.Fatalf("misclassified terminal rejection: %s", got)
				}
				// The same reading can arrive before another provisional
				// selection reaches its final admission callback.
				next, ok := r.intercept("next", "a", "opus", time.Now()).(map[string]any)
				if !ok || next["StatusCode"] != 429 || next["TerminateScope"] != "credential" {
					t.Fatalf("concurrent selection ignored the confirmed block: %v", next)
				}
			})
		})
	}
}

func TestWaitAfterWeeklyReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := waitingRouter("a")
		now := time.Now()
		r.readings["a"] = observation{Current: &sample{1, now, now.Add(-time.Hour)}, NextAutoRefresh: now.Add(time.Hour)}
		go func() {
			<-r.wake
			r.mu.Lock()
			jobs := r.dueRefreshes(now)
			r.mu.Unlock()
			if len(jobs) != 1 {
				t.Error("no automatic refresh after weekly reset")
				return
			}
			time.Sleep(time.Second)
			r.record(t.Context(), "a", "automatic", &quotaWindows{Weekly: &sample{3, now.Add(week), time.Now()}}, nil, time.Now())
		}()
		if got := r.intercept("req", "a", "m", now); got != (struct{}{}) || time.Since(now) != time.Second {
			t.Fatalf("fresh week blocked: %v", got)
		}
	})
}
