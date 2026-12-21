package main

import (
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"time"
)

type workerReviewKey struct {
	dir, name string
}

func (s settings) validReviewDirectories() bool {
	info := func(path string) os.FileInfo {
		dir := openRegistry(path)
		if dir == nil {
			return nil
		}
		defer dir.Close()
		stat, err := dir.Stat(".")
		if err != nil || stat.Mode().Perm() != 0700 {
			return nil
		}
		return stat
	}
	registry, review := info(s.ProjectRegistryDir), info(s.WorkerReviewDir)
	return registry != nil && review != nil && !os.SameFile(registry, review)
}

func reviewKey(dir string, root [32]byte) workerReviewKey {
	return workerReviewKey{dir, hex.EncodeToString(root[:])}
}

// The host publishes usage asynchronously. Never wait for another process
// while recording it. If the marker could not be saved, keep the worker on
// hold here and try again on its next request.
func (r *router) holdRefusedWorker(u usageRecord, at, now time.Time) {
	r.mu.RLock()
	cfg := r.config
	provider := r.inventory[u.AuthID].Provider
	r.mu.RUnlock()
	root := projectRoot(u.SessionID)
	if !cfg.Enabled || cfg.WorkerReviewDir == "" || root == [32]byte{} || (provider != "" && provider != "claude") {
		return
	}
	registry := openRegistry(cfg.ProjectRegistryDir)
	if registry == nil {
		return
	}
	p, ok := readRegistration(registry, root, now)
	registry.Close()
	if !ok || p.Group == "" {
		return
	}
	key := reviewKey(cfg.WorkerReviewDir, root)
	for {
		prev, pending := r.pendingReviews.LoadOrStore(key, at)
		if !pending {
			break
		}
		if !at.After(prev.(time.Time)) {
			return
		}
		if r.pendingReviews.CompareAndSwap(key, prev, at) {
			break
		}
	}
	r.saveWorkerHold(key, at)
}

func (r *router) saveWorkerHold(key workerReviewKey, at time.Time) bool {
	dir := openRegistry(key.dir)
	if dir == nil {
		return false
	}
	defer dir.Close()
	// quota-review reviewed uses the same lock when renaming .hold.
	lock, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer lock.Close()
	if !lockReviewDirectory(lock) {
		return false
	}
	// A delayed or replayed usage event must not undo a manual review.
	info, err := dir.Lstat(key.name + ".reviewed")
	if err == nil && (!info.Mode().IsRegular() || !privateProjectFile(info) || info.Size() != 0) ||
		err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if info == nil || at.After(info.ModTime()) {
		name := key.name + ".hold"
		file, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			file.Close()
		} else {
			// Invalidate a concurrent review if this marker already existed.
			info, statErr := dir.Lstat(name)
			if !errors.Is(err, os.ErrExist) || statErr != nil || !info.Mode().IsRegular() ||
				!privateProjectFile(info) || info.Size() != 0 || dir.Chtimes(name, time.Now(), time.Now()) != nil {
				return false
			}
		}
	}
	r.pendingReviews.CompareAndDelete(key, at)
	return true
}

// Read the shared hold even if the registration has since expired. Check
// before account selection, independently of model, reserve and pacing.
func (r *router) workerHeld(q pacingRequest) bool {
	if q.SourceFormat != "claude" || q.ToFormat != "" || q.Metadata.Path != "/v1/messages" || q.Metadata.Count {
		return false
	}
	r.mu.RLock()
	cfg := r.config
	r.mu.RUnlock()
	if !cfg.Enabled || cfg.WorkerReviewDir == "" {
		return false
	}
	session, _, ok := q.claudeSession()
	if !ok || session == "" {
		return false
	}
	key := reviewKey(cfg.WorkerReviewDir, projectRoot("claude:"+session))
	if at, pending := r.pendingReviews.Load(key); pending && !r.saveWorkerHold(key, at.(time.Time)) {
		return true
	}
	dir := openRegistry(key.dir)
	if dir == nil {
		return false
	}
	defer dir.Close()
	_, err := dir.Lstat(key.name + ".hold")
	return err == nil
}

func reviewRequired() map[string]any {
	return map[string]any{
		"Terminate": true, "ClearHeaders": []string{pacingHeader},
		"StatusCode":      http.StatusBadRequest,
		"ResponseHeaders": http.Header{"Content-Type": {"application/json"}, "X-Should-Retry": {"false"}},
		"ResponseBody":    []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Worker paused for manual review after a previous Claude refusal [reasoning_extraction]. Run quota-review list."}}`),
	}
}
