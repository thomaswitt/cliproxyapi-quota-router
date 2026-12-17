package main

import (
	"crypto/sha256"
	"database/sql"
	"strings"
	"time"
)

// These are the accounts that actually served successful requests. Native
// bindings can differ during a retry and must never be seeded from this table.
const visitSchema = `
CREATE TABLE IF NOT EXISTS usage_visits (
	session_hash BLOB PRIMARY KEY CHECK(length(session_hash)=32),
	account TEXT NOT NULL CHECK(length(account)=64 AND account NOT GLOB '*[^0-9a-f]*'),
	started_ns INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_visits_time ON usage_visits(started_ns);`

type visitSample struct {
	session   [32]byte
	at        time.Time
	completed time.Time
	child     bool
	previous  string
	context   string
}

func (u *usageRecord) visit(completed time.Time) *visitSample {
	if strings.TrimSpace(u.Model) == "" || strings.TrimSpace(u.SessionID) == "" || len(u.SessionID) > 1024 || strings.ContainsRune(u.Model, 0) {
		return nil
	}
	at := u.RequestedAt
	if at.IsZero() || at.After(completed) {
		at = completed
	}
	parent := strings.TrimSpace(u.ParentSessionID)
	return &visitSample{session: sha256.Sum256([]byte(u.Model + "\x00" + u.SessionID)), at: at,
		completed: completed, child: parent != "" && parent != strings.TrimSpace(u.SessionID)}
}

// The first callback can arrive before inventory resolves its provider.
func (v *visitSample) key(provider string) [32]byte {
	return sha256.Sum256([]byte("usage:v1\x00" + provider + "\x00" + string(v.session[:])))
}

func (u *usageRecord) historicalEvent(completed, resumed time.Time) usageEvent {
	e := u.event()
	if !u.Failed {
		if v := u.visit(completed); v != nil && !v.at.Before(resumed) {
			e.Visit = v
		}
	}
	return e
}

// Report evidence about the previous serving account, not a binding change.
// A failure on another trace or data arriving after selection proves nothing.
func (r *router) switchContext(last sessionVisit, trace string, at time.Time) string {
	sameRetry := trace != "" && len(trace) <= 64 && last.failedTrace == sha256.Sum256([]byte(trace)) &&
		!last.failedAt.After(at) && at.Sub(last.failedAt) <= time.Minute
	if sameRetry {
		switch {
		case last.status == 401 || last.status == 403:
			return "previous_auth_failure"
		case last.status >= 500 && last.status < 600:
			return "previous_upstream_error"
		}
	}
	o := r.readings[last.account]
	if w := o.Current; w != nil && !w.At.IsZero() && !w.At.After(at) && w.Reset.After(at) && w.Used >= 100 {
		return "previous_weekly_exhausted"
	}
	if h := o.FiveHour; h != nil && !h.At.IsZero() && !h.At.After(at) && h.Reset.After(at) && (h.Rejected || h.Used != nil && *h.Used >= 100) {
		return "previous_five_hour_exhausted"
	}
	if gate, _ := decision(r.config.Accounts[last.account], o.Current, at); gate == "limit" {
		return "previous_reserve"
	}
	if sameRetry && last.status == 429 {
		return "previous_rate_limit"
	}
	return "unknown"
}

// Recompute against committed visits after deduplication, including the first
// request after a reload. The same transaction records its aggregate counters.
func writeVisit(tx *sql.Tx, k usageKey, e *usageEvent, now time.Time) error {
	v := e.Visit
	if v == nil {
		return nil
	}
	t := &e.Totals
	t.Tracked, t.Continuations, t.Switches, t.SwitchCacheCreation = 0, 0, 0, 0
	if v.at.After(now) || now.Sub(v.at) >= time.Hour {
		return nil
	}
	key := v.key(k.provider)
	var previous, ttl string
	var started, finished int64
	err := tx.QueryRow("SELECT account, started_ns, completed_ns, cache_ttl FROM usage_visits WHERE session_hash=?", key[:]).
		Scan(&previous, &started, &finished, &ttl)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil {
		if started >= v.at.UnixNano() {
			return nil
		}
		if started > v.at.Add(-time.Hour).UnixNano() {
			t.Continuations = 1
			e.visitGap = time.Duration(v.at.UnixNano() - started)
			if previous != k.account {
				t.Switches = 1
				t.SwitchCacheCreation = max(t.CacheCreation, t.ExtraWrite)
				e.PreviousAccount, e.SwitchReason = previous, "unknown"
				if v.previous == previous {
					e.SwitchReason = v.context
				}
			}
			e.cacheContext = cacheEvidence(e, ttl, finished)
		}
	}
	t.Tracked = 1
	_, err = tx.Exec("INSERT OR REPLACE INTO usage_visits(session_hash, account, started_ns, completed_ns, cache_ttl) VALUES(?,?,?,?,?)",
		key[:], k.account, v.at.UnixNano(), v.completed.UnixNano(), cacheLifetime(*t))
	return err
}
