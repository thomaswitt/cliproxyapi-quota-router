package main

import (
	"context"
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
