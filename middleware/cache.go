package middleware

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"
)

// etagLimit is the largest body that gets an ETag.
const etagLimit = 1 << 20

// CacheHeaders sets HTTP caching headers on successful (2xx) GET and HEAD
// responses. If the handler already set a Cache-Control header, CacheHeaders
// leaves it unchanged.
//
//	route.Middleware(middleware.CacheHeaders{Public: true, MaxAge: time.Hour, ETag: true}).
//		Get("/pricing", pricing.Show)
type CacheHeaders struct {
	// Public allows shared caches, such as a CDN, to store the response.
	Public bool
	// Private restricts caching to the visitor's browser. Private takes
	// precedence over Public.
	Private bool
	// NoCache requires caches to revalidate the response with your application
	// before reusing it.
	NoCache bool
	// NoStore forbids all caches from storing the response.
	NoStore bool
	// MustRevalidate forbids caches from serving a stale response without
	// revalidating it first.
	MustRevalidate bool
	// MaxAge sets how long the response remains fresh in caches.
	MaxAge time.Duration
	// SharedMaxAge sets how long the response remains fresh in shared caches,
	// overriding MaxAge for proxies and CDNs.
	SharedMaxAge time.Duration
	// Immutable tells caches that the response body will not change while it
	// is fresh.
	Immutable bool
	// ETag generates an ETag header from the response body and returns an
	// empty 304 Not Modified response when the request's If-None-Match header
	// matches. If the handler already set an ETag header, CacheHeaders keeps
	// and compares that value instead. Streamed responses, files, and bodies
	// larger than 1 MiB do not receive generated ETags.
	ETag bool
}

// Handle applies the configured Cache-Control and ETag headers to successful
// GET and HEAD responses.
func (m CacheHeaders) Handle(r *web.Request, next web.Next) *web.Response {
	res := next(r)

	status := cmp.Or(res.Status, http.StatusOK)
	if r.Method != http.MethodGet && r.Method != http.MethodHead || status < 200 || status > 299 {
		return res
	}

	if control := m.control(); control != "" && res.Header.Get("Cache-Control") == "" {
		res.Header.Set("Cache-Control", control)
	}

	if !m.ETag || status != http.StatusOK || res.Body == nil {
		return res
	}

	etag := res.Header.Get("ETag")
	if etag == "" {
		if len(res.Body) > etagLimit {
			return res
		}
		sum := sha256.Sum256(res.Body)
		etag = `"` + hex.EncodeToString(sum[:16]) + `"`
		res.Header.Set("ETag", etag)
	}

	if hasETag(r.Header.Get("If-None-Match"), etag) {
		res.Status, res.Body = http.StatusNotModified, nil
		for _, name := range []string{"Content-Length", "Content-Type", "Content-Encoding"} {
			res.Header.Del(name)
		}
	}

	return res
}

// control returns the Cache-Control header's value.
func (m CacheHeaders) control() string {
	var directives []string
	add := func(set bool, directive string) {
		if set {
			directives = append(directives, directive)
		}
	}

	add(m.Private, "private")
	add(m.Public && !m.Private, "public")
	add(m.NoCache, "no-cache")
	add(m.NoStore, "no-store")
	add(m.MustRevalidate, "must-revalidate")
	if m.MaxAge > 0 {
		directives = append(directives, "max-age="+strconv.Itoa(int(m.MaxAge/time.Second)))
	}
	if m.SharedMaxAge > 0 {
		directives = append(directives, "s-maxage="+strconv.Itoa(int(m.SharedMaxAge/time.Second)))
	}
	add(m.Immutable, "immutable")

	return strings.Join(directives, ", ")
}

// hasETag reports whether an If-None-Match header lists etag. The header
// compares weakly, so a W/ prefix is ignored.
func hasETag(header, etag string) bool {
	etag = strings.TrimPrefix(etag, "W/")
	for tag := range strings.SplitSeq(header, ",") {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}

	return false
}
