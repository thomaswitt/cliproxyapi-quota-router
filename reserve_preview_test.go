package main

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestReservePreviewUsesOnlySpendableReserveUntilNextPoolReset(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 47, 0, 0, time.UTC)
	a := capacityFixture(now, "review", 85, 5, 6*time.Hour)
	b := capacityFixture(now, "other", 100, 20, 4*time.Hour)
	a.Policy.Limit = ptr(80)
	group := []row{a, b}
	p := planCapacity(nil, group, now)
	key := accountKey(a.account)
	// 15 points left on one 5x account give 3 pool points across 25x.
	for _, tc := range []struct {
		mode string
		keep int
		gain time.Duration
	}{
		{"all", 0, 3 * time.Hour},
		{"week", 5, 2 * time.Hour},
		{"session", 5, 2 * time.Hour},
		{"15m", 5, 15 * time.Minute},
	} {
		preview := p.previewRelease(key, tc.mode, tc.keep)
		if preview == nil || !preview.NextReset.Equal(b.Current.Reset) ||
			preview.AddedSeconds != tc.gain.Seconds() || preview.GapSeconds != (4*time.Hour-tc.gain).Seconds() {
			t.Fatalf("%s got %+v", tc.mode, preview)
		}
	}
	if !reflect.DeepEqual(p, planCapacity(nil, group, now)) {
		t.Fatal("preview modified the official projection")
	}
	b.Current.Reset = now.Add(75 * time.Minute)
	got := planCapacity(nil, group, now).previewRelease(key, "all", 0)
	if got.AddedSeconds != 75*60 || got.GapSeconds != 0 {
		t.Fatal("coverage extended past the next reset", got)
	}
}

func TestReservePreviewPreservesExistingCoverageAndGrantExpiry(t *testing.T) {
	now := time.Now().UTC()
	a := capacityFixture(now, "review", 79.875, 20, 3*time.Hour)
	a.Policy.Limit = ptr(80)
	p := planCapacity(nil, []row{a}, now)
	key := accountKey(a.account)
	// The first 7.5 minutes are already covered without accessing the reserve.
	if got := p.previewRelease(key, "15m", 5); got.AddedSeconds != 450 || got.GapSeconds != 9900 {
		t.Fatal("counted regular quota as a benefit", got)
	}
	a.Current.Used = 79
	p = planCapacity(nil, []row{a}, now)
	for _, mode := range []string{"15m", "session"} {
		if got := p.previewRelease(key, mode, 5); got.AddedSeconds != 0 || got.GapSeconds != 7200 {
			t.Fatal("unclaimed grant was counted", got)
		}
	}
	a.Current.Used = 10
	p = planCapacity(nil, []row{a}, now)
	if got := p.previewRelease(key, "all", 0); got.AddedSeconds != 0 || got.GapSeconds != 0 {
		t.Fatal("already covered until next reset", got)
	}
}

func TestReservePreviewFollowsHourlyDemand(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 55, 0, 0, time.UTC)
	a := capacityFixture(now, "review", 98, 20, 2*time.Hour)
	a.Policy.Limit = ptr(80)
	p := planCapacity(nil, []row{a}, now)
	// With no regular quota left the baseline gap already starts now.
	// 1 point in 5 minutes, then 1 point in 15 minutes.
	p.hourly[9], p.hourly[10] = 12, 4
	key := accountKey(a.account)
	if got := p.previewRelease(key, "all", 0); got.AddedSeconds != 1200 || got.GapSeconds != 6000 {
		t.Fatal("ignored the UTC hour boundary", got)
	}
	if got := p.previewRelease(key, "15m", 1); got.AddedSeconds != 300 || got.GapSeconds != 6900 {
		t.Fatal("projected past the emergency floor", got)
	}
}

func TestReservePreviewEndpointIsReadOnly(t *testing.T) {
	now := time.Now().UTC()
	r := waitingRouter("a")
	reset := now.Add(40 * time.Hour)
	request := func(payload string, want int) *reservePreview {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"Method": "POST", "Path": "/v0/management" + management + "/reserve-preview", "Body": []byte(payload)})
		result, err := r.management(raw)
		if err != nil {
			t.Fatal(err)
		}
		response := result.(map[string]any)
		if response["StatusCode"] != want {
			t.Fatal(response)
		}
		var preview *reservePreview
		if want == 200 {
			if err := json.Unmarshal(response["Body"].([]byte), &preview); err != nil {
				t.Fatal(err)
			}
		}
		return preview
	}
	request(`{"account_id":"a","mode":"week","keep":-1}`, 400)
	request(`{"account_id":"a","mode":"bogus"}`, 400)
	const release = `{"account_id":"a","mode":"all"}`
	if request(release, 200) != nil {
		t.Fatal("missing history produced an estimate")
	}
	for i := range 3 {
		at := now.Add(time.Duration(i-2) * time.Hour)
		r.record(t.Context(), "a", "manual", &quotaWindows{Weekly: &sample{78 + float64(i), reset, at}}, nil, at)
	}
	if got := request(release, 200); got == nil || !got.NextReset.Equal(reset) || got.AddedSeconds != 20*3600 {
		t.Fatal("incorrect projection", got)
	}
	if r.config.Accounts["a"].Until != nil || len(r.grants) != 0 {
		t.Fatal("preview released the reserve")
	}
}
