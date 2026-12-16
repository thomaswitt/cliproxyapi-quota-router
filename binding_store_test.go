package main

import (
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestSessionBindingsRestoreTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := historyDatabase(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE session_bindings(session_hash BLOB PRIMARY KEY,account TEXT NOT NULL,observed_ns INTEGER NOT NULL) WITHOUT ROWID"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	at := now.Add(-time.Minute)
	a := bindingPoint{Key: sha256.Sum256([]byte("session")), Account: accountKey(account{Provider: "claude", ID: "first"}), At: at}
	if _, err := db.Exec("INSERT INTO session_bindings VALUES (?,?,?)", a.Key[:], a.Account, at.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if got, err := loadSessionBindings(path, now); err != nil || !slices.Equal(got, []bindingPoint{a}) {
		t.Fatal("legacy bindings must be readable before migration", got, err)
	}
	s := testHistoryStore(t, path)
	h := bindingHistory{}
	check := func(want int64) {
		t.Helper()
		if err := s.saveBindings(h.pending, now); err != nil {
			t.Fatal(err)
		}
		h.pending = nil
		var got sql.NullInt64
		if err := db.QueryRow("SELECT restored_ns FROM session_bindings WHERE session_hash=?", a.Key[:]).Scan(&got); err != nil || got.Valid != (want != 0) || got.Int64 != want {
			t.Fatalf("restored_ns = %v, %v, want %d", got, err, want)
		}
	}
	check(0)
	add := func(offset time.Duration, account string, restored bool) int64 {
		p := bindingPoint{Key: a.Key, Account: account, At: at.Add(offset * time.Second), Restored: restored}
		h.put(p)
		return p.At.UnixNano()
	}
	first := add(1, a.Account, true)
	add(2, a.Account, false)
	check(first)
	add(3, a.Account, false)
	check(first)
	add(4, "", true)
	check(0)
	second := add(5, a.Account, true)
	check(second)
	other := accountKey(account{Provider: "claude", ID: "other"})
	add(6, other, false)
	add(7, a.Account, false)
	check(0) // Coalescing across a switch must clear the earlier restore.
	check(add(8, a.Account, true))
	add(9, other, false)
	check(0)
}

func TestSessionBindingsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	now := time.Now().UTC()
	check := func(at time.Time, want ...bindingPoint) {
		t.Helper()
		if got, err := loadSessionBindings(path, at); err != nil || !slices.Equal(got, want) {
			t.Fatalf("loaded %v, %v, want %v", got, err, want)
		}
	}
	check(now)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only startup created a database: %v", err)
	}
	if err := createHistoryFile(path); err != nil {
		t.Fatal(err)
	}
	check(now) // An existing file without the new table.
	s := testHistoryStore(t, path)
	a := bindingPoint{Key: sha256.Sum256([]byte("session")), Account: accountKey(account{Provider: "claude", ID: "first"}), At: now.Add(-time.Minute)}
	b := bindingPoint{Key: a.Key, Account: accountKey(account{Provider: "claude", ID: "second"}), At: now}
	save := func(p bindingPoint) {
		t.Helper()
		if err := s.saveBindings(map[[32]byte]bindingPoint{p.Key: p}, now); err != nil {
			t.Fatal(err)
		}
	}
	save(a)
	check(a.At, a)
	save(b)
	save(a)
	check(now, b)
	check(a.At) // The stored observation is in the future.
	check(now.Add(time.Hour))
	save(bindingPoint{Key: a.Key, Account: "", At: now})
	save(b) // Equal timestamp cannot undo a tombstone.
	save(a)
	check(now)
	if err := s.saveBindings(nil, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM session_bindings").Scan(&n); err != nil || n != 0 {
		t.Fatal("expired tombstone retained", n, err)
	}
}

func TestSessionBindingsRetryAndCoalescing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	s := testHistoryStore(t, path)
	r := newRouter()
	r.config = settings{Enabled: true, HistoryEnabled: true, HistoryPath: path}
	h := &r.trends.bindings
	now := time.Now().UTC()
	p := bindingPoint{Key: sha256.Sum256([]byte("session")), Account: accountKey(account{Provider: "claude", ID: "first"}), At: now.Add(-time.Minute)}
	h.put(p)
	h.put(bindingPoint{Key: p.Key, Account: "", At: p.At.Add(-time.Second)})
	h.put(bindingPoint{Key: p.Key, Account: "", At: now.Add(time.Hour)})
	h.put(bindingPoint{Key: p.Key, Account: "cleartext", At: now})
	h.put(bindingPoint{Key: [32]byte{1}, Account: p.Account, At: now.Add(-time.Hour)})
	h.put(bindingPoint{Key: [32]byte{}, Account: p.Account, At: now})
	if len(h.pending) != 1 || h.pending[p.Key] != p {
		t.Fatal("invalid or older update replaced a valid observation")
	}
	if _, err := s.db.Exec("DROP TABLE session_bindings"); err != nil {
		t.Fatal(err)
	}
	if err := r.flushBindings(s, false); err == nil || h.pending[p.Key] != p {
		t.Fatal("failed transaction lost its pending observation", err)
	}
	if err := initHistorySchema(s.db); err != nil {
		t.Fatal(err)
	}
	if err := r.flushBindings(s, false); err != nil || len(h.pending) != 0 {
		t.Fatal("failed to retry pending observation", err)
	}
	if got, err := loadSessionBindings(path, now); err != nil || !slices.Equal(got, []bindingPoint{p}) {
		t.Fatal("retry did not persist the last valid binding", got, err)
	}
	h.put(p)
	h.put(bindingPoint{Key: p.Key, Account: "", At: p.At})
	h.put(p)
	if h.pending[p.Key].Account != "" {
		t.Fatal("in-memory tombstone lost a timestamp tie")
	}
}

func TestSessionBindingsWriterLifecycle(t *testing.T) {
	r := newRouter()
	defer r.stop()
	path := filepath.Join(t.TempDir(), "history.db")
	cfg := settings{Enabled: true, HistoryPath: path}
	r.applySettings(cfg)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("disabled history accessed the database", err)
	}
	cfg.HistoryEnabled = true
	r.applySettings(cfg)
	put := func(name string) bindingPoint {
		t.Helper()
		p := bindingPoint{Key: sha256.Sum256([]byte(name)), Account: accountKey(account{Provider: "claude", ID: "first"}), At: time.Now().UTC()}
		r.mu.Lock()
		r.trends.bindings.put(p)
		r.mu.Unlock()
		return p
	}
	first := put("first")
	cfg.HistoryPath = filepath.Join(t.TempDir(), "other.db")
	r.applySettings(cfg)
	second := put("second")
	r.stop()
	for file, want := range map[string]bindingPoint{path: first, cfg.HistoryPath: second} {
		if got, err := loadSessionBindings(file, time.Now()); err != nil || !slices.Equal(got, []bindingPoint{want}) {
			t.Fatalf("wrong bindings after path switch or shutdown: got %v, %v, want %v", got, err, want)
		}
	}
	put("paused")
	cfg.HistoryEnabled = false
	r.applySettings(cfg)
	if len(r.trends.bindings.pending) != 0 {
		t.Fatal("history pause retained pending writes")
	}
}
