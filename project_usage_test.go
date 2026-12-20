//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const projectSessionID = "claude:f1234567-0000-4040-8888-123456789ade"
const otherProjectSession = "claude:f1234567-0000-4040-8888-123456789adf"

func testProject(t *testing.T, dir, session string, registration projectRegistration) string {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, fmt.Sprintf("%x.json", projectRoot(session)))
	data, err := json.Marshal(registration)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name, data, 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func projectStatistics(t *testing.T, r *router, now time.Time, query statisticsQuery) statisticsReport {
	t.Helper()
	edge := now.Truncate(5 * time.Minute).Unix()
	query.Edges = []int64{edge - 300, edge + 300}
	payload, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.statistics(payload, now)
	if err != nil {
		t.Fatal(err)
	}
	return report.(statisticsReport)
}

func TestProjectRegistration(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	id := projectRoot(projectSessionID)
	if id == [32]byte{} {
		t.Fatal("missing digest")
	}
	for _, s := range []string{"claude:" + strings.ToUpper(projectSessionID[7:]), projectSessionID + ":agent:a-5:agent:b", projectSessionID + ":agent:inner"} {
		if projectRoot(s) != id {
			t.Fatal("agent or case changed project root")
		}
	}
	for _, s := range []string{projectSessionID + ":agent:", projectSessionID + "junk", "other:" + projectSessionID, strings.Repeat("x", 1025), "claude:not-a-uuid", "claude:00000000-0000-0000-0000-000000000000"} {
		if projectRoot(s) != [32]byte{} {
			t.Fatal("accepted invalid identity")
		}
	}
	rec := projectRegistration{Version: 1, ID: strings.Repeat("a", 64), Name: "sample", Group: "bug", Issue: 845}
	path := testProject(t, dir, projectSessionID, rec)
	root := openRegistry(dir)
	if root == nil {
		t.Fatal("registry unavailable")
	}
	defer root.Close()
	if p, ok := readRegistration(root, id, now.Add(6*time.Hour)); !ok || p != rec {
		t.Fatalf("lost assignment during pause: %+v", p)
	}
	if _, ok := readRegistration(root, id, now.Add(91*24*time.Hour)); ok {
		t.Fatal("stale registration")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRegistration(root, id, now); ok {
		t.Fatal("nonprivate file accepted")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".old", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRegistration(root, id, now); ok {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if other := openRegistry(dir); other != nil {
		other.Close()
		t.Fatal("nonprivate directory accepted")
	}
	for _, label := range []string{"../local", "https://example.com", "user@name", "a\nb", "", strings.Repeat("x", 129)} {
		rec.Name = label
		if rec.valid() {
			t.Fatal("bad label allowed")
		}
	}
}

func TestProjectIssueOrigin(t *testing.T) {
	for _, origin := range []string{"gitlab.com/owner/example", "github.com/other/example", "github.com/owner/../private", "local:/owner/example"} {
		id := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00"+origin)))
		if projectGitHubRepo(id, "owner", "example") != "" || projectGitHubRepo(id, "owner", "../private") != "" {
			t.Errorf("unexpected GitHub link for %q", origin)
		}
	}
}

func TestProjectsOptionalUsageAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(5 * time.Minute).Add(time.Minute)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("quota-repository:v1\x00github.com/owner/example")))
	rec := projectRegistration{Version: 1, ID: id, Name: "example", Owner: "owner", Group: "epic", Issue: 1042, Parent: 1000}
	testProject(t, dir, projectSessionID, rec)
	r := testUsageRouter(path, now)
	u := usageRecord{AuthID: "example.json", Model: "opus", RequestedAt: now, Generate: true, SessionID: projectSessionID}
	u.Detail.TotalTokens = 23
	u.Detail.InputTokens = 23
	record := func(id string) {
		u.RequestID = id
		r.recordUsage(u, now)
	}
	flush := func() {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.writeHistory(ctx, path); err != nil {
			t.Fatal(err)
		}
	}
	query := statisticsQuery{Projects: true}
	if got := projectStatistics(t, r, now, query); got.Projects != nil {
		t.Fatal("Projects on without config")
	}
	record("before")
	flush()
	r = testUsageRouter(path, now)
	r.config.ProjectRegistryDir = dir
	r.inventory["other"] = account{ID: "other", Provider: "claude", Email: "second@example.invalid"}
	r.inventory["third"] = account{ID: "third", Provider: "codex", Email: "third"}
	record("new")
	record("new")
	u.SessionID += ":agent:demo"
	u.AuthID = "other"
	u.Model = "sonnet"
	record("child")
	u.Failed = true
	record("fail")
	u.ParentSessionID = projectSessionID
	u.SessionID = otherProjectSession
	u.Failed = false
	record("fork")
	u.AuthID = "third"
	u.SessionID = projectSessionID
	u.Model = "gpt"
	record("codex")
	flush()
	r.config.ProjectAliases = map[string]string{rec.ID: "Example App"}
	if plain := projectStatistics(t, r, now, statisticsQuery{}); plain.Projects != nil || !slices.Contains(plain.Models, "gpt") {
		t.Fatal("standard statistics changed")
	}
	report := projectStatistics(t, r, now, query)
	if !report.Projects.Available || slices.Contains(report.Models, "gpt") || report.Projects.FirstBucket != now.Truncate(5*time.Minute).Unix() {
		t.Fatal("wrong project state or models")
	}
	counts := map[string]int64{}
	for _, row := range report.Projects.Rows {
		name := row["project"].(string)
		counts[name] += row["success"].(int64) + row["failed"].(int64)
		if name == "Example App" && (row["issue"] != int64(1042) || row["parent"] != int64(1000) || row["group"] != "epic" || row["github_repo"] != "owner/example") {
			t.Fatal(row)
		}
	}
	if len(counts) != 3 || counts["Example App"] != 3 || counts["Not measured"] != 1 || counts["Unassigned"] != 1 {
		t.Fatal(counts)
	}
	for _, c := range usageColumns {
		var delta int64
		for _, row := range report.Usage {
			if row["provider"] != "claude" {
				t.Fatal("Other provider included in project totals")
			}
			delta += row[c].(int64)
		}
		for _, row := range report.Projects.Rows {
			delta -= row[c].(int64)
		}
		if delta != 0 {
			t.Errorf("%s differs by %d", c, delta)
		}
	}
	query.Provider, query.Account, query.Model = "claude", "second@example.invalid", "sonnet"
	data := projectStatistics(t, r, now, query).Projects
	if len(data.Rows) != 2 {
		t.Fatal("wrong filtered rows", data)
	}
	r.config.ProjectRegistryDir = filepath.Join(dir, "missing")
	data = projectStatistics(t, r, now, query).Projects
	if data.Available || len(data.Rows) != 2 {
		t.Fatal("lost history when source disappeared")
	}
	r.config.HistoryPath = filepath.Join(t.TempDir(), "fresh.db")
	r.config.ProjectRegistryDir = dir
	if data = projectStatistics(t, r, now, query).Projects; !data.Available || len(data.Rows) != 0 {
		t.Fatal("fresh database not empty")
	}
}

func TestProjectBatchIsFrozenAcrossRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	dir := t.TempDir()
	now := time.Now()
	rec := projectRegistration{Version: 1, ID: strings.Repeat("a", 64), Name: "one"}
	testProject(t, dir, projectSessionID, rec)
	r := testUsageRouter(path, now)
	r.config.ProjectRegistryDir = dir
	r.recordUsage(usageRecord{AuthID: "example.json", SessionID: projectSessionID, Generate: true, Model: "opus", RequestedAt: now, RequestID: "r"}, now)
	batch := r.trends.usage.nextBatch(now, false)
	batch.resolveProjects(dir, now)
	if _, err := s.db.Exec("CREATE TRIGGER broken BEFORE INSERT ON project_usage_5m BEGIN SELECT RAISE(ABORT,'io error'); END"); err != nil {
		t.Fatal(err)
	}
	if s.saveUsage(batch, now) == nil || usageValue(t, s, "SELECT count(*) FROM usage_5m") != 0 {
		t.Fatal("partial transaction")
	}
	if _, err := s.db.Exec("DROP TRIGGER broken"); err != nil {
		t.Fatal(err)
	}
	rec.Name = "two"
	testProject(t, dir, projectSessionID, rec)
	for range 2 {
		batch.resolveProjects(dir, now)
		if err := s.saveUsage(batch, now); err != nil {
			t.Fatal(err)
		}
	}
	if usageValue(t, s, "SELECT sum(success) FROM project_usage_5m WHERE name='one'") != 1 {
		t.Fatal("changed on replay")
	}
}

func TestProjectLabels(t *testing.T) {
	rows := []map[string]any{
		{"project_id": "A", "name": "API", "owner": "left"}, {"project_id": "B", "name": "api", "owner": "right"},
		{"project_id": "C", "name": "local", "owner": ""}, {"project_id": "D", "name": "local", "owner": ""},
		{"project_id": "E", "name": "Airfield", "owner": "left"},
	}
	names := projectNames(rows, nil)
	if names["A"] != "left/API" || names["B"] != "right/api" || names["C"] == names["D"] || names["E"] != "Airfield" {
		t.Fatal(names)
	}
}
