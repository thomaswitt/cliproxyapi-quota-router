//go:build unix

package main

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRefusalHistoryProjects(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "history.db"), t.TempDir()
	s := testHistoryStore(t, path)
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00github.com/owner/example")))
	rec := projectRegistration{Version: 1, ID: id, Name: "example", Owner: "owner", Group: "epic", Issue: 3809}
	testProject(t, dir, projectSessionID, rec)
	r := testUsageRouter(path, now)
	r.config.ProjectRegistryDir = dir
	r.config.ProjectAliases = map[string]string{id: "Sample"}
	r.inventory["second"] = account{ID: "second", Provider: "claude", Email: "other@example.invalid"}
	r.inventory["third"] = account{ID: "third", Provider: "codex"}
	u := usageRecord{AuthID: "example.json", Generate: true, Failed: true, Stream: true, SessionID: projectSessionID,
		Model: "alias", ResponseModel: "opus", Latency: time.Second}
	u.Failure.StatusCode, u.Failure.Body = 400, true
	record := func(request string, ago time.Duration) {
		u.RequestID, u.RequestedAt = request, now.Add(-ago-u.Latency)
		r.recordUsage(u, now)
	}
	record("outside", 7*time.Minute)
	record("first", 2*time.Minute)
	record("last", 0)
	record("last", 5*time.Second)
	record("late", 30*time.Second)
	u.AuthID = "second"
	record("another", time.Minute)
	u.ResponseModel = "sonnet"
	record("other model", 10*time.Second)
	u.SessionID = otherProjectSession
	record("no assignment", 20*time.Second)
	u.AuthID = "third"
	record("codex", 0)
	u.AuthID, u.Failure.StatusCode = "second", 429
	record("quota", 0)
	u.Failure.StatusCode, u.Failure.Body = 400, false
	record("ordinary 400", 0)
	batch := r.trends.usage.nextBatch(now, false)
	batch.resolveProjects(dir, now)
	if err := s.saveUsage(batch, now); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, s, "SELECT count(*) FROM refusal_5m WHERE worker='epic' AND attempts=2") != 1 {
		t.Fatal("late callback or duplicate changed the bucket count")
	}
	want := []map[string]any{
		{"project_id": id, "project": "Sample", "issue": int64(3809), "github_repo": "owner/example", "model": "opus",
			"first_at": now.Unix() - 120, "last_at": now.Unix(), "attempts": int64(4)},
		{"project_id": id, "project": "Sample", "issue": int64(3809), "github_repo": "owner/example", "model": "sonnet",
			"first_at": now.Unix() - 10, "last_at": now.Unix() - 10, "attempts": int64(1)},
		{"project_id": "unassigned", "project": "Unassigned", "issue": int64(0), "model": "sonnet",
			"first_at": now.Unix() - 20, "last_at": now.Unix() - 20, "attempts": int64(1)},
	}
	for _, projects := range []bool{false, true} {
		got := projectStatistics(t, r, now, statisticsQuery{Projects: projects}).Refusals
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("projects=%t, unexpected refusals %+v", projects, got)
		}
	}
	q := statisticsQuery{Projects: true, Provider: "claude", Account: "other@example.invalid", Model: "opus"}
	got := projectStatistics(t, r, now, q).Refusals
	if len(got) != 1 || got[0]["attempts"] != int64(1) || got[0]["last_at"] != now.Unix()-60 {
		t.Fatal("account or model filter ignored", got)
	}
	for _, q := range []statisticsQuery{{Provider: "codex"}, {Model: "absent"}, {Account: "absent"}} {
		if got := projectStatistics(t, r, now, q).Refusals; got == nil || len(got) != 0 {
			t.Fatal("expected empty array", q, got)
		}
	}
	if _, err := s.db.Exec("UPDATE refusal_5m SET owner='other'"); err != nil {
		t.Fatal(err)
	}
	if got := projectStatistics(t, r, now, q).Refusals; len(got) != 1 || got[0]["github_repo"] != nil {
		t.Fatal("linked mismatched GitHub owner", got)
	}
	r.config.ProjectRegistryDir = ""
	got = projectStatistics(t, r, now, statisticsQuery{}).Refusals
	if len(got) != 2 || got[1]["attempts"] != int64(2) || got[1]["project_id"] != "unmeasured" || got[0]["issue"] != int64(0) ||
		strings.Contains(fmt.Sprint(got), id) {
		t.Fatal("disabled project tracking disclosed project metadata or lost attempts", got)
	}
}

func TestRefusalHistoryReplayAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	now := time.Now()
	r := testUsageRouter(path, now)
	u := usageRecord{AuthID: "example.json", Generate: true, Failed: true, Model: "opus", RequestID: "refused"}
	u.Failure.StatusCode, u.Failure.Body = 400, true
	r.recordUsage(u, now)
	b := r.trends.usage.nextBatch(now, false)
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON usage_5m BEGIN SELECT RAISE(ABORT,'io error'); END"); err != nil {
		t.Fatal(err)
	}
	if s.saveUsage(b, now) == nil || usageValue(t, s, "SELECT count(*) FROM refusal_5m") != 0 {
		t.Fatal("refusal survived failed usage commit")
	}
	if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	restart := testUsageRouter(path, now)
	restart.recordUsage(u, now)
	for _, batch := range []*usageBatch{b, b, restart.trends.usage.nextBatch(now, false)} {
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT attempts FROM refusal_5m WHERE project_id='unmeasured' AND issue=0") != 1 {
		t.Fatal("replayed refusal counted twice")
	}
	later := now.Add(storeRetention + 5*time.Minute)
	if err := s.saveUsage(&usageBatch{start: later, through: later, seq: 1}, later); err != nil {
		t.Fatal(err)
	}
	if usageValue(t, s, "SELECT count(*) FROM refusal_5m") != 0 {
		t.Fatal("refusal outlived usage retention")
	}
	if _, err := s.db.Exec("DROP TABLE refusal_5m"); err != nil {
		t.Fatal(err)
	}
	if got := projectStatistics(t, r, now, statisticsQuery{}).Refusals; got == nil || len(got) != 0 {
		t.Fatal("expected empty refusal history on a legacy database", got)
	}
}
