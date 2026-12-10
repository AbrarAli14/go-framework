// Package inertia implements the server side of the Inertia v3 protocol. A
// handler returns a page component name and its props with [Render], and
// Inertia's client renders the component in React, Vue, or Svelte without a
// separate API layer:
//
//	func Show(r *web.Request) *web.Response {
//		user, err := model.FromRoute[models.User](r, "user")
//		if err != nil {
//			return web.Fail(err)
//		}
//
//		return inertia.Render("Users/Show", inertia.Props{"user": user})
//	}
//
// Attach [Middleware] to the routes that render Inertia pages to enable shared
// props, asset versioning, validation error bags, and protocol headers.
package inertia

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/head"
	"go.laravel.com/internal/inertiadevtools"
	"go.laravel.com/internal/reason"
	"go.laravel.com/session"
	"go.laravel.com/vite"
	"go.laravel.com/web"
)

// Middleware enables Inertia responses on the routes it wraps. Append it to
// the web middleware group:
//
//	m.Web.Append(inertia.Middleware{Share: share, ErrorPage: "Error"})
//
// Every field is optional. For Inertia PUT, PATCH, DELETE, and QUERY visits,
// Middleware converts 302 redirects into 303 See Other responses so the client
// follows the redirect with a GET request.
type Middleware struct {
	// RootView is the name of the HTML template rendered on full page visits,
	// receiving a [Root] value as its data. When empty, it defaults to "app"
	// (resources/views/app.html).
	RootView string
	// Share returns props included on every Inertia page, such as the signed-in
	// user. It runs before the handler, and any error it returns fails the
	// request. A page's own prop replaces a shared prop with the same name, while
	// a dotted key such as "auth.can" merges into a shared "auth" prop even when
	// "auth" is a [Func].
	Share func(r *web.Request) (Props, error)
	// Version returns the current asset version string. When an Inertia GET visit
	// sends a different version, Middleware replies with a 409 Conflict and
	// X-Inertia-Location header without running the handler, and reflashes
	// session data so it survives the full reload. When nil, Version defaults to
	// [vite.Vite.ManifestHash].
	Version func(r *web.Request) string
	// ErrorPage is the component name used to render HTTP error responses, such
	// as "Error". It receives an "error" prop containing "status" and
	// "message" alongside shared props. Requests that expect JSON and 5xx errors
	// in debug mode bypass ErrorPage. If rendering ErrorPage itself fails,
	// Middleware reports the error and falls back to the original response. When
	// empty, errors render through the application's standard error handler.
	ErrorPage string
	// EncryptHistory encrypts every page's state in browser history.
	EncryptHistory bool
	// RootID is the HTML id attribute of the mount element, matching the id
	// option passed to the client's createInertiaApp. When empty, it defaults to
	// "app".
	RootID string
	// AllErrors sends all validation error messages for each field as a slice
	// instead of only the first message.
	AllErrors bool
	// PreserveBigIntegers encodes integers in props and flash data outside
	// JavaScript's safe integer range (beyond 2^53-1 or below -(2^53-1)) as
	// {"$bigint": "digits"}, which the client decodes into a BigInt instead of
	// rounding them.
	PreserveBigIntegers bool
}

type contextKey struct{}

// state is what the middleware shares with the pages of one request.
type state struct {
	view     string
	rootID   string
	shared   Props
	version  string
	encrypt  bool
	bigInts  bool
	noSSR    bool
	viewData map[string]any
}

// from returns the state of the request's pages, and fails, naming the
// caller, on a route without the middleware.
func from(r *web.Request, caller string) (*state, error) {
	st, ok := r.Context().Value(contextKey{}).(*state)
	if !ok {
		return nil, fmt.Errorf("inertia.%s: %s %s has no Inertia: add inertia.Middleware to its route's middleware", caller, r.Method, r.URL.Path)
	}

	return st, nil
}

// mustFrom returns the state of the request's pages, for a function that
// changes them, and panics on a route without the middleware.
func mustFrom(r *web.Request, caller string) *state {
	st, err := from(r, caller)
	if err != nil {
		panic(err)
	}

	return st
}

// Handle attaches Inertia state and shared props to r, runs next, and adapts
// the resulting response to the Inertia protocol.
func (m Middleware) Handle(r *web.Request, next web.Next) *web.Response {
	inertiadevtools.Mark(r)
	visit := r.Header.Get(headerInertia) != ""
	version := m.version(r)
	if visit && r.Method == http.MethodGet && r.Header.Get(headerVersion) != version {
		return versionChanged(r, version)
	}

	shared, err := m.shared(r)
	if err != nil {
		return web.Fail(err)
	}
	st := &state{
		view:     m.RootView,
		rootID:   cmp.Or(m.RootID, "app"),
		shared:   shared,
		version:  version,
		encrypt:  m.EncryptHistory,
		bigInts:  m.PreserveBigIntegers,
		viewData: map[string]any{},
	}

	r = r.WithContext(context.WithValue(r.Context(), contextKey{}, st))
	res := m.errorPage(r, next(r))
	vary(res)
	if isRedirect(res.Status) && r.HasSession() && r.Session().Has(flashKey) {
		// Flash data the visitor hasn't seen yet survives another redirect.
		r.Session().Keep(flashKey)
	}
	if !visit {
		return res
	}

	return visitRedirect(r, res)
}

// shared returns the props of every page: the validation errors, the
// application's shared props, and the head.
func (m Middleware) shared(r *web.Request) (Props, error) {
	shared := Props{"errors": Always(validationErrors(r, m.AllErrors))}
	if m.Share != nil {
		props, err := m.Share(r)
		if err != nil {
			return nil, err
		}
		if err := guardHead("shared", props); err != nil {
			return nil, err
		}
		maps.Copy(shared, props)
	}
	// The head resolves when the page renders, after the handler merged its
	// own. A partial reload leaves it out, and the client keeps the last.
	shared[headProp] = Func(func(ctx context.Context) (any, error) {
		return head.Tags(ctx)
	})

	return shared, nil
}

// visitRedirect adapts a redirect for Inertia's client: one after a PUT,
// PATCH, DELETE, or QUERY visit follows with a GET, and one to a URL with
// a fragment goes back to the client, which visits it and keeps the
// fragment.
func visitRedirect(r *web.Request, res *web.Response) *web.Response {
	if res.Status == http.StatusFound && slices.Contains([]string{http.MethodPut, http.MethodPatch, http.MethodDelete, "QUERY"}, r.Method) {
		res.Status = http.StatusSeeOther
	}
	location := res.Header.Get("Location")
	if !isRedirect(res.Status) || !strings.Contains(location, "#") || r.IsPrefetch() {
		return res
	}

	redirect := web.NoContent().WithStatus(http.StatusConflict).WithHeader(headerRedirect, location)
	copyResponseMetadata(redirect, res, "Location")

	return redirect
}

func (m Middleware) version(r *web.Request) string {
	if m.Version != nil {
		return m.Version(r)
	}

	hash, _ := vite.From(r).ManifestHash()

	return hash
}

// versionChanged sends the client to load the page in full, which picks up
// the new assets, without running the handler. The session keeps its flash
// data for that visit.
func versionChanged(r *web.Request, version string) *web.Response {
	if r.HasSession() {
		r.Session().Reflash()
	}

	return web.NoContent().WithStatus(http.StatusConflict).
		WithHeader(headerLocation, r.FullURL()).
		WithHeader(headerVersion, version)
}

func (m Middleware) errorPage(r *web.Request, res *web.Response) *web.Response {
	cause := res.Cause()
	switch {
	case m.ErrorPage == "", cause == nil, res.Status < 400, r.ExpectsJSON():
		return res
	case res.Status >= 500 && config.From(r).App.Debug:
		return res
	}

	// Outer middleware finish responses with a request that has no Inertia
	// state, so the page renders here.
	page := web.HTML("").WithStatus(res.Status)
	// One nested prop leaves shared props named status or message, such as
	// a flashed status, as they are.
	props := Props{"error": map[string]any{"status": res.Status, "message": reason.Page(res.Status, web.PublicMessage(r, cause))}}
	head.ErrorPage(r, res.Status)
	if err := render(r, page, m.ErrorPage, props); err != nil {
		r.Report(err)
		return res
	}
	copyResponseMetadata(page, res)

	return page
}

func copyResponseMetadata(dst, src *web.Response, skip ...string) {
	for key, values := range src.Header {
		if key != "Content-Type" && key != "Content-Length" && !slices.Contains(skip, key) {
			dst.Header[key] = values
		}
	}
	for _, cookie := range src.Cookies() {
		dst.WithCookie(cookie)
	}
}

// headProp is the prop that carries the page's head tags, which Inertia's
// client reads with its serverHead option.
const headProp = "head"

func isHeadProp(key string) bool {
	return key == headProp || strings.HasPrefix(key, headProp+".")
}

// guardHead fails for props that would replace the head prop, since
// Inertia's client adds that prop's strings to the document as markup.
func guardHead(kind string, props Props) error {
	for key := range props {
		if isHeadProp(key) {
			return fmt.Errorf("inertia: the %s prop %q would replace the page's head, which Laravel sends as the prop %q: rename it", kind, key, headProp)
		}
	}

	return nil
}

func vary(res *web.Response) {
	for _, value := range res.Header.Values("Vary") {
		for name := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(name), headerInertia) {
				return
			}
		}
	}
	res.Header.Add("Vary", headerInertia)
}

func isRedirect(status int) bool {
	return status >= 300 && status < 400
}

// validationErrors returns the errors the previous request flashed, as
// Inertia's form helpers read them: each field's first message, or all its
// messages when all is set.
func validationErrors(r *web.Request, all bool) Func {
	return func(context.Context) (any, error) {
		errors := map[string]any{}
		if !r.HasSession() {
			return errors, nil
		}

		bags := map[string]map[string]any{}
		for name, fields := range r.Session().ErrorBags() {
			bag := map[string]any{}
			for field, messages := range fields.All() {
				switch {
				case len(messages) == 0:
				case all:
					bag[field] = messages
				default:
					bag[field] = messages[0]
				}
			}
			bags[name] = bag
		}

		def, ok := bags[session.DefaultBag]
		switch requested := r.Header.Get(headerErrorBag); {
		case ok && requested != "":
			errors[requested] = def
		case ok:
			maps.Copy(errors, def)
		default:
			for name, bag := range bags {
				errors[name] = bag
			}
		}

		return errors, nil
	}
}
