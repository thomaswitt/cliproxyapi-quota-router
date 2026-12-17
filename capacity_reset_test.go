package main

import (
	"reflect"
	"testing"
	"time"
)

func TestResetScenarioIsIndependent(t *testing.T) {
	now := time.Date(2026, 12, 17, 7, 37, 0, 0, time.UTC)
	a := capacityFixture(now, "late", 0, 1, 100*time.Hour)
	b := capacityFixture(now, "early", 0, 1, 10*time.Hour)
	a.Priority = 10
	rows := []row{a, b}
	p := planCapacityWithWorkweek(nil, rows, now, time.UTC)
	if p.Unused != 50 || p.Unmet != 18 || p.ResetFirst != nil {
		t.Fatal("unexpected baseline", p.Unused, p.Unmet)
	}
	p.compareResets()
	if got := p.ResetFirst; got == nil || got.Unused != 40 || got.Unmet != 8 || got.GapSeconds != 8*3600 {
		t.Fatalf("unexpected reset-first comparison %+v", got)
	}
	p.ResetFirst = nil
	if !reflect.DeepEqual(p, planCapacityWithWorkweek(nil, rows, now, time.UTC)) {
		t.Fatal("comparison mutated the production forecast")
	}
	b.Current.Reset = a.Current.Reset
	p = planCapacity(nil, rows, now)
	p.compareResets()
	if p.ResetFirst.Unused != p.Unused || p.ResetFirst.Unmet != p.Unmet {
		t.Fatal("simultaneous resets should be equivalent")
	}
	p = planCapacity(nil, rows[:1], now)
	p.compareResets()
	if p.ResetFirst != nil {
		t.Fatal("single account has no alternative spending order")
	}
}

func BenchmarkDashboardWithHistory(b *testing.B) {
	now := time.Now().UTC()
	r := testUsageRouter(b.TempDir(), now)
	clear(r.inventory)
	r.inventoryReady = true
	resetCandidates(r, now)
	for id, a := range r.inventory {
		o := r.readings[id]
		o.Plan = quotaPlan{Weight: 20}
		r.readings[a.ID] = o
	}
	for _, test := range []struct {
		name string
		zone *time.Location
	}{{"overview", nil}, {"statistics", time.UTC}} {
		b.Run(test.name, func(b *testing.B) {
			if _, plans := r.dashboardSnapshot(now, test.zone); plans["claude"] == nil {
				b.Fatal("need a live projection for this benchmark")
			}
			b.ReportAllocs()
			for b.Loop() {
				r.overviewWithWorkweek(now, test.zone)
			}
		})
	}
}
