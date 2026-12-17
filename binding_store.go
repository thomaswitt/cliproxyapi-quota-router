package main

import (
	"database/sql"
	"encoding/json"
	"maps"
	"strings"
	"time"
)

const (
	bindingTTL         = time.Hour
	maxSessionBindings = 4096
	bindingSchema      = `
CREATE TABLE IF NOT EXISTS session_bindings (
	session_hash BLOB PRIMARY KEY CHECK(typeof(session_hash)='blob' AND length(session_hash)=32),
	account TEXT NOT NULL CHECK(account='' OR (length(account)=64 AND account NOT GLOB '*[^0-9a-f]*')),
	observed_ns INTEGER NOT NULL,
	restored_ns INTEGER,
	native TEXT
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS session_bindings_time ON session_bindings(observed_ns);`
)

// An empty account invalidates an earlier binding. Keep that timestamp until
// expiry so a delayed observation cannot bring the old account back.
type bindingPoint struct {
	Key             [32]byte
	Account         string
	At              time.Time
	Restored        bool
	Native          *nativeDetails
	restoreProvider string // In memory only, independent of later inventory changes.
	// Preserve the original restore time across coalesced warm requests.
	restoredNS int64
	rebound    bool
}

func (p bindingPoint) restorationTime() int64 {
	if p.Account == "" {
		return 0
	}
	if p.Restored {
		return p.At.UnixNano()
	}
	return p.restoredNS
}

func (p bindingPoint) valid(now time.Time) bool {
	if p.Key == [32]byte{} || p.At.After(now) || now.Sub(p.At) >= bindingTTL {
		return false
	}
	return p.Account == "" || len(p.Account) == 64 && strings.Trim(p.Account, "0123456789abcdef") == ""
}

type bindingHistory struct {
	pending map[[32]byte]bindingPoint
}

// Called under r.mu. Equal timestamps favor invalidation at both layers.
func (h *bindingHistory) put(p bindingPoint) {
	if !p.valid(time.Now()) {
		return
	}
	if old, ok := h.pending[p.Key]; ok {
		if p.At.Before(old.At) || p.At.Equal(old.At) && p.Account != "" {
			return
		}
		if old.Native != nil && p.Native != nil {
			maps.Copy(p.Native.Sessions, old.Native.Sessions)
		}
		if old.Account != p.Account {
			p.rebound = true
		} else if !p.rebound {
			p.rebound = old.rebound
			p.restoredNS = max(p.restoredNS, old.restorationTime())
		}
	} else if len(h.pending) >= maxSessionBindings {
		return
	}
	if h.pending == nil {
		h.pending = make(map[[32]byte]bindingPoint)
	}
	h.pending[p.Key] = p
}

func (s *historyStore) saveBindings(points map[[32]byte]bindingPoint, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM session_bindings WHERE observed_ns <= ?", now.Add(-bindingTTL).UnixNano()); err != nil {
		return err
	}
	if len(points) > 0 {
		// JSON merge patch keeps verified aliases from earlier flushes. A
		// tombstone clears all release metadata along with the assignment.
		insert, err := tx.Prepare(`INSERT INTO session_bindings(session_hash, account, observed_ns, restored_ns,native)
			VALUES(?,?,?,NULLIF(?,0),?)
			ON CONFLICT(session_hash) DO UPDATE SET account=excluded.account, observed_ns=excluded.observed_ns,
				native=CASE WHEN excluded.native IS NOT NULL THEN json_patch(coalesce(native,'{}'),excluded.native) END,
				restored_ns=CASE WHEN account=excluded.account AND excluded.account<>'' AND NOT ?
					THEN coalesce(excluded.restored_ns, restored_ns) ELSE excluded.restored_ns END
			WHERE excluded.observed_ns > observed_ns OR (excluded.observed_ns = observed_ns AND excluded.account = '')`)
		if err != nil {
			return err
		}
		defer insert.Close()
		for _, p := range points {
			if p.valid(now) {
				var details any
				if p.Native != nil {
					data, err := json.Marshal(p.Native)
					if err != nil {
						return err
					}
					details = string(data)
				}
				if _, err := insert.Exec(p.Key[:], p.Account, p.At.UnixNano(), p.restorationTime(), details, p.rebound); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

func (r *router) flushBindings(store *historyStore, prune bool) error {
	r.bindingIO.Lock()
	defer r.bindingIO.Unlock()
	return r.flushBindingBatch(store, prune)
}

func (r *router) flushBindingBatch(store *historyStore, prune bool) error {
	r.mu.Lock()
	if !r.config.HistoryEnabled {
		r.mu.Unlock()
		return nil
	}
	batch := r.trends.bindings.pending
	r.trends.bindings.pending = nil
	r.mu.Unlock()
	if len(batch) == 0 && !prune {
		return nil
	}
	if err := store.saveBindings(batch, time.Now()); err != nil {
		r.mu.Lock()
		if r.config.HistoryEnabled {
			for _, p := range batch {
				r.trends.bindings.put(p)
			}
		}
		r.mu.Unlock()
		return err
	}
	return nil
}

// Registration may precede the writer's first migration. A missing database
// or an older schema simply means there is no session state to restore.
func loadSessionBindings(path string, now time.Time) ([]bindingPoint, error) {
	db, err := historyDatabase(path, true)
	if err != nil || db == nil {
		return nil, err
	}
	defer db.Close()
	return readSessionBindings(db, now, maxSessionBindings)
}

func readSessionBindings(db *sql.DB, now time.Time, limit int) ([]bindingPoint, error) {
	var exists, native bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='session_bindings'),
		EXISTS(SELECT 1 FROM pragma_table_info('session_bindings') WHERE name='native')`).Scan(&exists, &native); err != nil || !exists {
		return nil, err
	}
	column := "NULL"
	if native {
		column = "native"
	}
	rows, err := db.Query(`SELECT session_hash, account, observed_ns, `+column+` FROM session_bindings
		WHERE observed_ns > ? AND observed_ns <= ? AND account <> ''
			AND typeof(observed_ns)='integer' AND typeof(session_hash)='blob' AND length(session_hash)=32
			AND typeof(account)='text' AND length(account)=64
		ORDER BY observed_ns DESC LIMIT ?`, now.Add(-bindingTTL).UnixNano(), now.UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var points []bindingPoint
	for rows.Next() {
		var key []byte
		var p bindingPoint
		var ns int64
		var details []byte
		if err := rows.Scan(&key, &p.Account, &ns, &details); err != nil {
			return nil, err
		}
		if details != nil && (json.Unmarshal(details, &p.Native) != nil || p.Native == nil || p.Native.ExpiresNS <= now.UnixNano()) {
			continue
		}
		copy(p.Key[:], key)
		p.At = time.Unix(0, ns).UTC()
		if p.valid(now) {
			points = append(points, p)
		}
	}
	return points, rows.Err()
}
