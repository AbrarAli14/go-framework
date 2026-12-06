package web

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"go.laravel.com/head"
	"go.laravel.com/internal/reason"
	"go.laravel.com/internal/reload"
	"go.laravel.com/internal/viewrequest"
	"go.laravel.com/session"
	"go.laravel.com/validation"
)

// Views renders HTML templates by dot-separated name, such as "posts.show" for
// resources/views/posts/show.html.
type Views interface {
	// Has reports whether a view named name exists.
	Has(name string) bool
	// Render writes the rendered view named name with data to w. When
	// fragments are given, it renders only those {{define}} blocks.
	Render(ctx context.Context, w io.Writer, name string, data any, fragments ...string) error
}

// View returns an HTML [*Response] that renders the named view
// (resources/views/<name>.html) with data:
//
//	return web.View("posts.create", tags)
//
// The view renders immediately after the handler returns, before outer route
// middleware runs, with the request context attached so template helpers such
// as csrfField and old can inspect the request. A rendering error turns the
// response into a 500 Internal Server Error.
func View(name string, data any) *Response {
	res := HTML("")
	view := &renderedView{name: name, data: data}
	res.view = view

	return res.Then(func(r *Request, res *Response) error {
		view.ctx, view.views = r.viewContext(), r.state.kernel.views()
		if invalid := view.errors; invalid != nil {
			view.ctx = viewrequest.WithErrors(view.ctx, cmp.Or(invalid.Bag, r.errorBag(), session.DefaultBag), invalid.Fields)
		}
		// A test renders the view again after the session has dropped its
		// flash data, so it renders with the session as it is now.
		if r.state.captured != nil && r.HasSession() {
			current := r.Session()
			view.session = session.New(current.ID(), current.Encode())
		}
		r.state.view = view

		var err error
		res.Body, err = view.render(name, data)

		return err
	})
}

// Fragment restricts a [View] response to render only the named {{define}}
// blocks, such as a form fragment swapped in place after a failed submission.
// Unknown block names render nothing. Fragment has no effect on non-view
// responses.
func (res *Response) Fragment(names ...string) *Response {
	if res.view != nil {
		res.view.fragments = append(res.view.fragments, names...)
	}

	return res
}

// WithError attaches a validation error message for field to res.
//
// On a view response, template error helpers (error and errors) read directly
// from the attached errors instead of session flash data. On any other response
// (such as a redirect), WithError flashes the error to the session for the next
// request, matching [Response.With] and [Response.WithInput]:
//
//	return web.Back().WithError("coupon", "That coupon has expired.").WithInput()
//
// Chaining WithError or combining it with [Response.WithErrors] accumulates
// each error in order.
func (res *Response) WithError(field, message string) *Response {
	return res.WithErrors(&InputError{
		Fields: validation.Errors{{Field: field, Messages: []string{message}}},
	})
}

// WithErrors attaches validation errors from invalid to res.
//
// On a view response, template error helpers (error and errors) read directly
// from invalid instead of session flash data, useful when re-rendering a form
// fragment in place rather than redirecting:
//
//	form, err := r.Validate[StorePost]()
//	if err != nil {
//		invalid, ok := errors.AsType[*web.InputError](err)
//		if !ok {
//			return web.Fail(err)
//		}
//		return web.View("posts.create", form).Fragment("form").WithErrors(invalid).
//			WithStatus(http.StatusUnprocessableEntity)
//	}
//
// On any other response (such as a redirect to a custom destination),
// WithErrors flashes the errors to the session for the next request, matching
// [Response.With] and [Response.WithInput]:
//
//	return web.Redirect("/cart").WithErrors(invalid).WithInput()
//
// Chaining WithErrors or combining it with [Response.WithError] accumulates
// errors in the same bag in order.
func (res *Response) WithErrors(invalid *InputError) *Response {
	if invalid == nil {
		return res
	}
	if res.view != nil {
		// Errors for another bag replace the ones attached so far.
		attached := res.view.errors
		if attached == nil || invalid.Bag != "" && attached.Bag != "" && attached.Bag != invalid.Bag {
			res.view.errors = &InputError{Bag: invalid.Bag}
		} else if invalid.Bag != "" {
			attached.Bag = invalid.Bag
		}
		mergeValidationErrors(&res.view.errors.Fields, invalid.Fields)
		return res
	}

	copied := &InputError{Bag: invalid.Bag}
	mergeValidationErrors(&copied.Fields, invalid.Fields)
	first := len(res.errors) == 0
	res.errors = append(res.errors, copied)
	if !first {
		return res
	}

	return res.Then(func(r *Request, res *Response) error {
		if !r.HasSession() {
			r.state.kernel.logger().WarnContext(r.Context(), "validation errors flashed with a response were dropped, since the route has no session; flash data needs the StartSession middleware")
			return nil
		}
		var bagOrder []string
		byBag := make(map[string]validation.Errors, len(res.errors))
		for _, entry := range res.errors {
			bag := cmp.Or(entry.Bag, r.errorBag(), session.DefaultBag)
			if _, seen := byBag[bag]; !seen {
				bagOrder = append(bagOrder, bag)
			}
			fields := byBag[bag]
			mergeValidationErrors(&fields, entry.Fields)
			byBag[bag] = fields
		}
		for _, bag := range bagOrder {
			r.Session().FlashErrors(bag, byBag[bag])
		}

		return nil
	})
}

func mergeValidationErrors(dst *validation.Errors, src validation.Errors) {
	for field, messages := range src.All() {
		for _, message := range messages {
			dst.Add(field, message)
		}
	}
}

// renderedView is what a view response renders, and how the request
// rendered it: with the context the handler and its middleware gave the
// request, and the fragments asked for.
type renderedView struct {
	name      string
	data      any
	fragments []string
	errors    *InputError

	ctx   context.Context
	views Views
	// session is a copy of the session when the view rendered, kept for
	// requests that a test captured.
	session *session.Session
}

func (v *renderedView) render(name string, data any) ([]byte, error) {
	var html bytes.Buffer
	err := v.views.Render(v.ctx, &html, name, data, v.fragments...)

	return html.Bytes(), err
}

// ErrNoView is returned by [Request.Rerender] when the request did not render
// a view.
var ErrNoView = errors.New("web: the request rendered no view")

// Rerender renders name with data using the same request context, session
// snapshot, and fragment list as the original view render. Tests use Rerender
// after a response completes to compare rendered HTML against expectations. It
// returns [ErrNoView] if the request did not render a view.
func (r *Request) Rerender(name string, data any) ([]byte, error) {
	if r.state.view == nil {
		return nil, ErrNoView
	}
	view := *r.state.view
	view.ctx = context.WithoutCancel(view.ctx)
	if view.session != nil {
		st := *r.state
		st.session = view.session
		view.ctx = viewrequest.With(view.ctx, &Request{Request: r.Request, state: &st})
	}

	return view.render(name, data)
}

// RenderedView returns the view name and template data passed to [View] during
// this request. It returns ok == false if the request did not render a view.
func (r *Request) RenderedView() (name string, data any, ok bool) {
	if r.state.view == nil {
		return "", nil, false
	}

	return r.state.view.name, r.state.view.data, true
}

// Partial identifies a view template and data to render as an HTML fragment,
// such as the payload of a server-sent [Event].
type Partial struct {
	// View is the dot-separated view name, such as "posts.row".
	View string
	// Data is the template data passed to View.
	Data any
}

// renderView renders a view with the request's helpers and returns its
// HTML.
func (r *Request) renderView(name string, data any) ([]byte, error) {
	return (&renderedView{ctx: r.viewContext(), views: r.state.kernel.views()}).render(name, data)
}

// viewContext returns the request's context, carrying the request for the
// helpers in package view.
func (r *Request) viewContext() context.Context {
	return viewrequest.With(r.Context(), r)
}

// ErrorPage is the template data passed to custom error views (errors.<status>,
// errors.4xx, or errors.5xx).
type ErrorPage struct {
	// Status is the HTTP status code, such as 404.
	Status int
	// Title is the status's reason phrase, such as "Not Found".
	Title string
	// Message is what the page shows: the status's reason phrase, such as
	// "Not Found", or for a 403 the error's message, such as a policy's
	// denial.
	Message string
}

// errorView renders the application's view for an error status, or
// returns nil when it has none for the status or the view fails. The view
// for a 404 is errors.404, and errors.4xx and errors.5xx stand in for the
// statuses without a view of their own.
func (k *Kernel) errorView(r *Request, status int, message string) *Response {
	views := k.views()
	name := fmt.Sprintf("errors.%d", status)
	if !views.Has(name) {
		name = fmt.Sprintf("errors.%dxx", status/100)
		if !views.Has(name) {
			return nil
		}
	}

	head.ErrorPage(r, status)
	res := View(name, ErrorPage{Status: status, Title: reason.Phrase(status), Message: message})
	if err := res.finish(r); err != nil {
		k.logger().ErrorContext(r.Context(), "the error view failed, so the built-in page was shown", "status", status, "error", err)
		return nil
	}

	return res.WithStatus(status)
}

// views returns the application's views, or none for a kernel without.
func (k *Kernel) views() Views {
	if k.Views == nil {
		return noViews{}
	}

	return k.Views
}

// noViews are the views of a kernel that has none.
type noViews struct{}

func (noViews) Has(string) bool { return false }

func (noViews) Render(_ context.Context, _ io.Writer, name string, _ any, _ ...string) error {
	return fmt.Errorf("web: there's no view named %s, because the kernel has no views: set its Views", name)
}

// isReloadStream reports whether r asks for the stream that reloads pages
// during development, which debug mode serves.
func (k *Kernel) isReloadStream(r *http.Request) bool {
	return k.config().App.Debug && r.Method == http.MethodGet && r.URL.Path == reload.Path
}

// reloadStream sends the application's version when the page connects,
// and again whenever a view changes, until the page leaves or the server
// stops. A page rendered at another version reloads.
func (k *Kernel) reloadStream(r *Request) *Response {
	return Events(func(yield func(Event) bool) {
		for version := range reload.Versions(r, k.config().App.BasePath) {
			if !yield(Event{Name: "version", Data: version}) {
				return
			}
		}
	})
}
