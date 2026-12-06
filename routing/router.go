// Package routing maps HTTP requests to handlers by method, host, and path.
//
// Register application routes on a [Router] using HTTP verb methods, prefixes,
// middleware, [Resource] collections, [Singleton] resources, and parameter
// [Constraint] functions:
//
//	func Web(route *routing.Router, cfg *config.Config) {
//		route.Get("/", home.Show).Name("home")
//		route.Get("/users/{user}", users.Show).Name("users.show")
//
//		admin := route.Prefix("/admin").Middleware(auth.Authenticate{})
//		admin.Get("/", dashboard.Show)
//	}
//
// Route paths use Go's [http.ServeMux] pattern syntax: {user} matches one path
// segment and {path...} matches the remainder of the path. Trailing optional
// parameters such as {page?} may be omitted. Handlers read captured parameters
// with [web.Request.PathValue].
//
// Because matching delegates to [http.ServeMux], the most specific pattern
// wins regardless of registration order, and conflicting routes return an
// error from [Router.Handler] when the application boots.
//
// Parameter names contain ASCII letters, digits, and underscores, and each
// parameter fills a whole segment. Wildcard {path...} values are URL-decoded,
// so "%2e%2e" reaches your handler as ".."; open files named by wildcards with
// [os.OpenInRoot].
//
// When a path matches registered routes for other methods, the router responds
// with 405 Method Not Allowed and an Allow header listing the supported
// methods. OPTIONS requests to that path receive 200 OK with the same Allow
// header unless an explicit OPTIONS route handles it.
//
// Use [Channels] to authorize private and presence broadcast channel
// subscriptions.
package routing

import (
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.laravel.com/head"
	"go.laravel.com/inertia"
	"go.laravel.com/internal/symbol"
	"go.laravel.com/web"
)

// Router registers HTTP routes into a shared route table. Scoping methods such
// as [Router.Prefix], [Router.Name], [Router.Domain], [Router.Middleware], and
// [Router.Without] return a new Router that shares the same table with the
// additional setting applied:
//
//	api := route.Prefix("/api").Middleware(throttle)
//	api.Get("/users", users.Index)
type Router struct {
	table *table
	scope scope
}

// table is the routes every router derived from one [New] shares.
type table struct {
	routes    []*Route
	fallbacks []*Route
	static    string
	assets    assets
	names     map[string]*Route
}

// scope is what a router adds to the routes registered through it.
type scope struct {
	prefix     string
	names      string
	domain     string
	middleware []web.Middleware
	without    []web.Middleware
	json       bool
	heads      []head.Head
	limits     web.Limits
	timeout    time.Duration
	wheres     map[string]Constraint
}

// New returns an empty [Router].
func New() *Router {
	return &Router{table: &table{}}
}

// Get registers a route for GET and HEAD requests.
func (rt *Router) Get(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodGet}, uri, handler)
}

// Post registers a route for POST requests.
func (rt *Router) Post(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodPost}, uri, handler)
}

// Put registers a route for PUT requests.
func (rt *Router) Put(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodPut}, uri, handler)
}

// Patch registers a route for PATCH requests.
func (rt *Router) Patch(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodPatch}, uri, handler)
}

// Delete registers a route for DELETE requests.
func (rt *Router) Delete(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodDelete}, uri, handler)
}

// Options registers a route for OPTIONS requests.
func (rt *Router) Options(uri string, handler web.Handler) *Route {
	return rt.Match([]string{http.MethodOptions}, uri, handler)
}

// Any registers a route matching every HTTP method.
func (rt *Router) Any(uri string, handler web.Handler) *Route {
	return rt.Match(nil, uri, handler)
}

// Match registers a route for the specified HTTP methods, matched
// case-insensitively. Pass nil or an empty slice to match every method.
func (rt *Router) Match(methods []string, uri string, handler web.Handler) *Route {
	methods = slices.Clone(methods)
	for i, method := range methods {
		methods[i] = strings.ToUpper(method)
	}

	route := rt.route(methods, uri, handler)
	route.action = functionName(handler)
	rt.table.routes = append(rt.table.routes, route)

	return route
}

// Handle registers a standard [http.Handler], such as a metrics endpoint or
// file server, for every HTTP method. Prefix pattern with a method name (as in
// [http.ServeMux]) to restrict it to that method:
//
//	route.Handle("POST /webhooks/stripe", webhook)
//
// The handler writes directly to the response writer and reads the request
// body itself without automatic input parsing.
func (rt *Router) Handle(pattern string, handler http.Handler) *Route {
	var methods []string
	if method, uri, ok := strings.Cut(pattern, " "); ok {
		methods, pattern = []string{method}, strings.TrimSpace(uri)
	}

	route := rt.Match(methods, pattern, web.WrapHandler(handler))
	route.action = fmt.Sprintf("%T", handler)
	route.raw = true

	return route
}

// Redirect registers a route for all HTTP methods that redirects to to with
// status 302 Found. The destination may reference parameters captured from
// from:
//
//	route.Redirect("/blog/{slug...}", "https://blog.example.com/{slug...}")
//
// When an optional parameter is omitted from the request, its preceding slash
// is dropped as well, so redirecting "/archive/{page?}" to "/posts/{page?}"
// sends "/archive" to "/posts".
func (rt *Router) Redirect(from, to string) *Route {
	return rt.redirect(from, to, http.StatusFound)
}

// PermanentRedirect registers a route for all HTTP methods that redirects to
// to with status 301 Moved Permanently. See [Router.Redirect] for parameter
// substitution rules.
func (rt *Router) PermanentRedirect(from, to string) *Route {
	return rt.redirect(from, to, http.StatusMovedPermanently)
}

func (rt *Router) redirect(from, to string, status int) *Route {
	route := rt.Any(from, func(r *web.Request) *web.Response {
		return web.Redirect(destination(to, r)).WithStatus(status)
	})
	route.action = "redirect to " + to
	route.redirect = to

	return route
}

// View registers a GET route that renders the named view with data, avoiding a
// boilerplate handler for static template pages:
//
//	route.View("/about", "about", nil)
func (rt *Router) View(uri, name string, data any) *Route {
	route := rt.Get(uri, func(*web.Request) *web.Response {
		return web.View(name, data)
	})
	route.action = "view"

	return route
}

// Inertia registers a GET route that renders an Inertia page component (such
// as "About") with no props. Routes registered with Inertia require
// [inertia.Middleware].
func (rt *Router) Inertia(uri, component string) *Route {
	route := rt.Get(uri, func(*web.Request) *web.Response {
		return inertia.Render(component, nil)
	})
	route.action = "inertia " + component

	return route
}

// Fallback registers a handler for requests that match no explicit route. On a
// router with a prefix or domain, the fallback handles only unmatched requests
// under that prefix or domain and exposes their parameters via
// [web.Request.PathValue]. The remaining unmatched path is available in the
// "fallback" parameter (so a fallback under "/api" reads "users/7" for
// "/api/users/7"). Longer prefixes take precedence, and domain-scoped
// fallbacks take precedence over domainless ones. Static files in the public
// directory are served before fallbacks run.
//
// A fallback handles GET and HEAD requests. Any other request that matches
// no route gets a 404 without running the fallback or its middleware, so a
// form posted to a missing page isn't refused for its CSRF token. The 404 is
// JSON when the fallback's routes answer errors as JSON, as API routes do.
func (rt *Router) Fallback(handler web.Handler) *Route {
	route := rt.route([]string{http.MethodGet}, "{fallback...}", handler)
	route.action = functionName(handler)
	rt.table.fallbacks = append(rt.table.fallbacks, route)

	return route
}

// Static configures dir as the public directory served for unmatched GET and
// HEAD requests. Requests for a directory serve its index.html file.
func (rt *Router) Static(dir string) {
	rt.table.static = dir
}

// Prefix returns a derived [Router] that prepends prefix to every route URI
// registered through it.
func (rt *Router) Prefix(prefix string) *Router {
	scoped := rt.derive()
	scoped.scope.prefix = join(rt.scope.prefix, prefix)

	return scoped
}

// Name returns a derived [Router] that appends prefix to the current route
// name prefix so grouped route names stay scoped:
//
//	admin := route.Prefix("/admin").Name("admin.")
//	admin.Get("/", dashboard.Show).Name("dashboard") // "admin.dashboard"
func (rt *Router) Name(prefix string) *Router {
	scoped := rt.derive()
	scoped.scope.names = rt.scope.names + prefix

	return scoped
}

// Domain returns a derived [Router] whose routes match only requests for the
// given host pattern. Labels in braces capture host parameters readable via
// [web.Request.PathValue]:
//
//	route.Domain("{account}.example.com").Get("/", accounts.Show)
//
// Domain-scoped routes match before routes without a domain, and domains with
// fewer parameters match first, so "admin.example.com" wins over
// "{account}.example.com" regardless of registration order.
func (rt *Router) Domain(domain string) *Router {
	scoped := rt.derive()
	scoped.scope.domain = domain

	return scoped
}

// Middleware returns a derived [Router] that appends middleware to every route
// registered through it.
func (rt *Router) Middleware(middleware ...web.Middleware) *Router {
	scoped := rt.derive()
	scoped.scope.middleware = slices.Concat(rt.scope.middleware, middleware)

	return scoped
}

// Without returns a derived [Router] whose routes exclude middleware matching
// the concrete types in middleware, whether attached on a router, route, or
// middleware group. Matching compares types only, so middleware.Throttle{}
// excludes any middleware.Throttle regardless of its fields. Global middleware
// runs before routing and cannot be excluded here:
//
//	route.Without(middleware.ValidateCSRFToken{}).Post("/webhooks/stripe", webhooks.Stripe)
func (rt *Router) Without(middleware ...web.Middleware) *Router {
	scoped := rt.derive()
	scoped.scope.without = slices.Concat(rt.scope.without, middleware)

	return scoped
}

// WithHead returns a derived [Router] that merges h into the page head
// metadata of every route registered through it, such as robots rules for an
// admin section:
//
//	admin := route.Prefix("/admin").WithHead(head.Head{Robots: "noindex, nofollow"})
//
// Metadata set on a [Route] overrides its router's metadata, and [head.Merge]
// called inside a handler overrides both.
func (rt *Router) WithHead(h head.Head) *Router {
	scoped := rt.derive()
	scoped.scope.heads = append(slices.Clone(rt.scope.heads), h)

	return scoped
}

// JSON returns a derived [Router] whose routes always render errors as JSON
// regardless of the request's Accept header.
func (rt *Router) JSON() *Router {
	scoped := rt.derive()
	scoped.scope.json = true

	return scoped
}

// Group invokes register with rt so grouped routes can be declared inline:
//
//	route.Prefix("/admin").Group(func(route *routing.Router) {
//		route.Get("/", dashboard.Show)
//	})
func (rt *Router) Group(register func(route *Router)) {
	register(rt)
}

func (rt *Router) derive() *Router {
	return &Router{table: rt.table, scope: rt.scope}
}

func (rt *Router) route(methods []string, uri string, handler web.Handler) *Route {
	return &Route{
		scope:   rt.scope,
		methods: methods,
		uri:     join(rt.scope.prefix, uri),
		handler: handler,
		at:      caller(),
	}
}

// Route represents a single registered route. Chain methods on Route to name
// it or attach route-specific middleware, constraints, body limits, head
// metadata, or a timeout without affecting other routes on its [Router].
type Route struct {
	scope
	methods  []string
	uri      string
	name     string
	handler  web.Handler
	action   string
	raw      bool
	redirect string
	at       string
	// own names the parameters that [Route.Where] restricted, which the
	// route must have.
	own []string
}

// Name assigns a route name, prefixed by any name prefix on its [Router], so
// you can generate URLs to it with [urls.Route]:
//
//	route.Get("/users/{user}", users.Show).Name("users.show")
func (route *Route) Name(name string) *Route {
	route.name = route.names + name

	return route
}

// Middleware appends middleware to the route after any middleware inherited
// from its [Router].
func (route *Route) Middleware(middleware ...web.Middleware) *Route {
	route.middleware = slices.Concat(route.middleware, middleware)

	return route
}

// Without excludes middleware of the given concrete types from running on this
// route. See [Router.Without] for matching rules.
func (route *Route) Without(middleware ...web.Middleware) *Route {
	route.without = slices.Concat(route.without, middleware)

	return route
}

// WithHead merges h into the route's page head metadata, overriding metadata
// inherited from its [Router]:
//
//	route.View("/contact", "contact", nil).WithHead(head.Head{Title: "Contact Us"})
func (route *Route) WithHead(h head.Head) *Route {
	route.heads = append(slices.Clone(route.heads), h)

	return route
}

// String formats the route as its HTTP methods and URI, such as
// "GET /users/{user}".
func (route *Route) String() string {
	methods := "ANY"
	if len(route.methods) > 0 {
		methods = strings.Join(route.methods, "|")
	}

	return methods + " " + route.domain + route.uri
}

// answered returns the methods the route answers, which include HEAD for
// a GET route.
func (route *Route) answered() []string {
	index := slices.Index(route.methods, http.MethodGet)
	if index < 0 || slices.Contains(route.methods, http.MethodHead) {
		return route.methods
	}

	return slices.Insert(slices.Clone(route.methods), index+1, http.MethodHead)
}

// stack returns the middleware the route runs, without those it excludes.
func (route *Route) stack() web.Stack {
	stack := web.Stack(slices.Clone(route.middleware))
	stack.Remove(route.without...)

	return stack
}

func (route *Route) info() web.Route {
	return web.Route{
		Name:       route.name,
		URI:        route.uri,
		Domain:     route.domain,
		Methods:    route.answered(),
		Handler:    route.action,
		Middleware: route.stack().Names(),
		Standard:   route.raw,
		Fields:     fields(route.uri),
		JSON:       route.json,
	}
}

// join joins a prefix and a URI into a path with one leading slash and no
// trailing one.
func join(prefix, uri string) string {
	joined := strings.Trim(prefix, "/") + "/" + strings.Trim(uri, "/")

	return "/" + strings.Trim(joined, "/")
}

const packagePath = "go.laravel.com/routing."

// caller returns the file and line that registered a route, for the errors
// reported when the application starts.
func caller() string {
	var pcs [16]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if !strings.HasPrefix(frame.Function, packagePath) {
			dir, file := filepath.Split(frame.File)

			return fmt.Sprintf("%s:%d", filepath.Join(filepath.Base(dir), file), frame.Line)
		}
		if !more {
			return "unknown"
		}
	}
}

// functionName returns a handler's name, such as app/handlers/users.Show.
func functionName(handler web.Handler) string {
	function := runtime.FuncForPC(reflect.ValueOf(handler).Pointer())
	if function == nil {
		return ""
	}

	// A method value's name ends in -fm.
	return strings.TrimSuffix(symbol.Unescape(function.Name()), "-fm")
}
