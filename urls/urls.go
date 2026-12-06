// Package urls generates URLs for application paths and named routes, and
// signs URLs so your application can detect tampering and expiration.
//
// Use [To] and [Route] for standard URLs, [SignedRoute] and
// [TemporarySignedRoute] for signed URLs, and [Verify] to check an incoming
// signature. Each package-level function reads the application's [Generator]
// from ctx. Inside an HTTP request, generated URLs use the request's host.
// Outside a request, such as in a queued job or console command, they use
// APP_URL:
//
//	link, err := urls.Route(r, "users.show", "user", 7)
//
// All package-level functions panic if ctx does not carry an application
// scope.
package urls

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/internal/routepattern"
	"go.laravel.com/internal/scope"
)

// Params maps route parameter names to their values. You usually pass route
// parameters as alternating name-value pairs, such as
// Route(r, "posts.show", "post", 7). Pass a single Params value instead when
// building parameters dynamically. Entries that do not match a route parameter
// become query string parameters. A nil value is omitted, and an empty value
// for an optional parameter is omitted as well.
//
// When [Generator.RouteKey] is set, models resolve to their route key or to
// the column named by the route parameter (such as slug in {post:slug}). Other
// values format with [fmt.Sprint], so types implementing [fmt.Stringer] control
// their representation. Values are URL-escaped so spaces and slashes cannot
// alter the URL structure, except wildcard parameters, which preserve slashes.
// Slice query values repeat their key with brackets (tags[]=go&tags[]=web),
// and domain parameters are lowercased.
type Params map[string]any

// NamedRoute describes a registered route's path and optional host pattern for
// URL generation.
type NamedRoute struct {
	// URI is the route's path pattern, such as "/users/{user}".
	URI string
	// Domain is the route's host pattern, such as "{account}.example.com", or
	// empty for a route that matches any host.
	Domain string
}

// Params returns the route's parameter names in order, with domain parameters
// before path parameters. For "{account}.example.com" and
// "/users/{user:slug}", it returns []string{"account", "user"}.
func (route NamedRoute) Params() []string {
	var names []string
	for _, part := range route.parts() {
		if name, _, kind, _ := routepattern.Parse(part); kind != routepattern.Literal {
			names = append(names, name)
		}
	}

	return names
}

// parts returns the labels of the route's domain and the segments of its
// path.
func (route NamedRoute) parts() []string {
	return slices.Concat(strings.Split(route.Domain, "."), strings.Split(route.URI, "/"))
}

// Generator builds and signs URLs for an application.
type Generator struct {
	// Root is the base scheme and host for generated URLs, such as
	// "https://example.com".
	Root string
	// Key is the application key from APP_KEY used to sign and verify URLs.
	Key string
	// PreviousKeys holds prior application keys whose signatures remain valid
	// during key rotation.
	PreviousKeys []string
	// Ignore lists query parameter names, such as "utm_source", that may
	// change without invalidating a signed URL.
	Ignore []string
	// Lookup resolves a route name to its [NamedRoute].
	Lookup func(name string) (NamedRoute, bool)
	// RouteKey extracts the URL value for a parameter. For a model, it returns
	// the route key or the column named by the route parameter (such as "slug"
	// in {post:slug}, or "" when unspecified). Non-model values are returned
	// unchanged. When nil, every value is used as given.
	RouteKey func(value any, column string) (any, error)
	// Now returns the current time for expiring temporary signed URLs. When
	// nil, [time.Now] is used.
	Now func() time.Time
}

// WithRoot returns a shallow copy of g whose generated URLs use root as their
// base scheme and host.
func (g *Generator) WithRoot(root string) *Generator {
	clone := *g
	clone.Root = root

	return &clone
}

// application is what package urls reads from the application that a
// context carries: its generator, rooted at the request's host in a
// request, and at APP_URL elsewhere.
type application interface {
	URLs() *Generator
}

// generatorOf returns the generator of the application that ctx carries.
// function names the exported function that needed it, for the panic.
func generatorOf(ctx context.Context, function string) *Generator {
	return scope.Get[application](ctx, function).URLs()
}

// To returns an absolute URL for path using the application's [Generator].
// See [Generator.To] for details. It panics if ctx does not carry an
// application scope:
//
//	link := urls.To(r, "/about")
func To(ctx context.Context, path string) string {
	return generatorOf(ctx, "urls.To").To(path)
}

// Route returns the URL for the named route using the application's
// [Generator]. See [Generator.Route] for parameter rules and error conditions.
// It panics if ctx does not carry an application scope:
//
//	link, err := urls.Route(r, "posts.show", "post", &post)
func Route(ctx context.Context, name string, params ...any) (string, error) {
	return generatorOf(ctx, "urls.Route").Route(name, params...)
}

// Has reports whether the application in ctx has a route registered under
// name. It panics if ctx does not carry an application scope:
//
//	if urls.Has(r, "dashboard") {
//		return web.RedirectRoute("dashboard")
//	}
func Has(ctx context.Context, name string) bool {
	_, ok := generatorOf(ctx, "urls.Has").lookup(name)

	return ok
}

// SignedRoute returns a signed URL for the named route using the application's
// [Generator]. See [Generator.SignedRoute] for details. It panics if ctx does
// not carry an application scope:
//
//	link, err := urls.SignedRoute(ctx, "unsubscribe", "user", user.ID)
func SignedRoute(ctx context.Context, name string, params ...any) (string, error) {
	return generatorOf(ctx, "urls.SignedRoute").SignedRoute(name, params...)
}

// TemporarySignedRoute returns a signed URL for the named route that expires
// after lifetime using the application's [Generator]. See
// [Generator.TemporarySignedRoute] for details. It panics if ctx does not
// carry an application scope:
//
//	link, err := urls.TemporarySignedRoute(ctx, "invitations.accept", 7*24*time.Hour, "event", event.ID)
func TemporarySignedRoute(ctx context.Context, name string, lifetime time.Duration, params ...any) (string, error) {
	return generatorOf(ctx, "urls.TemporarySignedRoute").TemporarySignedRoute(name, lifetime, params...)
}

// TemporarySignedRouteUntil returns a signed URL for the named route that
// expires at expires using the application's [Generator]. See
// [Generator.TemporarySignedRouteUntil] for details. It panics if ctx does not
// carry an application scope:
//
//	link, err := urls.TemporarySignedRouteUntil(ctx, "invoices.pay", invoice.DueAt, "invoice", invoice.ID)
func TemporarySignedRouteUntil(ctx context.Context, name string, expires time.Time, params ...any) (string, error) {
	return generatorOf(ctx, "urls.TemporarySignedRouteUntil").TemporarySignedRouteUntil(name, expires, params...)
}

// TemporarySignedURL returns a signed URL for path and query that expires
// after lifetime using the application's [Generator]. See
// [Generator.TemporarySignedURL] for details. It panics if ctx does not carry
// an application scope.
func TemporarySignedURL(ctx context.Context, path string, lifetime time.Duration, query url.Values) (string, error) {
	return generatorOf(ctx, "urls.TemporarySignedURL").TemporarySignedURL(path, lifetime, query)
}

// TemporarySignedURLUntil returns a signed URL for path and query that expires
// at expires using the application's [Generator]. See
// [Generator.TemporarySignedURLUntil] for details. It panics if ctx does not
// carry an application scope.
func TemporarySignedURLUntil(ctx context.Context, path string, expires time.Time, query url.Values) (string, error) {
	return generatorOf(ctx, "urls.TemporarySignedURLUntil").TemporarySignedURLUntil(path, expires, query)
}

// Verify checks the signature and expiration of link using the application's
// [Generator]. See [Generator.Verify] for error conditions. It panics if ctx
// does not carry an application scope:
//
//	if err := urls.Verify(r, r.URL); err != nil {
//		return web.Abort(http.StatusForbidden)
//	}
func Verify(ctx context.Context, link *url.URL, ignore ...string) error {
	return generatorOf(ctx, "urls.Verify").Verify(link, ignore...)
}

// To returns an absolute URL for path joined to g.Root. If path already has a
// scheme, host, or leading "#" fragment (such as "https://laravel.com",
// "//cdn.example.com/app.js", "mailto:taylor@laravel.com", or "#comments"), To
// returns path unchanged.
func (g *Generator) To(path string) string {
	if link, err := url.Parse(path); err == nil && (link.Scheme != "" || link.Host != "") || strings.HasPrefix(path, "#") {
		return path
	}

	return normalizeRoot(g.Root) + "/" + strings.TrimLeft(path, "/")
}

// Route builds the URL for the route registered under name. Pass parameters as
// alternating name-value pairs or as a single [Params] map:
//
//	link, err := g.Route("posts.show", "post", post.ID)
//
// Route returns an error if no route matches name, if params are not valid
// name-value pairs, if a required parameter is missing or empty, if an
// optional parameter is supplied after an omitted one, if a domain parameter
// is not a single host label, or if g.RouteKey fails.
func (g *Generator) Route(name string, params ...any) (string, error) {
	values, err := paramsOf(params)
	if err != nil {
		return "", fmt.Errorf("urls: route %q: %w", name, err)
	}

	return g.route(name, values)
}

// paramsOf reads a route's parameters: one Params, or names and values in
// pairs.
func paramsOf(params []any) (Params, error) {
	if len(params) == 1 {
		if values, ok := params[0].(Params); ok {
			return values, nil
		}
	}
	if len(params)%2 != 0 {
		return nil, errors.New("give the parameters as names and values in pairs, or as one urls.Params")
	}

	values := make(Params, len(params)/2)
	for i := 0; i < len(params); i += 2 {
		key, ok := params[i].(string)
		if !ok {
			return nil, fmt.Errorf("the parameter name %v isn't a string", params[i])
		}
		values[key] = params[i+1]
	}

	return values, nil
}

func (g *Generator) lookup(name string) (NamedRoute, bool) {
	if g.Lookup == nil {
		return NamedRoute{}, false
	}

	return g.Lookup(name)
}

// route returns the URL to the named route with its parameters.
func (g *Generator) route(name string, params Params) (string, error) {
	route, ok := g.lookup(name)
	if !ok {
		return "", fmt.Errorf("urls: no route is named %q", name)
	}
	fields := fieldsOf(route)
	params, err := g.keys(fields, params)
	if err != nil {
		return "", fmt.Errorf("urls: route %q: %w", name, err)
	}

	query := url.Values{}
	for key, value := range params {
		if _, isParameter := fields[key]; value != nil && !isParameter {
			addQuery(query, key, value)
		}
	}

	path, err := fill(route.URI, params)
	if err != nil {
		return "", fmt.Errorf("urls: route %q: %w", name, err)
	}

	root := g.Root
	if route.Domain != "" {
		host, err := fillDomain(route.Domain, params)
		if err != nil {
			return "", fmt.Errorf("urls: route %q: %w", name, err)
		}
		root = withHost(root, host)
	}

	link := join(root, path)
	if len(query) > 0 {
		link += "?" + query.Encode()
	}

	return link, nil
}

// keys returns params with each value replaced by what the URL holds for
// it, as RouteKey decides from the field its parameter names.
func (g *Generator) keys(fields map[string]string, params Params) (Params, error) {
	if g.RouteKey == nil {
		return params, nil
	}

	keyed := make(Params, len(params))
	for name, value := range params {
		if value == nil {
			continue
		}
		key, err := g.RouteKey(value, fields[name])
		if err != nil {
			return nil, fmt.Errorf("the %q parameter: %w", name, err)
		}
		keyed[name] = key
	}

	return keyed, nil
}

// fieldsOf returns the parameters of a route's domain and path by name,
// each with the field it names after a colon, as slug in {post:slug}, or "".
func fieldsOf(route NamedRoute) map[string]string {
	fields := map[string]string{}
	for _, part := range route.parts() {
		if name, field, kind, _ := routepattern.Parse(part); kind != routepattern.Literal {
			fields[name] = field
		}
	}

	return fields
}

// normalizeRoot lowercases the scheme and host and drops the scheme's default
// port, so a URL is signed and verified in one form.
func normalizeRoot(root string) string {
	root = strings.ToLower(strings.TrimRight(root, "/"))
	if rest, ok := strings.CutPrefix(root, "http://"); ok {
		return "http://" + strings.TrimSuffix(rest, ":80")
	}
	if rest, ok := strings.CutPrefix(root, "https://"); ok {
		return "https://" + strings.TrimSuffix(rest, ":443")
	}

	return root
}

// join puts path on root in the one form that a route's URL is signed and
// verified in, without a trailing slash, so the home page is the root alone.
func join(root, path string) string {
	return normalizeRoot(root) + strings.TrimRight(path, "/")
}

// withHost swaps the host in root for host, keeping the scheme and the port.
func withHost(root, host string) string {
	parsed, err := url.Parse(root)
	if err != nil {
		return root
	}
	if port := parsed.Port(); port != "" {
		host += ":" + port
	}

	return parsed.Scheme + "://" + host
}

// fill replaces each {name}, {name?}, and {name...} in a route's path with
// its value from params. A nil or empty value is a missing one, and an
// optional parameter can't have a value when one before it doesn't, since
// the path would put the value in the wrong place.
func fill(pattern string, params Params) (string, error) {
	segments := strings.Split(pattern, "/")
	filled := make([]string, 0, len(segments))
	leftOut := ""

	for _, segment := range segments {
		name, _, kind, _ := routepattern.Parse(segment)
		if kind == routepattern.Literal {
			filled = append(filled, segment)
			continue
		}

		value, given := valueOf(params, name)
		switch {
		case !given && kind == routepattern.Optional:
			leftOut = cmp.Or(leftOut, name)
		case !given:
			return "", fmt.Errorf("missing the %q parameter", name)
		case leftOut != "":
			return "", fmt.Errorf("%q is given, but %q before it isn't", name, leftOut)
		case kind == routepattern.Wildcard:
			parts := strings.Split(value, "/")
			for i, part := range parts {
				parts[i] = url.PathEscape(part)
			}
			filled = append(filled, strings.Join(parts, "/"))
		default:
			filled = append(filled, url.PathEscape(value))
		}
	}

	return strings.Join(filled, "/"), nil
}

// fillDomain replaces each {name} in a route's domain with its value from
// params, which must be one host label.
func fillDomain(pattern string, params Params) (string, error) {
	labels := strings.Split(pattern, ".")
	for i, label := range labels {
		name, _, kind, _ := routepattern.Parse(label)
		if kind == routepattern.Literal {
			continue
		}

		value, given := valueOf(params, name)
		if !given {
			return "", fmt.Errorf("missing the %q parameter", name)
		}
		if !routepattern.IsHostLabel(value) {
			return "", fmt.Errorf("the domain parameter %q must be one host label, such as acme, not %q", name, value)
		}
		labels[i] = strings.ToLower(value)
	}

	return strings.Join(labels, "."), nil
}

// valueOf returns a parameter's value as text, and whether it has one.
func valueOf(params Params, name string) (string, bool) {
	value := params[name]
	if value == nil {
		return "", false
	}

	text := fmt.Sprint(value)

	return text, text != ""
}

// addQuery adds a value to the query string, repeating a slice's items
// under key[]. A slice type with a String method, such as net.IP, is one
// value.
func addQuery(query url.Values, key string, value any) {
	list := reflect.ValueOf(value)
	if _, ok := value.(fmt.Stringer); ok || list.Kind() != reflect.Slice {
		query.Set(key, fmt.Sprint(value))
		return
	}

	for i := range list.Len() {
		query.Add(key+"[]", fmt.Sprint(list.Index(i).Interface()))
	}
}
