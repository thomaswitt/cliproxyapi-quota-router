package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"time"
)

const cacheResumeSchema = `
CREATE TABLE IF NOT EXISTS cache_resumptions_5m (
	bucket INTEGER NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL, model TEXT NOT NULL,
	gap TEXT NOT NULL, account_change TEXT NOT NULL, previous_ttl TEXT NOT NULL,
	requests INTEGER NOT NULL, large INTEGER NOT NULL, read_tokens INTEGER NOT NULL, written_tokens INTEGER NOT NULL,
	PRIMARY KEY(bucket,provider,account,model,gap,account_change,previous_ttl)
) WITHOUT ROWID;`

// Include a six-hour watchdog wait plus time spent on the preceding turn.
const resumeHorizon = 7 * time.Hour
const maxResumeSessions = 4096

// UsageRecord has no caller scope. Discard its client identifier at decode
// time, keeping a process-local pseudonym only for the in-memory comparison.
type pacingCaller [sha256.Size]byte

var pacingSecret = func() [32]byte {
	var key [32]byte
	rand.Read(key[:])
	return key
}()

func (c *pacingCaller) UnmarshalJSON(data []byte) error {
	*c = pacingCaller{}
	var id string
	if json.Unmarshal(data, &id) == nil && strings.TrimSpace(id) != "" {
		mac := hmac.New(sha256.New, pacingSecret[:])
		mac.Write([]byte(id))
		mac.Sum(c[:0])
	}
	return nil
}

type resumeSample struct {
	key        [32]byte
	start, end time.Time
}

func (u *usageRecord) resumeSample() resumeSample {
	if !u.Generate || u.Failed || u.APIKey == (pacingCaller{}) || u.RequestID == "" ||
		u.RequestedAt.IsZero() || u.Latency < 0 || !modelName.MatchString(u.Model) ||
		!modelName.MatchString(u.historyModel()) || strings.TrimSpace(u.SessionID) == "" ||
		len(u.SessionID) > 1024 || strings.ContainsRune(u.AccessProvider, 0) {
		return resumeSample{}
	}
	mac := hmac.New(sha256.New, u.APIKey[:])
	mac.Write([]byte(u.AccessProvider + "\x00" + u.Model + "\x00" + u.historyModel() + "\x00" + u.SessionID))
	s := resumeSample{start: u.RequestedAt, end: u.RequestedAt.Add(u.Latency)}
	mac.Sum(s.key[:0])
	return s
}

type resumePoint struct {
	start, end   time.Time
	account, ttl string
}

type resumeCohort struct {
	Gap           string `json:"gap"`
	AccountChange string `json:"account_change"`
	PreviousTTL   string `json:"previous_ttl"`
}

type cacheResumeRow struct {
	resumeCohort
	Requests int64 `json:"requests"`
	Large    int64 `json:"large"`
	Read     int64 `json:"read_tokens"`
	Written  int64 `json:"written_tokens"`
}

// The SQLite writer owns this map. Unlike usage_visits it never reaches
// disk or influences binding TTLs. A paused or restarted writer starts cold.
type resumeCache struct {
	run    [16]byte
	visits map[[32]byte]resumePoint
}

func (c *resumeCache) prune(now time.Time) {
	for key, prev := range c.visits {
		if now.Sub(prev.start) >= resumeHorizon {
			delete(c.visits, key)
		}
	}
}

func (c *resumeCache) compare(s resumeSample, account, ttl string, resumed, now time.Time) resumeCohort {
	unknown := resumeCohort{"unknown", "unknown", "unknown"}
	if s.key == [32]byte{} || s.start.Before(resumed) || s.end.After(now) {
		return unknown
	}
	prev, ok := c.visits[s.key]
	if ok && !s.start.After(prev.start) {
		// A late completion cannot replace a more recent start. Do not
		// infer which of two overlapping streams populated the cache.
		delete(c.visits, s.key)
		return unknown
	}
	if c.visits == nil {
		c.visits = make(map[[32]byte]resumePoint)
	}
	if ok || len(c.visits) < maxResumeSessions {
		c.visits[s.key] = resumePoint{s.start, s.end, account, ttl}
	}
	gap := s.start.Sub(prev.start)
	if !ok || s.start.Before(prev.end) || gap >= resumeHorizon {
		return unknown
	}
	row := resumeCohort{AccountChange: "same", PreviousTTL: prev.ttl}
	if prev.account != account {
		row.AccountChange = "switched"
	}
	switch {
	case gap < 5*time.Minute:
		row.Gap = "under_5m"
	case gap < time.Hour:
		row.Gap = "5m_to_1h"
	case gap < 150*time.Minute:
		row.Gap = "1h_to_150m"
	case gap < 3*time.Hour:
		row.Gap = "150m_to_3h"
	case gap < 5*time.Hour:
		row.Gap = "3h_to_5h"
	default:
		row.Gap = "5h_to_7h"
	}
	return row
}

func (g *usageGroup) recordResume(cache *resumeCache, k usageKey, e usageEvent, resumed, now time.Time) {
	t := e.Totals
	if t.Success == 0 {
		return
	}
	group := cache.compare(e.resume, k.account, cacheLifetime(t), resumed, now)
	written := max(t.CacheCreation, t.ExtraWrite)
	if max(t.Input, t.CacheRead, written) == 0 || t.Cached > 0 && t.CacheRead == 0 && written == 0 {
		return
	}
	if g.resumes == nil {
		g.resumes = make(map[resumeCohort]*cacheResumeRow)
	}
	row := g.resumes[group]
	if row == nil {
		row = &cacheResumeRow{resumeCohort: group}
		g.resumes[group] = row
	}
	row.Requests++
	if written > 0 && written-t.Input >= t.CacheRead {
		row.Large++
	}
	row.Read += min(t.CacheRead, math.MaxInt64-row.Read)
	row.Written += min(written, math.MaxInt64-row.Written)
}

func (g *usageGroup) saveResumes(tx *sql.Tx, k usageKey) error {
	for _, row := range g.resumes {
		if _, err := tx.Exec(`INSERT INTO cache_resumptions_5m
			(bucket,provider,account,model,gap,account_change,previous_ttl,requests,large,read_tokens,written_tokens)
			VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET
			requests=requests+excluded.requests,large=large+excluded.large,
			read_tokens=read_tokens+min(excluded.read_tokens,9223372036854775807-read_tokens),
			written_tokens=written_tokens+min(excluded.written_tokens,9223372036854775807-written_tokens)`,
			k.bucket, k.provider, k.account, k.model, row.Gap, row.AccountChange, row.PreviousTTL, row.Requests, row.Large, row.Read, row.Written); err != nil {
			return err
		}
	}
	return nil
}

func (s *statisticsReport) readCacheResumptions(ctx context.Context, tx *sql.Tx, edges []int64, filter string, args []any) error {
	var tracking bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='cache_resumptions_5m')").Scan(&tracking); err != nil || !tracking {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT gap,account_change,previous_ttl,sum(requests),sum(large),sum(read_tokens),sum(written_tokens)
		FROM cache_resumptions_5m WHERE bucket>=? AND bucket<?`+filter+`
		GROUP BY gap,account_change,previous_ttl ORDER BY gap,account_change,previous_ttl`,
		append([]any{edges[0] / 300, edges[len(edges)-1] / 300}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	s.CacheResumptions = []cacheResumeRow{}
	for rows.Next() {
		var row cacheResumeRow
		if err := rows.Scan(&row.Gap, &row.AccountChange, &row.PreviousTTL, &row.Requests, &row.Large, &row.Read, &row.Written); err != nil {
			return err
		}
		s.CacheResumptions = append(s.CacheResumptions, row)
	}
	return rows.Err()
}
