package main

import (
	"embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	_ "time/tzdata"
)

//go:embed web/*
var assets embed.FS

const resource = "/v0/resource/plugins/" + pluginID
const management = "/plugins/" + pluginID

func managementRegistration() any {
	return map[string]any{
		"Resources": []map[string]string{
			{"Path": "/overview", "Menu": "Weekly quotas", "Description": "Connections, activity and weekly limits"},
			{"Path": "/dashboard.js"}, {"Path": "/dashboard.css"},
			{"Path": "/statistics.js"}, {"Path": "/statistics.css"}, {"Path": "/pricing.js"},
		},
		"Routes": []map[string]string{
			{"Method": "GET", "Path": management + "/status"},
			{"Method": "POST", "Path": management + "/statistics"},
			{"Method": "POST", "Path": management + "/refresh"},
			{"Method": "POST", "Path": management + "/reserve-access"},
			{"Method": "POST", "Path": management + "/reserve-preview"},
		},
	}
}
func webResponse(code int, contentType string, body []byte) any {
	headers := http.Header{
		"Content-Type":            {contentType},
		"Cache-Control":           {"no-store"},
		"Referrer-Policy":         {"no-referrer"},
		"X-Content-Type-Options":  {"nosniff"},
		"Content-Security-Policy": {"default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; form-action 'none'; frame-ancestors 'self'; base-uri 'none'"},
	}
	return map[string]any{"StatusCode": code, "Body": body, "Headers": headers}
}
func (r *router) management(raw []byte) (any, error) {
	var q struct {
		Path, Method string
		Body         []byte
		Query        url.Values
	}
	if err := decode(raw, &q); err != nil {
		return nil, err
	}
	if q.Method == "GET" {
		files := map[string][2]string{
			resource + "/overview":       {"web/index.html", "text/html; charset=utf-8"},
			resource + "/dashboard.css":  {"web/dashboard.css", "text/css"},
			resource + "/dashboard.js":   {"web/dashboard.js", "text/javascript"},
			resource + "/statistics.js":  {"web/statistics.js", "text/javascript"},
			resource + "/statistics.css": {"web/statistics.css", "text/css"},
			resource + "/pricing.js":     {"web/pricing.js", "text/javascript"},
		}
		if asset, ok := files[q.Path]; ok {
			b, err := assets.ReadFile(asset[0])
			return webResponse(200, asset[1], b), err
		}
		if q.Path == "/v0/management"+management+"/status" {
			// Only Statistics requests the extra scenario. An unrecognized
			// browser time zone leaves the ordinary forecast available.
			var workweek *time.Location
			if zone := q.Query.Get("workweek"); zone != "" && zone != "Local" && len(zone) <= 80 {
				workweek, _ = time.LoadLocation(zone)
			}
			b, err := json.Marshal(r.overviewWithWorkweek(time.Now(), workweek))
			return webResponse(200, "application/json", b), err
		}
	}
	if q.Method == "POST" && q.Path == "/v0/management"+management+"/statistics" {
		report, err := r.statistics(q.Body, time.Now())
		if errors.Is(err, errStatisticsRange) {
			return webResponse(http.StatusBadRequest, "text/plain", []byte("Invalid statistics range")), nil
		}
		if err != nil {
			return webResponse(http.StatusServiceUnavailable, "text/plain", []byte("Could not read usage history")), nil
		}
		b, err := json.Marshal(report)
		return webResponse(200, "application/json", b), err
	}
	if q.Method == "POST" && q.Path == "/v0/management"+management+"/reserve-preview" {
		var input reservePreviewRequest
		if json.Unmarshal(q.Body, &input) != nil || !input.valid() {
			return webResponse(http.StatusBadRequest, "text/plain", []byte("Invalid reserve preview")), nil
		}
		b, err := json.Marshal(r.previewReserve(input, time.Now()))
		return webResponse(http.StatusOK, "application/json", b), err
	}
	if q.Method == "POST" && q.Path == "/v0/management"+management+"/reserve-access" {
		if err := r.changeReserveAccess(q.Body, time.Now()); err != nil {
			return webResponse(http.StatusBadRequest, "text/plain", []byte(err.Error())), nil
		}
		return webResponse(http.StatusOK, "application/json", []byte(`{"ok":true}`)), nil
	}
	if q.Method == "POST" && q.Path == "/v0/management"+management+"/refresh" {
		scope, err := parseRefreshScope(q.Body)
		if err != nil {
			return webResponse(http.StatusBadRequest, "text/plain", []byte(err.Error())), nil
		}
		result, err := r.requestRefresh(scope, time.Now())
		if err != nil {
			return webResponse(http.StatusServiceUnavailable, "text/plain", []byte(err.Error())), nil
		}
		status := http.StatusOK
		if result.Scheduled > 0 {
			status = http.StatusAccepted
		}
		b, err := json.Marshal(result)
		return webResponse(status, "application/json", b), err
	}
	return webResponse(404, "text/plain", []byte("Not found")), nil
}

func parseRefreshScope(raw []byte) (refreshScope, error) {
	if len(raw) == 0 {
		return refreshScope{}, nil
	}
	var fields map[string]string
	if err := json.Unmarshal(raw, &fields); err == nil && fields != nil {
		if len(fields) == 0 {
			return refreshScope{}, nil
		}
		if len(fields) == 1 {
			if p := fields["provider"]; p == "claude" || p == "codex" {
				return refreshScope{Provider: p}, nil
			}
			if id := fields["account_id"]; strings.TrimSpace(id) != "" {
				return refreshScope{AccountID: id}, nil
			}
		}
	}
	return refreshScope{}, errors.New("Choose one account_id, one provider (claude or codex), or {} for all")
}
