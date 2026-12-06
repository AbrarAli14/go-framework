package workflow

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

const (
	// RouteName is the name of the built-in resume route mounted at
	// /_workflow/resume by [Routes].
	RouteName  = "workflow.resume"
	resumePath = "/_workflow/resume"
	tokenParam = "workflow_token"
	valueParam = "workflow_value"
)

// URLOption configures a signed URL created by [ResumeURL] or [WebhookURL].
type URLOption func(o *urlOptions)

type urlOptions struct {
	expires time.Time
	within  time.Duration
	route   string
	params  []any
}

// Expires sets a resume URL to expire after duration d.
func Expires(d time.Duration) URLOption {
	return func(o *urlOptions) { o.within, o.expires = d, time.Time{} }
}

// ExpiresAt sets a resume URL to expire at time t.
func ExpiresAt(t time.Time) URLOption {
	return func(o *urlOptions) { o.expires, o.within = t, 0 }
}

// Through targets a named application route instead of the default
// /_workflow/resume endpoint, passing any route parameters in the same format
// as urls.Route. The target handler calls [Accept] to verify the signature and
// resume the run after the route's middleware (such as authentication) runs.
func Through(route string, params ...any) URLOption {
	return func(o *urlOptions) { o.route, o.params = route, params }
}

// ResumeURL creates a signed URL that resumes the run that owns token with
// value when requested via GET or POST, such as an approval link in an email:
//
//	link, err := workflow.ResumeURL(ctx, Decision(o.ExpenseID), Approved, workflow.Expires(3*24*time.Hour))
//
// ResumeURL is pure and records nothing in the journal, so re-running a step
// that builds a URL is safe. The built-in route responds with 202 Accepted, or
// with 404 Not Found when no unfinished run owns the token, so a webhook
// sender retries. Because the signature proves only that your application
// issued the URL and not who opened it, anyone with the link (including email
// link scanners) can trigger it. For sensitive actions, pass [Through]
// pointing at an authenticated route, or link to a page whose form submits to
// [Resume].
func ResumeURL[T any](ctx context.Context, token Token[T], value T, options ...URLOption) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("workflow: the value for the token `%s` couldn't be encoded: %w", token, err)
	}

	return signURL(ctx, string(token), string(encoded), options)
}

// WebhookURL creates a signed URL that resumes the run that owns token using
// the JSON body that an external service POSTs to it:
//
//	callback, err := workflow.WebhookURL(ctx, Scan(o.ExpenseID))
//
// An empty body resumes the run with JSON null, while invalid JSON returns 400
// without resuming anything. The run decodes the body as T, failing if
// decoding fails. Because anyone with the URL can post any JSON body, use a
// type that matches the sender's payload or pass [Through] with a handler that
// calls [Accept] to validate the payload before resuming.
func WebhookURL[T any](ctx context.Context, token Token[T], options ...URLOption) (string, error) {
	return signURL(ctx, string(token), "", options)
}

func signURL(ctx context.Context, token, value string, options []URLOption) (string, error) {
	o := urlOptions{route: RouteName}
	for _, option := range options {
		option(&o)
	}

	// Add the token and value to the route's parameters, which urls reads as
	// one urls.Params or as names and values in pairs.
	params := slices.Clone(o.params)
	if len(params) == 1 {
		if given, ok := params[0].(urls.Params); ok {
			params = nil
			for name, v := range given {
				params = append(params, name, v)
			}
		}
	}
	params = append(params, tokenParam, token)
	if value != "" {
		params = append(params, valueParam, value)
	}

	switch {
	case o.within > 0:
		return urls.TemporarySignedRoute(ctx, o.route, o.within, params...)
	case !o.expires.IsZero():
		return urls.TemporarySignedRouteUntil(ctx, o.route, o.expires, params...)
	}

	return urls.SignedRoute(ctx, o.route, params...)
}

// Accepted holds the decoded value and resume outcome returned by [Accept].
type Accepted[T any] struct {
	// Value is the decoded resume value from the signed URL or webhook body.
	Value T `json:"value"`
	// Outcome reports whether the run that owns the token took the value
	// ([ResumeDelivered]), no unfinished run owns it, such as when someone
	// clicks a link after the run finished ([ResumeNotFound]), or the resume
	// awaits a transaction commit ([ResumeOnCommit]).
	Outcome Resumed `json:"outcome"`
}

// Accept verifies a signed resume or webhook request on a route targeted by
// [Through], resumes the run that owns the token, and returns the decoded
// value:
//
//	func Decided(r *web.Request) *web.Response {
//		resume, err := workflow.Accept[workflows.Decision](r)
//		if err != nil {
//			return web.Fail(err)
//		}
//		if resume.Outcome == workflow.ResumeNotFound {
//			return web.View("expenses.already-decided", nil)
//		}
//
//		return web.View("expenses.decided", map[string]any{"approved": resume.Value == workflows.Approved})
//	}
//
// Accept returns a [*web.Error] without resuming any run when the signature is
// invalid or expired (403), when the request method is HEAD (405), or when the
// URL is not a resume URL or its JSON body cannot decode as T (400).
func Accept[T any](r *web.Request) (Accepted[T], error) {
	var accepted Accepted[T]
	if r.Method == http.MethodHead {
		return accepted, &web.Error{Status: http.StatusMethodNotAllowed, Message: "A HEAD request doesn't resume a workflow."}
	}
	switch err := urls.Verify(r, r.URL); {
	case errors.Is(err, urls.ErrExpired):
		return accepted, &web.Error{Status: http.StatusForbidden, Message: "This link has expired.", Err: err}
	case errors.Is(err, urls.ErrInvalidSignature):
		return accepted, &web.Error{Status: http.StatusForbidden, Message: "Invalid signature.", Err: err}
	case err != nil:
		return accepted, err
	}

	// The signature covers the query as it arrived, so read it raw, before
	// any middleware changed the input.
	query, _ := url.ParseQuery(r.URL.RawQuery)
	token := query.Get(tokenParam)
	if token == "" {
		return accepted, &web.Error{Status: http.StatusBadRequest, Message: "The URL isn't a workflow resume URL."}
	}

	var value jsontext.Value
	if fixed := query[valueParam]; len(fixed) > 0 {
		value = jsontext.Value(fixed[0])
		if err := json.Unmarshal(value, &accepted.Value); err != nil {
			return accepted, fmt.Errorf("workflow: the value of the resume URL doesn't decode as %T: %w", accepted.Value, err)
		}
	} else {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return accepted, err
		}
		value = jsontext.Value("null")
		if len(body) > 0 {
			value = jsontext.Value(body)
			if err := value.Compact(); err != nil {
				return accepted, &web.Error{Status: http.StatusBadRequest, Message: "Invalid JSON body: " + err.Error(), Err: err}
			}
		}
		if err := json.Unmarshal(value, &accepted.Value); err != nil {
			return accepted, &web.Error{Status: http.StatusBadRequest, Message: fmt.Sprintf("The body doesn't decode as %T.", accepted.Value), Err: err}
		}
	}

	outcome, err := from(r, "workflow.Accept").resume(r, token, string(value))
	accepted.Outcome = outcome

	return accepted, err
}

// Routes registers the built-in GET and POST /_workflow/resume endpoint under
// [RouteName]. The laravel package mounts it outside web middleware when
// workflows are configured so external webhooks can POST without CSRF tokens.
func Routes(route *routing.Router) {
	route.Match([]string{http.MethodGet, http.MethodPost}, resumePath, accept).Name(RouteName)
}

func accept(r *web.Request) *web.Response {
	accepted, err := Accept[jsontext.Value](r)
	if err != nil {
		return web.Fail(err)
	}
	if accepted.Outcome == ResumeNotFound {
		return web.NoContent().WithStatus(http.StatusNotFound)
	}

	return web.NoContent().WithStatus(http.StatusAccepted)
}
