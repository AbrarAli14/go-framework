// Package inertiadevtools records local Inertia visits for the browser extension.
package inertiadevtools

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.laravel.com/internal/hostpattern"
	"go.laravel.com/web"
)

const (
	entriesPath = "/_inertia/devtools/entries/"
	idHeader    = "X-Inertia-Devtools-Id"
	maxPage     = 64 << 10
	maxEntries  = 128
	maxAge      = 10 * time.Minute
)

type captureKey struct{}

type capture struct {
	id        string
	route     web.Route
	marked    bool
	component string
	page      map[string]any
}

type stored struct {
	id   string
	at   time.Time
	json []byte
}

// Recorder is an application's bounded in-memory recorder.
type Recorder struct {
	// Hosts lists host patterns that record from any address, besides
	// loopback hosts reached over loopback.
	Hosts []string

	mu      sync.Mutex
	entries []stored
}

// Handle serves recorded entries and records the visits that the Inertia
// middleware marks, for local requests only.
func (rec *Recorder) Handle(r *web.Request, next web.Next) *web.Response {
	if !rec.local(r) {
		return next(r)
	}
	if id, ok := strings.CutPrefix(r.URL.Path, entriesPath); ok {
		return rec.serve(r, id)
	}

	var random [16]byte
	rand.Read(random[:])
	c := &capture{id: hex.EncodeToString(random[:])}
	started := time.Now()
	res := next(r.WithContext(context.WithValue(r.Context(), captureKey{}, c)))
	if c.marked {
		rec.record(r, res, c, started)
	}

	return res
}

// serve answers with the recorded entry id, or 404 when it's unknown or
// expired.
func (rec *Recorder) serve(r *web.Request, id string) *web.Response {
	if r.Method == http.MethodGet && len(id) == 32 {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, entry := range rec.entries {
			if entry.id == id && time.Since(entry.at) < maxAge {
				res := web.NoContent().WithStatus(http.StatusOK).WithHeader("Content-Type", "application/json").WithHeader("Cache-Control", "no-store")
				res.Body = entry.json
				return res
			}
		}
	}

	return web.NoContent().WithStatus(http.StatusNotFound).WithHeader("Cache-Control", "no-store")
}

// record tags res with the capture's id and keeps an entry describing the
// visit, dropping the oldest when the recorder is full.
func (rec *Recorder) record(r *web.Request, res *web.Response, c *capture, started time.Time) {
	kind := requestType(r, c.component != "")
	batch := correlation(r, "X-Inertia-Devtools-Parent")
	parent := c.id
	if batch != nil && kind != "prefetch" {
		parent = *batch
	}
	res.Header.Set(idHeader, c.id)
	res.Header.Set("X-Inertia-Devtools-Parent-Out", parent)
	res.Header.Set("Cache-Control", "no-store")

	props := map[string]any{}
	values, _ := c.page["props"].(map[string]any)
	for name := range values {
		props[name] = map[string]any{}
	}
	responseBody := map[string]any{"status": "omitted", "reason": "non-inertia-response"}
	if c.page != nil {
		responseBody = map[string]any{"status": "present", "value": c.page}
	} else if c.component != "" {
		responseBody["reason"] = "too-large"
	}
	requestBody := map[string]any{"status": "empty"}
	if r.ContentLength != 0 {
		requestBody = map[string]any{"status": "omitted", "reason": "not-captured"}
	}

	encoded, err := json.Marshal(map[string]any{
		"__meta": map[string]any{
			"id":               c.id,
			"tabUuid":          correlation(r, "X-Inertia-Devtools-Tab"),
			"batchId":          batch,
			"timestamp":        started.UTC().Format(time.RFC3339Nano),
			"utime":            float64(started.UnixNano()) / 1e9,
			"method":           r.Method,
			"url":              safeURL(r.FullURL()),
			"component":        nonempty(c.component),
			"requestType":      kind,
			"status":           res.Status,
			"serverTimingMs":   float64(time.Since(started)) / float64(time.Millisecond),
			"redirectLocation": nonempty(safeURL(cmp.Or(res.Header.Get("X-Inertia-Location"), res.Header.Get("X-Inertia-Redirect"), res.Header.Get("Location")))),
			"visitId":          correlation(r, "X-Inertia-Devtools-Visit"),
		},
		"http": map[string]any{
			"requestHeaders":  headers(r.Header),
			"responseHeaders": headers(res.Header),
			"requestBody":     requestBody,
			"responseBody":    responseBody,
		},
		"props":      props,
		"propValues": values,
		"route": map[string]any{
			"uri":    c.route.URI,
			"name":   nonempty(c.route.Name),
			"action": nonempty(c.route.Handler),
		},
		"renderSource":  nil,
		"componentPath": nil,
	})
	if err != nil {
		return
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.entries) == maxEntries {
		rec.entries = slices.Delete(rec.entries, 0, 1)
	}
	rec.entries = append(rec.entries, stored{id: c.id, at: started, json: encoded})
}

// local reports whether r reaches a listed host, or a loopback host from a
// loopback client. A listed host skips the client check because behind a
// proxy the client is the visitor's real address.
func (rec *Recorder) local(r *web.Request) bool {
	host := r.Hostname()
	if slices.ContainsFunc(rec.Hosts, func(pattern string) bool { return hostpattern.Match(pattern, host) }) {
		return true
	}
	peer, _, _ := net.SplitHostPort(r.RemoteAddr)
	return net.ParseIP(peer).IsLoopback() && net.ParseIP(r.IP()).IsLoopback() &&
		(strings.EqualFold(host, "localhost") || net.ParseIP(strings.Trim(host, "[]")).IsLoopback())
}

func captured(r *web.Request) (*capture, bool) {
	c, ok := r.Context().Value(captureKey{}).(*capture)

	return c, ok
}

// Mark marks a response as handled by the Inertia middleware.
func Mark(r *web.Request) {
	if c, ok := captured(r); ok {
		c.marked, c.route = true, r.Route()
	}
}

// Page captures the already resolved page without reading the HTTP body.
func Page(r *web.Request, component string, encoded []byte) {
	if c, ok := captured(r); ok {
		c.component = component
		if len(encoded) <= maxPage && json.Unmarshal(encoded, &c.page) == nil {
			redact(c.page)
			if url, ok := c.page["url"].(string); ok {
				c.page["url"] = safeURL(url)
			}
		}
	}
}

// Discovery returns the extension's initial-page discovery tag.
func Discovery(r *web.Request) string {
	if c, ok := captured(r); ok {
		return `<script data-inertia-devtools-id type="application/json">"` + c.id + `"</script>`
	}
	return ""
}

func requestType(r *web.Request, page bool) string {
	switch {
	case r.Header.Get("Precognition") != "":
		return "precognition"
	case r.Header.Get("X-Inertia") == "" && page:
		return "initial"
	case r.Header.Get("X-Inertia") == "":
		return "http"
	case r.Header.Get("X-Inertia-Devtools-Deferred") != "":
		return "deferred"
	case r.Header.Get("X-Inertia-Devtools-Poll") != "":
		return "poll"
	case r.Header.Get("X-Inertia-Partial-Component") != "":
		return "partial"
	case r.IsPrefetch():
		return "prefetch"
	default:
		return "navigate"
	}
}

func headers(source http.Header) map[string]string {
	values := map[string]string{}
	for _, name := range []string{
		"Accept",
		"Content-Type",
		"X-Inertia",
		"X-Inertia-Version",
		"X-Inertia-Partial-Component",
		"X-Inertia-Partial-Data",
		idHeader,
		"X-Inertia-Devtools-Parent-Out",
	} {
		if value := source.Get(name); value != "" && len(value) <= 1024 {
			values[strings.ToLower(name)] = value
		}
	}
	return values
}

func correlation(r *web.Request, header string) *string {
	value := r.Header.Get(header)
	if len(value) > 256 {
		return nil
	}
	for _, c := range []byte(value) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_' || c == ':' || c == '.') {
			return nil
		}
	}
	return nonempty(value)
}

func nonempty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func safeURL(s string) string {
	url, _, _ := strings.Cut(s, "?")
	url, _, _ = strings.Cut(url, "#")
	return url
}

// sensitive are the words that make a prop's name, without separators,
// hide its value.
var sensitive = []string{"password", "secret", "token", "cookie", "authorization", "apikey"}

// redact hides the values of sensitive props, and the head, at any depth.
func redact(value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			normalized := strings.Map(func(c rune) rune {
				if c == '_' || c == '-' || c == '.' {
					return -1
				}
				return c
			}, strings.ToLower(key))
			if normalized == "head" || slices.ContainsFunc(sensitive, func(word string) bool { return strings.Contains(normalized, word) }) {
				v[key] = "[REDACTED]"
			} else {
				redact(child)
			}
		}
	case []any:
		for _, child := range v {
			redact(child)
		}
	}
}
