package main

import (
	"crypto/sha256"
	"database/sql"
	"net/http"
	"time"
)

type pendingHint struct {
	at    time.Time
	model string
}

// Account selection has not happened. Count the HTTP request now so a
// missing terminal callback (including a reload) remains visibly unknown.
// Only a matching host outcome can reclassify the original five-minute row.
func (r *router) notePacingHintLocked(requestID, model string, now time.Time) {
	if !r.config.saveBindings() || now.Before(r.trends.resumedAt) {
		return
	}
	h := &r.trends.usage
	key := sha256.Sum256([]byte(requestID))
	if _, exists := h.hints[key]; exists {
		return
	}
	if len(h.routing)+2 > maxPendingUsage {
		h.dropped++
		return
	}
	if !modelName.MatchString(model) {
		model = otherModels
	}
	r.routeEvent(now, "claude", "", model, "", "pacing_hint", "generated")
	r.routeEvent(now, "claude", "", model, "", "request_outcome", "unknown")
	if requestID == "" || len(h.hints) >= maxPendingUsage {
		return
	}
	if h.hints == nil {
		h.hints = make(map[[32]byte]pendingHint)
	}
	h.hints[key] = pendingHint{now, model}
}

func (r *router) finishPacingHintLocked(hint pendingHint, outcome string, code int, now time.Time) {
	if !r.config.saveBindings() || hint.at.Before(r.trends.resumedAt) || now.Sub(hint.at) >= time.Hour {
		return
	}
	var result, detail string
	switch {
	case outcome == "rejected" && code == http.StatusTooManyRequests:
		result, detail = "confirmed", "pacing_429"
	case outcome == "canceled" || outcome == "cancelled":
		result, detail = "canceled", "canceled"
	default:
		return
	}
	h := &r.trends.usage
	if len(h.routing)+3 > maxPendingUsage {
		h.dropped++
		return
	}
	r.routeEvent(hint.at, "claude", "", hint.model, "", "pacing_hint", result)
	r.routeEvent(hint.at, "claude", "", hint.model, "", "request_outcome", detail)
	k := usageKey{historyBucket(hint.at), "claude", "", hint.model}
	h.routing[routingKey{k, "", "request_outcome", "unknown"}]--
}

// A negative delta means the corresponding unknown request has already
// been flushed. All three counters share the usage batch's replay guard.
func reclassifyPacingHint(tx *sql.Tx, k routingKey, n int64) error {
	const where = ` WHERE bucket=? AND provider='claude' AND account='' AND model=?
		AND previous='' AND kind='request_outcome' AND detail='unknown'`
	if _, err := tx.Exec("UPDATE routing_5m SET events=max(0,events-?)"+where, n, k.bucket, k.model); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM routing_5m"+where+" AND events=0", k.bucket, k.model)
	return err
}
