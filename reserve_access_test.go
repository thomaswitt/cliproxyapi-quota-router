package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestReserveRequest(t *testing.T) {
	for value, want := range map[string]int{"true": 1, " TRUE ": 1, "10%": 10, "100%": 100, "0%": 0, "1%": 1, "": 0, "1": 0, "10": 0, "false": 0, "10.5%": 0, "-1%": 0, "+5%": 0, "101%": 0, "true,false": 0, "10 %": 0, "00%": 0} {
		got, seen := reserveRequest(http.Header{"x-override-reserve": {value}})
		if !seen || got != want {
			t.Errorf("%q got %d,%v", value, got, seen)
		}
	}
	for _, h := range []http.Header{{reserveHeader: {"true", "10%"}}, {reserveHeader: {"true"}, "x-override-reserve": {"10%"}}} {
		if n, seen := reserveRequest(h); n != 0 || !seen {
			t.Fatal("ambiguous request", h)
		}
	}
	if n, seen := reserveRequest(nil); n != 0 || seen {
		t.Fatal("unmarked request")
	}
}

func reserveFixture(t *testing.T, now time.Time, mode string) (*router, bindingMetadata) {
	t.Helper()
	r := waitingRouter("a", "b")
	r.config.AutoRefresh = false
	scope := strings.Repeat("a", 64)
	r.config.ReserveClients = map[string]string{"Claude": scope}
	for _, id := range []string{"a", "b"} {
		r.readings[id] = observation{Current: &sample{Used: 81, At: now, Reset: now.Add(week)}}
	}
	body := fmt.Sprintf(`{"account_id":"a","mode":%q,"keep":5,"client":"Claude"}`, mode)
	if err := r.changeReserveAccess([]byte(body), now); err != nil {
		t.Fatal(err)
	}
	return r, bindingMetadata{Scope: scope, Session: "review", reserveKeep: 1}
}

func TestReserveAdmissionFloorAndScope(t *testing.T) {
	now := time.Now()
	r, m := reserveFixture(t, now, "15m")
	check := func(want string) {
		t.Helper()
		gate, global, _ := r.admission("a", m, now)
		if gate != want || global {
			t.Fatalf("got %q, global %t, want %q", gate, global, want)
		}
	}
	check("")
	if gate, _, _ := r.admission("b", m, now); gate != "limit" {
		t.Fatal("access leaked to another account")
	}
	m.reserveKeep = 0
	check("limit")
	m.reserveKeep = 10
	r.readings["a"].Current.Used = 89.9
	check("")
	r.readings["a"].Current.Used = 90
	check("limit")
	m.reserveKeep = 1
	check("")
	r.readings["a"].Current.Used = 95
	check("limit")
	r.readings["a"].Current.Used = 100
	check("limit")
	r.readings["a"].Current.Used = 81
	o := r.readings["a"]
	o.FiveHour = &sessionSample{Rejected: true, Reset: now.Add(time.Hour)}
	r.readings["a"] = o
	check("limit")
	o.FiveHour = nil
	r.readings["a"] = o
	o.Current.Reset = now.Add(week - time.Minute)
	check("limit")
	o.Current.Reset = now.Add(week)
	o.Current.At = now.Add(-sampleTTL)
	check("unknown")
	now = now.Add(15 * time.Minute)
	o.Current.At = now
	check("limit")
}

func TestReserveTrustedHostIdentity(t *testing.T) {
	r, m := reserveFixture(t, time.Now(), "week")
	for _, tc := range []struct {
		top, meta string
		granted   bool
	}{
		{"", m.Scope, false}, {m.Scope, "conflict", false}, {"other", "other", false}, {m.Scope, m.Scope, true},
	} {
		b, _ := json.Marshal(map[string]any{"RequestID": "R", "Model": "opus", "CallerScope": tc.top, "Metadata": map[string]string{"selected_auth_id": "a", "caller_scope": tc.meta}, "Headers": http.Header{reserveHeader: {"true"}}})
		reply, err := r.handle("request.intercept_after", b)
		got := reply.(map[string]any)
		if err != nil || (got["ClearHeaders"] != nil) != tc.granted || (got["Terminate"] == true) == tc.granted {
			t.Fatal(reply, err)
		}
	}
	body, _ := json.Marshal(r.overview(time.Now()))
	if strings.Contains(string(body), m.Scope) || r.grants["a"].Admissions != 1 {
		t.Fatal("scope exposed or count incorrect")
	}
	next := r.config
	next.ReserveClients = map[string]string{"Claude": strings.Repeat("b", 64)}
	r.reconfigureGrants(next)
	if len(r.grants) != 0 {
		t.Fatal("key rotation transferred a grant")
	}
}

func TestReserveSessionAtomicClaim(t *testing.T) {
	now := time.Now()
	r, m := reserveFixture(t, now, "session")
	for _, other := range []bindingMetadata{{Scope: m.Scope, reserveKeep: 1}, {Scope: m.Scope, reserveKeep: 1, Session: "count", Count: true}} {
		if gate, _, _ := r.admission("a", other, now); gate != "limit" {
			t.Fatal("non-session claimed access")
		}
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			meta := m
			meta.Session = fmt.Sprint(i)
			r.interceptWithBinding(meta.Session, "a", "opus", meta, now)
		})
	}
	wg.Wait()
	g := r.grants["a"]
	if g.Admissions != 1 || !g.Claimed || !g.Until.Equal(now.Add(time.Hour)) {
		t.Fatalf("claim %+v", g)
	}
	for key := range r.active {
		m.Session = key
	}
	later := now.Add(50 * time.Minute)
	r.readings["a"].Current.At = later
	r.interceptWithBinding("again", "a", "opus", m, later)
	if g.Admissions != 2 || !g.Until.Equal(later.Add(time.Hour)) {
		t.Fatal("no renewal")
	}
	if r.reserveGrant("a", g.Until) != nil {
		t.Fatal("expired session reusable")
	}
}

func TestReserveResponseCannotReopenAccount(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	r, m := reserveFixture(t, now, "15m")
	reset := now.Add(week)
	r.readings["a"].Current.Used = 80
	if _, ok := r.interceptWithBinding("review", "a", "opus", m, now).(struct{}); !ok {
		t.Fatal("review denied")
	}
	// Usage can arrive after the grant is revoked and the request has ended.
	delete(r.grants, "a")
	at := now.Add(time.Minute)
	response := usageRecord{AuthID: "a", RequestedAt: at, ResponseHeaders: http.Header{
		"anthropic-ratelimit-unified-7d-utilization": {"0.79"},
		"anthropic-ratelimit-unified-7d-reset":       {fmt.Sprint(reset.Unix() - 1)},
		"anthropic-ratelimit-unified-5h-utilization": {"0.15"},
		"anthropic-ratelimit-unified-5h-reset":       {fmt.Sprint(now.Add(time.Hour).Unix())},
	}}
	r.recordUsage(response, at)
	o := r.readings["a"]
	if o.Current.Used != 80 || !o.Current.At.Equal(now) || o.FiveHour == nil || *o.FiveHour.Used != 15 {
		t.Fatal("discarded five-hour data or changed the weekly reading", o)
	}
	if gate, _, _ := r.admission("a", bindingMetadata{}, at); gate != "limit" {
		t.Fatal("a rounded header reopened the reserve")
	}
	r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{79, reset, at}}, nil, at)
	if gate, _, _ := r.admission("a", bindingMetadata{}, at); gate != "" {
		t.Fatal("ignored a direct quota correction")
	}
}

func TestReserveRefreshRevokedDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		r, m := reserveFixture(t, now, "week")
		r.config.AutoRefresh = true
		o := r.readings["a"]
		o.Current.At = now.Add(-sampleTTL)
		o.NextAutoRefresh = now.Add(time.Hour)
		r.readings["a"] = o
		got := make(chan any, 1)
		go func() { got <- r.interceptWithBinding("test", "a", "opus", m, now) }()
		synctest.Wait()
		if r.waiting != 1 || r.readings["a"].NextAutoRefresh.After(now) {
			t.Fatal("no shared check")
		}
		if err := r.changeReserveAccess([]byte(`{"account_id":"a","mode":"revoke"}`), now); err != nil {
			t.Fatal(err)
		}
		if (<-got).(map[string]any)["StatusCode"] != 429 || len(r.grants) != 0 {
			t.Fatal("revocation ignored")
		}
	})
}
