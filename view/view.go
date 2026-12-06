// Package view renders HTML templates from resources/views and provides the
// built-in template functions available to every view.
//
// In an HTTP handler, return a view response with web.View or render a template
// to HTML bytes directly with [Render]. Call [Exists] to check whether a
// template is defined and [Share] in middleware to expose request-scoped data
// to layouts:
//
//	name := "plans." + plan.Slug
//	if !view.Exists(r, name) {
//		name = "plans.default"
//	}
//	html, err := view.Render(r, name, plan)
//
// Each template function reads the request or application state it needs from
// the render context, so templates call helpers without passing extra arguments:
//
//	<form method="POST" action="{{route "posts.update" "post" .Post.ID}}">
//		{{csrfField}}
//		{{methodField "PUT"}}
//		<input name="title" value="{{old "title" .Post.Title}}">
//		{{with error "title"}}<p class="error">{{.}}</p>{{end}}
//	</form>
//
// Request-dependent helpers such as csrfField, old, error, session, auth, and
// head work when rendering a view for an HTTP request. Rendering them in a
// mail view or background job returns an error. Application-scoped helpers such
// as route, url, config, vite, viteAsset, and vendorAsset work in any view.
//
// Formatting and list helpers take options first and the value last so they
// compose cleanly in template pipelines:
//
//	<h2>{{.Title | title}}</h2>
//	<time>{{date "Jan 2, 15:04" .PublishedAt}}</time> · {{forHumans .CreatedAt}}
//	<footer>© {{date "2006" now}}</footer>
//	<p>{{.Tags | join ", "}}</p>
//	<p>{{.Summary | default "No summary yet."}}</p>
//	<p>Total: {{sum "Total" .Orders | round 2}}</p>
//	{{range groupBy "Status" .Orders}}<h3>{{.Key}}</h3>{{len .Items}}{{end}}
//	{{dump .}}
//
// See [Funcs] for the complete template function map and [VendorAsset] for
// resolving versioned package asset URLs from Go code.
package view

import (
	"bytes"
	"context"
	"html/template"
	"maps"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/head"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/viewrequest"
	"go.laravel.com/mail"
	"go.laravel.com/str"
	"go.laravel.com/urls"
	"go.laravel.com/validation"
	"go.laravel.com/vite"
	"go.laravel.com/web"
)

// Render executes the named view template with data and returns the rendered
// HTML bytes, such as when saving a report or building a custom response. In
// an HTTP handler, pass r so request-scoped template helpers (such as
// csrfField, old, and auth) have access to the request. When ctx is not a
// [*web.Request] (for example, in a job or mail view), application-scoped
// helpers such as route and config still work, while request-scoped helpers
// return an error.
//
// Render returns an error if the template does not exist or fails during
// execution. It panics if ctx does not carry an application scope.
func Render(ctx context.Context, name string, data any) ([]byte, error) {
	views := scope.Get[interface{ Views() web.Views }](ctx, "view.Render").Views()
	if r, ok := ctx.(*web.Request); ok {
		ctx = viewrequest.With(r.Context(), r)
	}

	var html bytes.Buffer
	if err := views.Render(ctx, &html, name, data); err != nil {
		return nil, err
	}

	return html.Bytes(), nil
}

// Exists reports whether a view template with the given name is registered.
// Use it to fall back to a default template when a specialized view is absent:
//
//	name := "plans." + plan.Slug
//	if !view.Exists(r, name) {
//		name = "plans.default"
//	}
//
// Exists panics if ctx does not carry an application scope.
func Exists(ctx context.Context, name string) bool {
	return scope.Get[interface{ Views() web.Views }](ctx, "view.Exists").Views().Has(name)
}

// Funcs returns the [template.FuncMap] of built-in view helpers bound to ctx.
// Laravel attaches this map automatically when parsing application templates.
func Funcs(ctx context.Context) template.FuncMap {
	// Each helper reads its context when it's called, so Laravel binds the
	// helpers once to a pooled template that renders for many requests.
	current := viewrequest.Current(ctx)
	choose := func(field string, value, cur any) bool { return chosen(current(), field, value, cur) }

	return template.FuncMap{
		"route": func(name string, params ...any) (string, error) {
			return urls.Route(current(), name, params...)
		},
		"url":    func(path string) string { return urls.To(current(), path) },
		"config": func() *config.Config { return config.From(current()) },

		"vite":      func(entries ...string) (template.HTML, error) { return viteTags(current(), entries) },
		"viteAsset": func(path string) (string, error) { return viteAsset(current(), path) },
		"viteReactRefresh": func() template.HTML {
			ctx := current()
			return vite.From(ctx).ReactRefresh(ctx)
		},
		"vendorAsset": func(namespace, name string) string { return VendorAsset(current(), namespace, name) },
		"cspNonce":    func() string { return vite.CSPNonce(current()) },
		"head":        func(title ...string) (template.HTML, error) { return headTags(current(), title) },

		"csrfField":   func() template.HTML { return csrfField(current()) },
		"csrfToken":   func() string { return csrfToken(current()) },
		"methodField": methodField,
		"old":         func(field string, fallback ...any) string { return old(current(), field, fallback...) },
		"selected":    choose,
		"checked":     choose,
		"error":       func(field string, bag ...string) string { return firstError(current(), field, bag...) },
		"errors":      func(bag ...string) validation.Errors { return fieldErrors(current(), bag...) },

		"session": func(key string) any { return sessionValue(current(), key) },
		"shared":  func(key string) any { return shared(current())[key] },
		"feature": func(name string, scopes ...any) (any, error) { return featureValue(current(), name, scopes...) },
		"user":    func() any { return user(current()) },
		"auth":    func() bool { return loggedIn(current()) },
		"guest":   func() bool { return !loggedIn(current()) },
		"can":     func(ability any) (bool, error) { return can(current(), ability) },
		"cannot": func(ability any) (bool, error) {
			allowed, err := can(current(), ability)
			return !allowed, err
		},

		"merge":     merge,
		"json":      toJSON,
		"pageLinks": pageLinks,
		"mso":       mso,
		"isText":    func() bool { return mail.IsText(current()) },

		"upper":            caseOf(strings.ToUpper),
		"lower":            caseOf(strings.ToLower),
		"title":            caseOf(str.Title),
		"date":             formatDate,
		"forHumans":        func(t any) (string, error) { return forHumans(current(), t, false) },
		"compactForHumans": func(t any) (string, error) { return forHumans(current(), t, true) },
		"now":              func() time.Time { return date.Now(current()) },
		"default":          fallback,
		"round":            round,
		"dump":             func(value any) template.HTML { return dump(current(), value) },

		"list":    func(items ...any) []any { return items },
		"join":    join,
		"first":   first,
		"last":    last,
		"sort":    sortList,
		"reverse": reverse,
		"unique":  unique,
		"pluck":   pluck,
		"groupBy": groupBy,
		"batch":   batch,
		"sum":     sum,
		"min":     func(args ...any) (any, error) { return extreme(-1, args) },
		"max":     func(args ...any) (any, error) { return extreme(1, args) },
		"seq":     seq,
	}
}

type sharedKey struct{}

// Share returns a copy of r carrying value under key so views rendered for
// that request can read it with the shared template helper, such as displaying
// the current team in a layout. Call Share in middleware and pass the returned
// request to next:
//
//	return next(view.Share(r, "team", team))
//
// Templates read the value with {{with shared "team"}}{{.Name}}{{end}}. Calling
// shared with a key that was not shared returns nil.
func Share(r *web.Request, key string, value any) *web.Request {
	values := map[string]any{}
	maps.Copy(values, shared(r))
	values[key] = value

	return r.WithContext(context.WithValue(r.Context(), sharedKey{}, values))
}

func shared(ctx context.Context) map[string]any {
	values, _ := ctx.Value(sharedKey{}).(map[string]any)

	return values
}

// request returns the request ctx renders a view for. Its panic reaches the
// template as the error of the function the view called, which names it.
func request(ctx context.Context) *web.Request {
	r, ok := viewrequest.From(ctx).(*web.Request)
	if !ok {
		panic("view: the function needs the request, but the view isn't rendering for one: render it with web.View, or view.Render with the request, and leave it out of mail views")
	}

	return r
}

func sessionValue(ctx context.Context, key string) any {
	r := request(ctx)
	if !r.HasSession() {
		return nil
	}
	value, _ := r.Session().Value[any](key)

	return value
}

func headTags(ctx context.Context, title []string) (template.HTML, error) {
	request(ctx)
	var above []head.Head
	if len(title) > 0 {
		above = append(above, head.Head{Title: title[0]})
	}
	tags, err := head.Render(ctx, above...)

	return template.HTML(tags), err
}
