package middleware

import (
	"hash/maphash"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/rs/cors"

	"go.laravel.com/web"
)

// HandleCORS answers browser CORS preflight requests and attaches
// Access-Control response headers so pages on other origins can call your
// application. Its zero value opens paths under /api/* to every origin,
// method, and header.
//
// HandleCORS runs as global middleware before routing, so preflight OPTIONS
// requests do not require explicit route definitions.
type HandleCORS struct {
	// Paths lists URL path patterns that receive CORS headers, where "*"
	// matches any characters. When empty, defaults to []string{"api/*"}.
	Paths []string
	// AllowedOrigins lists origins permitted to call the matched paths, such
	// as "https://app.example.com". An entry may contain a single wildcard,
	// such as "https://*.example.com". When both AllowedOrigins and
	// AllowedOriginPatterns are empty, every origin is allowed.
	AllowedOrigins []string
	// AllowedOriginPatterns lists regular expressions matching additional
	// allowed origins, such as per-branch preview deployments. Anchor each
	// pattern with ^ and $ because matching uses [regexp.Regexp.MatchString]:
	//
	//	regexp.MustCompile(`^https://pr-\d+\.preview\.example\.com$`)
	AllowedOriginPatterns []*regexp.Regexp
	// AllowedMethods lists the HTTP methods permitted for cross-origin
	// requests. When empty, all standard HTTP methods are allowed.
	AllowedMethods []string
	// AllowedHeaders lists the request headers permitted from other origins.
	// When empty, every header is allowed.
	AllowedHeaders []string
	// ExposedHeaders lists response headers that browser scripts are allowed
	// to read.
	ExposedHeaders []string
	// MaxAge sets how long browsers may cache a preflight response.
	MaxAge time.Duration
	// AllowCredentials permits cross-origin requests to include cookies and
	// HTTP authentication credentials.
	AllowCredentials bool
}

// defaultCORSPaths are the paths that a HandleCORS without Paths opens, and
// defaultCORSHandler is the handler of a HandleCORS without other settings.
var (
	defaultCORSPaths   = []string{"api/*"}
	defaultCORSHandler = cors.New((HandleCORS{}).options())
)

// Handle responds to CORS preflight requests and attaches Access-Control
// headers for requests matching m.Paths.
func (m HandleCORS) Handle(r *web.Request, next web.Next) *web.Response {
	paths := m.Paths
	if len(paths) == 0 {
		paths = defaultCORSPaths
	}
	if !r.Is(paths...) {
		return next(r)
	}

	// Non-OPTIONS requests without an Origin header only receive Vary: Origin
	// from rs/cors, so skip allocating a corsWriter and running the CORS engine.
	if r.Method != http.MethodOptions && len(r.Header["Origin"]) == 0 {
		res := next(r)
		res.Header["Vary"] = append([]string{"Origin"}, res.Header["Vary"]...)

		return res
	}

	// The CORS handler only sets headers, and answers a preflight with a
	// status, so it writes to a header of its own rather than the response.
	w := &corsWriter{header: http.Header{}}
	m.handler().HandlerFunc(w, r.Request)
	if w.status != 0 {
		return &web.Response{Status: w.status, Header: w.header}
	}

	res := next(r)
	for key, values := range w.header {
		switch {
		case key == "Vary":
			// The response varies by what each layer read, so CORS's
			// Vary is kept with the handler's.
			res.Header[key] = slices.Concat(values, res.Header[key])
		case res.Header[key] == nil:
			res.Header[key] = values
		}
	}

	return res
}

// A corsWriter records the headers and status that the CORS handler writes.
type corsWriter struct {
	header http.Header
	status int
}

func (w *corsWriter) Header() http.Header         { return w.header }
func (w *corsWriter) WriteHeader(status int)      { w.status = status }
func (w *corsWriter) Write(p []byte) (int, error) { return len(p), nil }

// handler returns the CORS handler for m's settings, building it the first
// time they're seen. Settings are compared by content, so a HandleCORS that
// is copied or rebuilt with the same settings shares one handler.
func (m HandleCORS) handler() *cors.Cors {
	if len(m.AllowedOrigins) == 0 && len(m.AllowedOriginPatterns) == 0 &&
		len(m.AllowedMethods) == 0 && len(m.AllowedHeaders) == 0 &&
		len(m.ExposedHeaders) == 0 && m.MaxAge == 0 && !m.AllowCredentials {
		return defaultCORSHandler
	}

	key := m.hash()
	if cached, ok := corsHandlers.Load(key); ok && cached.(*corsHandler).settings.same(m) {
		return cached.(*corsHandler).cors
	}

	settings := HandleCORS{
		AllowedOrigins:        slices.Clone(m.AllowedOrigins),
		AllowedOriginPatterns: slices.Clone(m.AllowedOriginPatterns),
		AllowedMethods:        slices.Clone(m.AllowedMethods),
		AllowedHeaders:        slices.Clone(m.AllowedHeaders),
		ExposedHeaders:        slices.Clone(m.ExposedHeaders),
		MaxAge:                m.MaxAge,
		AllowCredentials:      m.AllowCredentials,
	}
	built := &corsHandler{settings: settings, cors: cors.New(settings.options())}
	// A hash shared by different settings keeps the first's handler, and
	// the others build theirs on each request.
	if cached, _ := corsHandlers.LoadOrStore(key, built); cached.(*corsHandler).settings.same(m) {
		return cached.(*corsHandler).cors
	}

	return built.cors
}

// corsHandlers holds the CORS handler of each HandleCORS's settings, by
// their hash.
var corsHandlers sync.Map

// A corsHandler is the CORS handler built from settings.
type corsHandler struct {
	settings HandleCORS
	cors     *cors.Cors
}

var corsSeed = maphash.MakeSeed()

// hash returns a hash of the settings that the CORS handler is built from.
func (m HandleCORS) hash() uint64 {
	var h maphash.Hash
	h.SetSeed(corsSeed)
	for _, list := range [][]string{m.AllowedOrigins, m.AllowedMethods, m.AllowedHeaders, m.ExposedHeaders} {
		for _, value := range list {
			h.WriteString(value)
			h.WriteByte(0)
		}
		h.WriteByte(1)
	}
	for _, pattern := range m.AllowedOriginPatterns {
		h.WriteString(pattern.String())
		h.WriteByte(0)
	}
	maphash.WriteComparable(&h, m.MaxAge)
	maphash.WriteComparable(&h, m.AllowCredentials)

	return h.Sum64()
}

// same reports whether m and other build the same CORS handler.
func (m HandleCORS) same(other HandleCORS) bool {
	samePattern := func(a, b *regexp.Regexp) bool { return a.String() == b.String() }

	return slices.Equal(m.AllowedOrigins, other.AllowedOrigins) &&
		slices.EqualFunc(m.AllowedOriginPatterns, other.AllowedOriginPatterns, samePattern) &&
		slices.Equal(m.AllowedMethods, other.AllowedMethods) &&
		slices.Equal(m.AllowedHeaders, other.AllowedHeaders) &&
		slices.Equal(m.ExposedHeaders, other.ExposedHeaders) &&
		m.MaxAge == other.MaxAge &&
		m.AllowCredentials == other.AllowCredentials
}

func (m HandleCORS) options() cors.Options {
	options := cors.Options{
		AllowedOrigins:   m.AllowedOrigins,
		AllowedMethods:   m.AllowedMethods,
		AllowedHeaders:   m.AllowedHeaders,
		ExposedHeaders:   m.ExposedHeaders,
		MaxAge:           int(m.MaxAge / time.Second),
		AllowCredentials: m.AllowCredentials,
	}

	if len(options.AllowedMethods) == 0 {
		options.AllowedMethods = []string{
			http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
			http.MethodPatch, http.MethodDelete, http.MethodOptions,
		}
	}
	if len(options.AllowedHeaders) == 0 {
		options.AllowedHeaders = []string{"*"}
	}

	// Browsers refuse a credentialed response whose allowed origin is *, so
	// every origin is allowed by name instead.
	everyOrigin := len(m.AllowedOrigins)+len(m.AllowedOriginPatterns) == 0 || slices.Contains(m.AllowedOrigins, "*")
	switch {
	case everyOrigin && m.AllowCredentials:
		options.AllowOriginFunc = func(string) bool { return true }
	case !everyOrigin && len(m.AllowedOriginPatterns) > 0:
		named := cors.New(cors.Options{AllowedOrigins: m.AllowedOrigins})
		options.AllowOriginVaryRequestFunc = func(r *http.Request, origin string) (bool, []string) {
			matches := func(pattern *regexp.Regexp) bool { return pattern.MatchString(origin) }

			return len(m.AllowedOrigins) > 0 && named.OriginAllowed(r) || slices.ContainsFunc(m.AllowedOriginPatterns, matches), nil
		}
	}

	return options
}
