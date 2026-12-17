package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const reserveHeader = "X-Override-Reserve"

// An opt-in applies to one attempt. Zero means no exception. The configured
// minimum always wins over a smaller percentage requested by the caller.
func reserveRequest(headers http.Header) (int, bool) {
	var seen bool
	var value string
	for k, values := range headers {
		if !strings.EqualFold(k, reserveHeader) {
			continue
		}
		if seen || len(values) != 1 {
			return 0, true
		}
		seen, value = true, strings.TrimSpace(values[0])
	}
	if strings.EqualFold(value, "true") {
		return 1, true
	}
	if v, ok := strings.CutSuffix(value, "%"); ok {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 100 && strconv.Itoa(n) == v {
			return n, true
		}
	}
	return 0, seen
}

func invalidReserveClient(name, scope string) bool {
	b, err := hex.DecodeString(scope)
	return len(name) > 64 || name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\r\n\x00") ||
		err != nil || len(b) != sha256.Size || scope != strings.ToLower(scope)
}

func (r *router) reserveNames() []string {
	names := make([]string, 0, len(r.config.ReserveClients))
	for name := range r.config.ReserveClients {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// The reset pins a grant to one weekly window, even if a provider moves it.
type reserveAccess struct {
	Client string    `json:"client" yaml:"client"`
	Keep   int       `json:"keep" yaml:"keep"`
	Until  time.Time `json:"until" yaml:"until"`
	Reset  time.Time `json:"reset" yaml:"reset"`
}

type reserveGrant struct {
	reserveAccess
	Mode       string `json:"mode"`
	Claimed    bool   `json:"claimed"`
	Admissions uint64 `json:"admissions"`
	session    [32]byte
}

func validFloor(p rule, keep int) bool {
	return p.Limit != nil && *p.Limit > 0 && keep >= 1 && float64(keep) < 100-*p.Limit
}

// Dashboard grants live only in this process. A change to the client or the
// account policy must not transfer a grant to a different caller.
func (r *router) reconfigureGrants(next settings) {
	prev := r.config
	now := time.Now()
	if r.grants == nil {
		r.grants = make(map[string]*reserveGrant)
	}
	for id, g := range r.grants {
		a, b := prev.Accounts[id], next.Accounts[id]
		if !next.Enabled || !validFloor(b, g.Keep) || a.Limit == nil || *a.Limit != *b.Limit ||
			prev.ReserveClients[g.Client] != next.ReserveClients[g.Client] || (b.Until != nil && b.Until.After(now)) ||
			(g.Mode == "until" && (b.Access == nil || *b.Access != g.reserveAccess)) {
			delete(r.grants, id)
		}
	}
	if !next.Enabled {
		return
	}
	for id, p := range next.Accounts {
		if v := p.Access; v != nil && (p.Until == nil || !p.Until.After(now)) && validFloor(p, v.Keep) && next.ReserveClients[v.Client] != "" &&
			!v.Until.After(v.Reset) && v.Until.After(now) {
			if g := r.grants[id]; g == nil || g.Mode != "until" || g.reserveAccess != *v {
				r.grants[id] = &reserveGrant{reserveAccess: *v, Mode: "until"}
			}
		}
	}
}

func (r *router) reserveGrant(id string, now time.Time) *reserveGrant {
	g := r.grants[id]
	if g == nil || !now.Before(g.Until) || !now.Before(g.Reset) {
		return nil
	}
	if s := r.readings[id].Current; s != nil && !sameWindow(g.Reset, s.Reset, now) {
		return nil
	}
	return g
}

func (r *router) changeReserveAccess(body []byte, now time.Time) error {
	var q struct {
		ID     string `json:"account_id"`
		Client string `json:"client"`
		Mode   string `json:"mode"`
		Keep   int    `json:"keep"`
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || q.ID == "" {
		return errors.New("Invalid reserve access request")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.config.Accounts[q.ID]
	if p.Access != nil && p.Access.Until.After(now) {
		return errors.New("Remove the configured reserve grant first")
	}
	if q.Mode == "revoke" {
		delete(r.grants, q.ID)
		r.notifyQuotaWaiters()
		return nil
	}
	a, ok := r.inventory[q.ID]
	if !ok || !r.config.Enabled || !r.inventoryReady || a.Disabled || r.config.ReserveClients[q.Client] == "" || !validFloor(p, q.Keep) {
		return errors.New("Choose an enabled account, an authorized client and a smaller reserve of at least 1%")
	}
	s := r.readings[q.ID].Current
	if !s.fresh(now) || s.At.After(now) || s.Used >= 100-float64(q.Keep) {
		return errors.New("Refresh quota and check the remaining reserve")
	}
	if _, override := decision(p, s, now); override || r.reserveGrant(q.ID, now) != nil {
		return errors.New("Revoke existing access first")
	}
	until := s.Reset
	switch q.Mode {
	case "15m", "session":
		if t := now.Add(15 * time.Minute); t.Before(until) {
			until = t
		}
	case "week":
	default:
		return errors.New("Choose 15m, session or week")
	}
	if r.grants == nil {
		r.grants = make(map[string]*reserveGrant)
	}
	r.grants[q.ID] = &reserveGrant{Mode: q.Mode, reserveAccess: reserveAccess{Client: q.Client, Keep: q.Keep, Until: until.UTC(), Reset: s.Reset.UTC()}}
	return nil
}

// Called under r.mu both before and after a wait. Only the final admission
// consumes a session claim. Never change the ordinary gate or pool forecast.
func (r *router) admission(id string, m bindingMetadata, now time.Time) (string, bool, *reserveGrant) {
	p, o := r.config.Accounts[id], r.readings[id]
	s := o.Current
	gate, override := decision(p, s, now)
	if gate != "limit" || override || m.reserveKeep == 0 || m.Scope == "" || !r.config.Enabled || !r.inventoryReady {
		return gate, override, nil
	}
	g := r.reserveGrant(id, now)
	a, ok := r.inventory[id]
	candidate := row{account: a, observation: o}
	if g == nil || !ok || !validFloor(p, g.Keep) || r.config.ReserveClients[g.Client] != m.Scope ||
		s == nil || s.Used >= 100-float64(max(g.Keep, m.reserveKeep)) || !candidate.canStart(now) {
		return gate, override, nil
	}
	if g.Mode == "session" && (m.Count || strings.TrimSpace(m.Session) == "" || len(m.Session) > 1024 ||
		(g.Claimed && g.session != sha256.Sum256([]byte(m.Session)))) {
		return gate, override, nil
	}
	if !s.fresh(now) {
		// Share the existing bounded refresh path. Respect failed checks and
		// provider backoff rather than probing on every marked retry.
		if r.config.AutoRefresh && !o.Refreshing && !o.LastCheckError.After(s.At) && !o.RefreshAfter.After(now) && o.NextAutoRefresh.After(now) {
			o.NextAutoRefresh = now
			r.readings[id] = o
		}
		return "unknown", false, nil
	}
	return "", false, g
}

func (g *reserveGrant) record(m bindingMetadata, now time.Time) {
	g.Admissions++
	if g.Mode == "session" {
		g.Claimed = true
		g.session = sha256.Sum256([]byte(m.Session))
		g.Until = now.UTC().Add(time.Hour)
		if g.Reset.Before(g.Until) {
			g.Until = g.Reset
		}
	}
}
