package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type projectRegistration struct {
	Version int    `json:"version"`
	ID      string `json:"project"`
	Name    string `json:"name"`
	Owner   string `json:"owner"`
	Group   string `json:"group"`
	Issue   int64  `json:"issue"`
	Parent  int64  `json:"parent"`
}

var (
	projectSession = regexp.MustCompile(`^claude:([0-9A-Fa-f]{8}-(?:[0-9A-Fa-f]{4}-){3}[0-9A-Fa-f]{12})(?::agent:[a-zA-Z0-9._-]+)*$`)
	projectID      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	githubPart     = regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]{0,99}$`)
)

// A local checkout or a different Git host can have the same owner and name.
// Only link a repository when its identity matches the helper's GitHub origin.
func projectGitHubRepo(id, owner, name string) string {
	if !githubPart.MatchString(owner) || !githubPart.MatchString(name) {
		return ""
	}
	repo := owner + "/" + name
	digest := sha256.Sum256([]byte("quota-repository:v1\x00github.com/" + repo))
	if id != hex.EncodeToString(digest[:]) {
		return ""
	}
	return repo
}

func (s settings) projectsEnabled() bool {
	return s.Enabled && s.HistoryEnabled && s.ProjectRegistryDir != ""
}

// Only the session's own root is authoritative. A parent link can be a fork
// in another repository. Never persist this digest in the history database.
func projectRoot(session string) [32]byte {
	if len(session) <= 1024 {
		if match := projectSession.FindStringSubmatch(session); match != nil && match[1] != "00000000-0000-0000-0000-000000000000" {
			return sha256.Sum256([]byte("quota-project:v1\x00" + strings.ToLower(match[1])))
		}
	}
	return [32]byte{}
}

func projectLabelValid(s string) bool {
	return len(s) <= 128 && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "/\\:@") &&
		strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func (p projectRegistration) valid() bool {
	if p.Version != 1 || !projectID.MatchString(p.ID) || !projectLabelValid(p.Name) ||
		(p.Owner != "" && !projectLabelValid(p.Owner)) || p.Issue < 0 || p.Parent < 0 ||
		max(p.Issue, p.Parent) > 1<<53-1 || p.Parent != 0 && (p.Issue == 0 || p.Issue == p.Parent) {
		return false
	}
	switch p.Group {
	case "", "epic", "bug", "issue", "backlog", "micro":
		return true
	}
	return false
}

func openRegistry(dir string) *os.Root {
	if !filepath.IsAbs(dir) {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateProjectFile(info) {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil
	}
	return root
}

const maxRegistrationBytes = 2048

func readRegistration(dir *os.Root, digest [32]byte, now time.Time) (projectRegistration, bool) {
	var zero projectRegistration
	if digest == [32]byte{} {
		return zero, true
	}
	name := hex.EncodeToString(digest[:]) + ".json"
	info, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return zero, true
	}
	if err != nil || !info.Mode().IsRegular() || !privateProjectFile(info) || info.Size() > maxRegistrationBytes || now.Sub(info.ModTime()) > storeRetention {
		return zero, false
	}
	file, err := dir.Open(name)
	if err != nil {
		return zero, false
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return zero, false
	}
	var p projectRegistration
	raw, err := io.ReadAll(io.LimitReader(file, maxRegistrationBytes+1))
	if err != nil || len(raw) > maxRegistrationBytes || json.Unmarshal(raw, &p) != nil || !p.valid() {
		return zero, false
	}
	return p, true
}

// Resolve once, outside the router mutex and the SQLite transaction. A retry
// of this batch must retain the original mapping, even if a hook ran again.
func (b *usageBatch) resolveProjects(path string, now time.Time) {
	if b.projectsResolved {
		return
	}
	b.projectsResolved = true
	b.projectDir = path
	if path == "" || len(b.deltas) == 0 && len(b.retries) == 0 {
		return
	}
	root := openRegistry(path)
	if root == nil {
		return
	}
	defer root.Close()
	b.projects = make(map[[32]byte]projectRegistration)
	resolve := func(hash [32]byte) {
		if _, ok := b.projects[hash]; ok {
			return
		}
		p, valid := readRegistration(root, hash, now)
		if valid && p.ID == "" {
			p.ID = "unassigned"
		}
		b.projects[hash] = p
	}
	for _, d := range b.deltas {
		if d.key.provider == "claude" && d.event.projectDir == path {
			resolve(d.event.projectRoot)
		}
	}
	for _, event := range b.retries {
		if event.kind == "worker" {
			resolve(event.root)
		}
	}
}
