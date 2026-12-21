//go:build darwin || linux

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reviewFixture(t *testing.T) (*router, pacingRequest, usageRecord, workerReviewKey) {
	t.Helper()
	registry, dir := t.TempDir(), t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	reg := projectRegistration{Version: 1, ID: strings.Repeat("a", 64), Name: "demo", Group: "bug", Issue: 1}
	testProject(t, registry, projectSessionID, reg)
	reg.Group, reg.Issue = "", 0
	testProject(t, registry, otherProjectSession, reg)
	r := testUsageRouter(filepath.Join(t.TempDir(), "history.db"), time.Now())
	r.config.ProjectRegistryDir, r.config.WorkerReviewDir = registry, dir
	q := workerRequest()
	q.Headers = http.Header{"X-Claude-Code-Session-Id": {projectSessionID[7:]}}
	u := usageRecord{AuthID: "example.json", Generate: true, Failed: true, SessionID: projectSessionID,
		Model: q.Model, RequestedAt: time.Now().Add(-time.Minute)}
	u.Failure.StatusCode, u.Failure.Body = 400, true
	return r, q, u, reviewKey(dir, projectRoot(projectSessionID))
}

func TestWorkerReviewScope(t *testing.T) {
	r, q, u, key := reviewFixture(t)
	r.inventory["other"] = account{ID: "other", Provider: "codex"}
	for _, change := range []func(*usageRecord){
		func(u *usageRecord) { u.AuthID = "other" },
		func(u *usageRecord) { u.SessionID = otherProjectSession },
		func(u *usageRecord) { u.SessionID = "" },
		func(u *usageRecord) { u.Generate = false },
		func(u *usageRecord) { u.Failed = false },
		func(u *usageRecord) { u.Failure.Body = false },
		func(u *usageRecord) { u.Failure.StatusCode = 429 },
	} {
		other := u
		change(&other)
		r.recordUsage(other, time.Now())
	}
	if files, err := os.ReadDir(key.dir); err != nil || len(files) != 0 {
		t.Fatal("unrelated failure created a hold", files, err)
	}

	r.recordUsage(u, time.Now())
	path := filepath.Join(key.dir, key.name+".hold")
	info, err := os.Lstat(path)
	if err != nil || info.Size() != 0 || info.Mode() != 0600 || !r.workerHeld(q) {
		t.Fatal("missing or unsafe hold", err)
	}
	// The initial guard runs even without a pacing header or canonical metadata.
	data, _ := json.Marshal(q)
	response, err := r.pacingIntercept(data, time.Now())
	reply, ok := response.(map[string]any)
	if err != nil || !ok || reply["Terminate"] != true || reply["StatusCode"] != 400 {
		t.Fatalf("unexpected result %+v %v", response, err)
	}
	body := string(reply["ResponseBody"].([]byte))
	headers := reply["ResponseHeaders"].(http.Header)
	if headers.Get("X-Should-Retry") != "false" || headers.Get("Retry-After") != "" ||
		!strings.Contains(body, "[reasoning_extraction]") || strings.Contains(body, "claude refusal (") {
		t.Fatal("local error confused with provider response", headers, body)
	}
	restart := &router{config: r.config}
	q.Metadata.Session = projectSessionID + ":agent:sub"
	q.Headers, q.Model = nil, "claude-sonnet-5-5"
	if !restart.workerHeld(q) {
		t.Fatal("restart or model change lost the hold")
	}
	q.Headers = http.Header{"X-Claude-Code-Session-Id": {otherProjectSession[7:]}}
	if restart.workerHeld(q) {
		t.Fatal("conflicting headers mapped to a worker")
	}
	q.Metadata.Session = otherProjectSession
	if restart.workerHeld(q) {
		t.Fatal("held another session")
	}
	q.Metadata.Session, q.Headers = projectSessionID, nil
	q.Metadata.Count = true
	if restart.workerHeld(q) {
		t.Fatal("held a token count")
	}
	q.Metadata.Count = false
	restart.config.WorkerReviewDir = ""
	if restart.workerHeld(q) {
		t.Fatal("guard must be opt-in")
	}
}

func TestWorkerReviewRenewalAndReplay(t *testing.T) {
	r, q, u, key := reviewFixture(t)
	now := time.Now()
	path := filepath.Join(key.dir, key.name+".hold")
	r.recordUsage(u, now)
	old := now.Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	r.recordUsage(u, now)
	if info, err := os.Stat(path); err != nil || !info.ModTime().After(old) {
		t.Fatal("duplicate did not invalidate a concurrent review", err)
	}
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(key.dir, key.name+".reviewed")); err != nil {
		t.Fatal(err)
	}
	r.recordUsage(u, now)
	if r.workerHeld(q) {
		t.Fatal("delayed old refusal overrode manual review")
	}
	lock, err := os.Open(key.dir)
	if err != nil || !lockReviewDirectory(lock) {
		t.Fatal("test lock unavailable", err)
	}
	newer := u
	newer.RequestedAt = now.Add(time.Second)
	r.recordUsage(newer, newer.RequestedAt)
	r.recordUsage(u, newer.RequestedAt)
	if !r.workerHeld(q) {
		t.Fatal("worker escaped while review directory locked")
	}
	lock.Close()
	if !r.workerHeld(q) || !(&router{config: r.config}).workerHeld(q) {
		t.Fatal("new refusal lost after replay or lock contention")
	}
}

func TestWorkerReviewSettings(t *testing.T) {
	for _, raw := range []string{"worker_review_dir: /demo", "project_registry_dir: /demo\nworker_review_dir: /demo/", "project_registry_dir: /demo\nworker_review_dir: relative"} {
		if _, err := parseSettings([]byte(raw)); err == nil {
			t.Fatal("unsafe review configuration accepted")
		}
	}
	r, _, _, key := reviewFixture(t)
	raw := []byte("project_registry_dir: " + r.config.ProjectRegistryDir + "\nworker_review_dir: " + key.dir)
	if _, err := parseSettings(raw); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key.dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := parseSettings(raw); err == nil {
		t.Fatal("accepted a public review directory")
	}
}
