package main

import (
	"embed"
	"encoding/json"
	"net/http"
	"time"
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
		},
		"Routes": []map[string]string{
			{"Method": "GET", "Path": management + "/status"},
			{"Method": "POST", "Path": management + "/refresh"},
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
	var q struct{ Path, Method string }
	if err := decode(raw, &q); err != nil {
		return nil, err
	}
	if q.Method == "GET" {
		files := map[string][2]string{
			resource + "/overview":      {"web/index.html", "text/html; charset=utf-8"},
			resource + "/dashboard.css": {"web/dashboard.css", "text/css"},
			resource + "/dashboard.js":  {"web/dashboard.js", "text/javascript"},
		}
		if asset, ok := files[q.Path]; ok {
			b, err := assets.ReadFile(asset[0])
			return webResponse(200, asset[1], b), err
		}
		if q.Path == "/v0/management"+management+"/status" {
			b, err := json.Marshal(r.overview(time.Now()))
			return webResponse(200, "application/json", b), err
		}
	}
	if q.Method == "POST" && q.Path == "/v0/management"+management+"/refresh" {
		r.refresh()
		return webResponse(202, "application/json", []byte(`{"accepted":true}`)), nil
	}
	return webResponse(404, "text/plain", []byte("Not found")), nil
}
