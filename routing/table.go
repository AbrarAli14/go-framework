package routing

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"go.laravel.com/head"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

// Handler compiles the registered routes into a [web.Handler] that dispatches
// incoming requests. It returns a combined error if any route is invalid,
// conflicts with another route, uses a duplicate name, or constrains a
// parameter that the route does not declare.
func (rt *Router) Handler() (web.Handler, error) {
	dispatcher := &dispatcher{static: rt.table.static, assets: &rt.table.assets, anyHost: newHost("", &domain{})}
	names := map[string]*Route{}
	var problems []error

	for _, route := range rt.table.routes {
		if err := dispatcher.add(route); err != nil {
			problems = append(problems, fmt.Errorf("%s: %s: %w", route.at, route, err))
			continue
		}
		if route.name == "" {
			continue
		}

		if other, taken := names[route.name]; taken {
			problems = append(problems, fmt.Errorf("%s: %s: the name %q already belongs to %s", route.at, route, route.name, other))
			continue
		}
		names[route.name] = route
	}

	for _, fallback := range rt.table.fallbacks {
		if err := dispatcher.addFallback(fallback); err != nil {
			problems = append(problems, fmt.Errorf("%s: %s: %w", fallback.at, fallback, err))
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("routing: %d of the routes can't be registered:\n%w", len(problems), errors.Join(problems...))
	}

	slices.SortStableFunc(dispatcher.hosts, func(a, b *host) int {
		return cmp.Compare(len(a.domain.params), len(b.domain.params))
	})
	rt.table.names = names

	return dispatcher.dispatch, nil
}

// Lookup returns the [urls.NamedRoute] registered under name for URL
// generation. It returns false until [Router.Handler] has been called.
func (rt *Router) Lookup(name string) (urls.NamedRoute, bool) {
	route, ok := rt.table.names[name]
	if !ok {
		return urls.NamedRoute{}, false
	}

	return urls.NamedRoute{URI: route.uri, Domain: route.domain}, true
}

// Routes returns metadata for all registered routes in registration order,
// followed by fallback routes.
func (rt *Router) Routes() []web.Route {
	var routes []web.Route
	for _, route := range slices.Concat(rt.table.routes, rt.table.fallbacks) {
		routes = append(routes, route.info())
	}

	return routes
}

// A dispatcher finds the route for a request.
type dispatcher struct {
	// hosts are the routes with a domain. A domain with fewer parameters
	// is more specific and comes first, so admin.example.com answers before
	// {account}.example.com. Domains with as many come in the order they
	// were first used.
	hosts   []*host
	anyHost *host
	static  string
	assets  *assets
}

// A host is the routes and fallbacks of one domain.
type host struct {
	pattern string
	domain  *domain
	mux     *http.ServeMux

	// fallbacks matches the fallbacks with a prefix, each registered as the
	// prefix and everything under it, so the longest prefix wins. They are
	// keyed by path, so the first fallback for a prefix is the one that
	// answers.
	fallbacks *http.ServeMux
	prefixes  map[string]bool
	// fallback is the one without a prefix. It stays out of the mux, which
	// would answer a path that isn't clean, such as /a//b, with a redirect.
	fallback *match
}

func newHost(pattern string, domain *domain) *host {
	return &host{
		pattern:   pattern,
		domain:    domain,
		mux:       http.NewServeMux(),
		fallbacks: http.NewServeMux(),
		prefixes:  map[string]bool{},
	}
}

func (d *dispatcher) add(route *Route) error {
	host, paths, params, err := d.place(route, route.uri)
	if err != nil {
		return err
	}
	if err := checkDestination(route.redirect, params); err != nil {
		return err
	}
	if err := route.checkWheres(params); err != nil {
		return err
	}

	// A pattern without a method answers them all.
	methods := route.methods
	if len(methods) == 0 {
		methods = []string{""}
	}

	matched := &match{route: route, handler: route.pipeline()}
	for _, path := range paths {
		for _, method := range methods {
			if err := register(host.mux, strings.TrimSpace(method+" "+path), matched); err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *dispatcher) addFallback(route *Route) error {
	// A fallback answers its router's prefix and every path under it.
	host, prefixes, _, err := d.place(route, join(route.prefix, "/"))
	if err != nil {
		return err
	}

	matched := &match{route: route, handler: route.pipeline()}
	for _, prefix := range prefixes {
		switch {
		case prefix == "/{$}":
			if host.fallback == nil {
				host.fallback = matched
			}
		case !host.prefixes[prefix]:
			host.prefixes[prefix] = true
			if err := register(host.fallbacks, prefix, matched); err != nil {
				return err
			}
			if err := register(host.fallbacks, prefix+"/{fallback...}", matched); err != nil {
				return err
			}
		}
	}

	return nil
}

// place returns the host that answers a route's domain, the paths uri
// stands for, and their parameters with the domain's.
func (d *dispatcher) place(route *Route, uri string) (*host, []string, []string, error) {
	if route.handler == nil {
		return nil, nil, nil, errors.New("the handler is nil")
	}

	paths, params, err := expand(uri)
	if err != nil {
		return nil, nil, nil, err
	}
	host, err := d.host(route.domain)
	if err != nil {
		return nil, nil, nil, err
	}

	for _, name := range host.domain.params {
		if slices.Contains(params, name) {
			return nil, nil, nil, fmt.Errorf("the parameter %q is in both the domain and the path", name)
		}
	}

	return host, paths, append(params, host.domain.params...), nil
}

func (d *dispatcher) host(pattern string) (*host, error) {
	if pattern == "" {
		return d.anyHost, nil
	}
	for _, known := range d.hosts {
		if known.pattern == pattern {
			return known, nil
		}
	}

	domain, err := parseDomain(pattern)
	if err != nil {
		return nil, err
	}

	added := newHost(pattern, domain)
	d.hosts = append(d.hosts, added)

	return added, nil
}

var registeredAt = regexp.MustCompile(` \(registered at [^)]*\)`)

// register adds a pattern to a mux, which panics when the pattern doesn't
// parse or conflicts with another. The panic becomes the error, without the
// source locations, which are all this file.
func register(mux *http.ServeMux, pattern string, handler http.Handler) (err error) {
	defer func() {
		if value := recover(); value != nil {
			message := registeredAt.ReplaceAllString(fmt.Sprint(value), "")
			err = errors.New(strings.Join(strings.Fields(message), " "))
		}
	}()

	mux.Handle(pattern, handler)

	return nil
}

// pipeline returns the route's handler inside its middleware.
func (route *Route) pipeline() web.Handler {
	handler := web.Handler(func(r *web.Request) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return route.handler(r)
	})
	handler = route.constrained(route.within(handler.Through(route.stack()...)))
	info := route.info()
	hasLimits := route.limits != (web.Limits{})
	heads := route.heads

	return func(r *web.Request) *web.Response {
		r.SetRoute(info)
		if hasLimits {
			r.SetLimits(override(r.Limits(), route.limits))
		}
		for _, h := range heads {
			head.Merge(r, h)
		}

		return handler(r)
	}
}

// A match is what a mux holds for a route. Serving it records the route in
// the [probe] instead of responding, so the dispatcher can run the route's
// handler itself and return its response as a value.
type match struct {
	route   *Route
	handler web.Handler
}

func (m *match) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.(*probe).matched = m
}

// A probe is the response writer a mux is served with. It keeps the match,
// or the Allow header of the mux's own 405, and discards everything else.
type probe struct {
	header  http.Header
	matched *match
}

var probePool = sync.Pool{
	New: func() any { return &probe{} },
}

func (p *probe) Header() http.Header {
	if p.header == nil {
		p.header = http.Header{}
	}

	return p.header
}
func (p *probe) Write(b []byte) (int, error) { return len(b), nil }
func (p *probe) WriteHeader(int)             {}

// find returns the route in mux that matches r, or the methods that the
// path does answer. Serving the mux is what fills the request's path values.
func find(mux *http.ServeMux, r *http.Request) (matched *match, allowed []string) {
	p := probePool.Get().(*probe)
	defer probePool.Put(p)
	p.matched = nil
	clear(p.header)
	mux.ServeHTTP(p, r)
	if p.matched != nil {
		return p.matched, nil
	}
	if allow := p.header.Get("Allow"); allow != "" {
		allowed = strings.Split(allow, ", ")
	}

	return nil, allowed
}

// A hostMatch is a host whose domain matches a request's, with the
// domain's parameters as name and value pairs.
type hostMatch struct {
	*host
	params []string
}

func (m hostMatch) serve(r *web.Request, handler web.Handler) *web.Response {
	for i := 0; i < len(m.params); i += 2 {
		r.SetPathValue(m.params[i], m.params[i+1])
	}

	return handler(r)
}

func (d *dispatcher) dispatch(r *web.Request) *web.Response {
	var hostBuf [4]hostMatch
	hosts := hostBuf[:0]
	if len(d.hosts) > 0 {
		hostname := r.Hostname()
		for _, host := range d.hosts {
			if params, ok := host.domain.match(hostname); ok {
				hosts = append(hosts, hostMatch{host, params})
			}
		}
	}
	hosts = append(hosts, hostMatch{host: d.anyHost})

	var allowed []string
	asJSON := false
	for _, host := range hosts {
		matched, methods := find(host.mux, r.Request)
		if matched != nil {
			return host.serve(r, matched.handler)
		}
		if len(methods) > 0 {
			allowed = append(allowed, methods...)
			asJSON = asJSON || answersJSON(host.mux, r.Request, methods)
		}
	}

	if len(allowed) > 0 {
		return methodNotAllowed(r, allowed, asJSON)
	}
	if res := d.file(r); res != nil {
		return res
	}
	if res := d.assets.serve(r); res != nil {
		return res
	}
	for _, host := range hosts {
		matched, _ := find(host.fallbacks, r.Request)
		fromRoot := matched == nil && host.fallback != nil
		if fromRoot {
			matched = host.fallback
		}
		if matched == nil {
			continue
		}
		// Only GET and HEAD reach a fallback. Other methods skip its
		// middleware, such as CSRF protection, but keep its JSON errors.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.SetRoute(web.Route{JSON: matched.route.json})

			return web.Abort(http.StatusNotFound)
		}
		if fromRoot {
			r.SetPathValue("fallback", strings.TrimPrefix(r.URL.Path, "/"))
		}

		return host.serve(r, matched.handler)
	}

	return web.Abort(http.StatusNotFound)
}

// answersJSON reports whether any route that answers r's path with one of
// the other methods answers its errors as JSON, so the 405 can be JSON too.
func answersJSON(mux *http.ServeMux, r *http.Request, methods []string) bool {
	return slices.ContainsFunc(methods, func(method string) bool {
		other := *r
		other.Method = method
		matched, _ := find(mux, &other)

		return matched != nil && matched.route.json
	})
}

// methodNotAllowed answers a path that has routes, but none for the
// request's method. An OPTIONS request learns the methods that would work.
func methodNotAllowed(r *web.Request, allowed []string, asJSON bool) *web.Response {
	slices.Sort(allowed)
	allow := strings.Join(slices.Compact(allowed), ", ")

	if r.Method == http.MethodOptions {
		return web.NoContent().WithStatus(http.StatusOK).WithHeader("Allow", allow)
	}

	r.SetRoute(web.Route{JSON: asJSON})

	return web.Fail(&web.Error{Status: http.StatusMethodNotAllowed, Header: http.Header{"Allow": {allow}}})
}
