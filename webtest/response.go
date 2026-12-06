package webtest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/cookie"
	"go.laravel.com/crypt"
	"go.laravel.com/internal/scope"
	"go.laravel.com/session"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

// Response holds the HTTP response returned by a handler along with any
// redirects followed to reach it. Assertion methods report failures on the
// test and return res for chaining.
type Response struct {
	// Status is the HTTP status code of the final response.
	Status int
	// Header holds the response headers.
	Header http.Header
	// Body is the full response body as a string.
	Body string
	// Request is the [*web.Request] captured by the application (including its
	// route and session), or nil when testing a plain [http.Handler].
	Request *web.Request
	// Cause is the error from which this response was rendered (such as an error
	// passed to [web.Fail]), or nil.
	Cause error
	// Reported holds all errors reported during this request in order,
	// including unhandled server errors and errors passed to Request.Report.
	Reported []error
	// Redirects holds each redirect response the client followed to reach this
	// response, in order, starting with the response to the initial request.
	Redirects []*Response

	// url is the URL of the request the client sent, and referer the page
	// it said it came from.
	url     *url.URL
	referer string
	cookies []*http.Cookie
	client  *Client
	t       testing.TB
}

// sent returns the response to the request the test sent: the first
// redirect the client followed, or this response.
func (res *Response) sent() *Response {
	if len(res.Redirects) > 0 {
		return res.Redirects[0]
	}

	return res
}

// chain returns the redirects the client followed and this response, in
// order.
func (res *Response) chain() []*Response {
	return append(slices.Clip(res.Redirects), res)
}

// redirect returns the method and URL for a followed redirect.
func (res *Response) redirect(method string) (string, *url.URL) {
	switch res.Status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther:
		if method != http.MethodHead {
			method = http.MethodGet
		}
	case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if method != http.MethodGet && method != http.MethodHead {
			return "", nil
		}
	default:
		return "", nil
	}

	raw := res.Header.Get("Location")
	if raw == "" {
		return "", nil
	}
	location, err := res.url.Parse(raw)
	if err != nil || !strings.EqualFold(location.Host, res.url.Host) || (location.Scheme != "http" && location.Scheme != "https") {
		return "", nil
	}
	location.Fragment, location.RawFragment = "", ""

	return method, location
}

// Cookie returns the last [*http.Cookie] set under name by res or any redirect
// followed to reach it, or nil if none was set. Its Value is unescaped and
// decrypted automatically when the route encrypts cookies.
func (res *Response) Cookie(name string) *http.Cookie {
	chain := res.chain()
	for i := len(chain) - 1; i >= 0; i-- {
		if set := chain[i].cookie(name); set != nil {
			return set
		}
	}

	return nil
}

func (res *Response) cookie(name string) *http.Cookie {
	for _, set := range slices.Backward(res.cookies) {
		if set.Name != name {
			continue
		}

		plain := *set
		plain.Value = cookie.Unescape(set.Value)
		if res.Request != nil {
			if app, ok := scope.Find[interface {
				Encrypter() (*crypt.Encrypter, error)
			}](res.Request); ok {
				if encrypter, err := app.Encrypter(); err == nil {
					if value, ok := cookie.Decrypt(encrypter, name, plain.Value); ok {
						plain.Value = value
					}
				}
			}
		}

		return &plain
	}

	return nil
}

// JSON unmarshals the response body as T. It stops the test immediately if the
// body cannot be decoded as T:
//
//	post := client.Get("/api/posts/1").AssertOK().JSON[Post]()
func (res *Response) JSON[T any]() T {
	res.t.Helper()

	var value T
	if err := json.Unmarshal([]byte(res.Body), &value); err != nil {
		res.fail("the body doesn't decode into %s: %v", reflect.TypeFor[T](), err)
		res.t.FailNow()
	}

	return value
}

// AssertStatus fails the test unless the final response has HTTP status code
// status, and returns res for chaining. To assert on a redirect response, use
// [Response.AssertRedirect] or send the request with
// [Client.WithoutRedirects].
func (res *Response) AssertStatus(status int) *Response {
	res.t.Helper()

	switch {
	case res.Status == status:
	case status >= 300 && status < 400 && len(res.Redirects) > 0:
		res.fail("want status %d %s, but the client followed the redirect: check it with AssertRedirect, or send the request with client.WithoutRedirects()", status, http.StatusText(status))
	default:
		res.fail("want status %d %s", status, http.StatusText(status))
	}

	return res
}

// AssertOK fails the test unless the response status is 200 OK, and returns
// res for chaining.
func (res *Response) AssertOK() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusOK)
}

// AssertCreated fails the test unless the response status is 201 Created, and
// returns res for chaining.
func (res *Response) AssertCreated() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusCreated)
}

// AssertNoContent fails the test unless the response status is 204 No Content
// with an empty body, and returns res for chaining.
func (res *Response) AssertNoContent() *Response {
	res.t.Helper()

	if res.Status != http.StatusNoContent || res.Body != "" {
		res.fail("want status 204 No Content with an empty body")
	}

	return res
}

// AssertUnauthorized fails the test unless the response status is 401
// Unauthorized, and returns res for chaining.
func (res *Response) AssertUnauthorized() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusUnauthorized)
}

// AssertForbidden fails the test unless the response status is 403 Forbidden,
// and returns res for chaining.
func (res *Response) AssertForbidden() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusForbidden)
}

// AssertNotFound fails the test unless the response status is 404 Not Found,
// and returns res for chaining.
func (res *Response) AssertNotFound() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusNotFound)
}

// AssertAccepted fails the test unless the response status is 202 Accepted,
// and returns res for chaining.
func (res *Response) AssertAccepted() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusAccepted)
}

// AssertMovedPermanently fails the test unless the response status is 301
// Moved Permanently, and returns res for chaining.
func (res *Response) AssertMovedPermanently() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusMovedPermanently)
}

// AssertFound fails the test unless the response status is 302 Found (the
// status returned by [web.Redirect]), and returns res for chaining.
func (res *Response) AssertFound() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusFound)
}

// AssertNotModified fails the test unless the response status is 304 Not
// Modified, and returns res for chaining.
func (res *Response) AssertNotModified() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusNotModified)
}

// AssertTemporaryRedirect fails the test unless the response status is 307
// Temporary Redirect, and returns res for chaining.
func (res *Response) AssertTemporaryRedirect() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusTemporaryRedirect)
}

// AssertPermanentRedirect fails the test unless the response status is 308
// Permanent Redirect, and returns res for chaining.
func (res *Response) AssertPermanentRedirect() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusPermanentRedirect)
}

// AssertBadRequest fails the test unless the response status is 400 Bad
// Request, and returns res for chaining.
func (res *Response) AssertBadRequest() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusBadRequest)
}

// AssertPaymentRequired fails the test unless the response status is 402
// Payment Required, and returns res for chaining.
func (res *Response) AssertPaymentRequired() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusPaymentRequired)
}

// AssertMethodNotAllowed fails the test unless the response status is 405
// Method Not Allowed, and returns res for chaining.
func (res *Response) AssertMethodNotAllowed() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusMethodNotAllowed)
}

// AssertNotAcceptable fails the test unless the response status is 406 Not
// Acceptable, and returns res for chaining.
func (res *Response) AssertNotAcceptable() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusNotAcceptable)
}

// AssertRequestTimeout fails the test unless the response status is 408
// Request Timeout, and returns res for chaining.
func (res *Response) AssertRequestTimeout() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusRequestTimeout)
}

// AssertConflict fails the test unless the response status is 409 Conflict,
// and returns res for chaining.
func (res *Response) AssertConflict() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusConflict)
}

// AssertGone fails the test unless the response status is 410 Gone, and
// returns res for chaining.
func (res *Response) AssertGone() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusGone)
}

// AssertUnsupportedMediaType fails the test unless the response status is 415
// Unsupported Media Type, and returns res for chaining.
func (res *Response) AssertUnsupportedMediaType() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusUnsupportedMediaType)
}

// AssertUnprocessable fails the test unless the response status is 422
// Unprocessable Entity, and returns res for chaining.
func (res *Response) AssertUnprocessable() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusUnprocessableEntity)
}

// AssertFailedDependency fails the test unless the response status is 424
// Failed Dependency, and returns res for chaining.
func (res *Response) AssertFailedDependency() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusFailedDependency)
}

// AssertTooManyRequests fails the test unless the response status is 429 Too
// Many Requests, and returns res for chaining.
func (res *Response) AssertTooManyRequests() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusTooManyRequests)
}

// AssertInternalServerError fails the test unless the response status is 500
// Internal Server Error, and returns res for chaining.
func (res *Response) AssertInternalServerError() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusInternalServerError)
}

// AssertServiceUnavailable fails the test unless the response status is 503
// Service Unavailable, and returns res for chaining.
func (res *Response) AssertServiceUnavailable() *Response {
	res.t.Helper()

	return res.AssertStatus(http.StatusServiceUnavailable)
}

// AssertSuccessful fails the test unless the response has any 2xx status code,
// and returns res for chaining.
func (res *Response) AssertSuccessful() *Response {
	res.t.Helper()

	return res.assertStatusClass(2, "a successful status, 2xx")
}

// AssertClientError fails the test unless the response has any 4xx status
// code, and returns res for chaining.
func (res *Response) AssertClientError() *Response {
	res.t.Helper()

	return res.assertStatusClass(4, "a client error, 4xx")
}

// AssertServerError fails the test unless the response has any 5xx status
// code, and returns res for chaining. To assert specifically on 500 Internal
// Server Error, use [Response.AssertInternalServerError].
func (res *Response) AssertServerError() *Response {
	res.t.Helper()

	return res.assertStatusClass(5, "a server error, 5xx")
}

func (res *Response) assertStatusClass(class int, want string) *Response {
	res.t.Helper()

	if res.Status/100 != class {
		res.fail("want %s", want)
	}

	return res
}

// AssertRedirect fails the test unless the initial request redirected to
// location (a path such as "/dashboard" or a full URL), and returns res for
// chaining. A path matches redirects to that path on any host. Because res is
// the final response after following redirects, subsequent chained assertions
// inspect the destination page.
func (res *Response) AssertRedirect(location string) *Response {
	res.t.Helper()

	if location == "" {
		res.fail("AssertRedirect needs the location to expect: for a location you can't predict, such as one with a generated ID, use AssertRedirectContains with the part you can, or AssertRedirectToRoute")
		return res
	}
	sent := res.sent()
	got := sent.Header.Get("Location")
	if !sent.isRedirect() || (got != location && pathOf(got) != location) {
		res.fail("want a redirect to %s", location)
	}

	return res
}

// AssertRedirectContains fails the test unless the initial request redirected
// to a Location header containing text (such as a query parameter), and
// returns res for chaining.
func (res *Response) AssertRedirectContains(text string) *Response {
	res.t.Helper()

	if sent := res.sent(); !sent.isRedirect() || !strings.Contains(sent.Header.Get("Location"), text) {
		res.fail("want a redirect to a location that contains %q", text)
	}

	return res
}

// AssertRedirectToRoute fails the test unless the initial request redirected
// to the URL of named route name formatted with params via [urls.Route], and
// returns res for chaining:
//
//	client.Post("/posts", form).AssertRedirectToRoute("posts.show", "post", 1)
func (res *Response) AssertRedirectToRoute(name string, params ...any) *Response {
	res.t.Helper()

	want, ok := res.routeURL(name, params)
	if ok && !res.redirectsTo(want) {
		res.fail("want a redirect to %s, the route %q", want, name)
	}

	return res
}

// AssertRedirectToSignedRoute fails the test unless the initial request
// redirected to a valid, unexpired signed URL for named route name with params
// (created by [urls.SignedRoute] or [urls.TemporarySignedRoute]), and returns
// res for chaining.
func (res *Response) AssertRedirectToSignedRoute(name string, params ...any) *Response {
	res.t.Helper()

	want, ok := res.routeURL(name, params)
	if !ok {
		return res
	}
	sent := res.sent()
	location, err := url.Parse(res.resolve(sent.Header.Get("Location")))
	if !sent.isRedirect() || err != nil {
		res.fail("want a redirect to a signed URL of the route %q", name)
		return res
	}
	if err := urls.Verify(sent.Request, location); err != nil {
		res.fail("want a redirect to a signed URL of the route %q, but its signature fails: %v", name, err)
		return res
	}

	var kept []string
	for pair := range strings.SplitSeq(location.RawQuery, "&") {
		if key, _, _ := strings.Cut(pair, "="); pair != "" && key != "expires" && key != "signature" {
			kept = append(kept, pair)
		}
	}
	location.RawQuery = strings.Join(kept, "&")
	if location.String() != res.resolve(want) {
		res.fail("want a redirect to a signed URL of %s, the route %q", want, name)
	}

	return res
}

// routeURL returns the URL of the named route, as the request the test sent
// would build it.
func (res *Response) routeURL(name string, params []any) (string, bool) {
	res.t.Helper()

	sent := res.sent()
	if sent.Request == nil {
		res.fail("the handler isn't an application, so it has no route %q", name)
		return "", false
	}
	link, err := urls.Route(sent.Request, name, params...)
	if err != nil {
		res.fail("the URL of the route %q can't be built: %v", name, err)
		return "", false
	}

	return link, true
}

// AssertRedirectBack fails the test unless the initial request redirected back
// to its Referer URL (as [web.Back] does), and returns res for chaining. Send
// the request with [Client.From] to set the referring page:
//
//	client.From("/profile/edit").Post("/profile", form).AssertRedirectBack()
func (res *Response) AssertRedirectBack() *Response {
	res.t.Helper()

	switch from := res.sent().referer; {
	case from == "":
		res.fail(`the request didn't say which page it came from: send it from the page, as in client.From("/profile/edit").Post("/profile", form)`)
	case !res.redirectsTo(from):
		res.fail("want a redirect back to %s", from)
	}

	return res
}

// AssertRedirectBackWithErrors combines [Response.AssertRedirectBack] and
// [Response.AssertInvalid] for fields, and returns res for chaining.
func (res *Response) AssertRedirectBackWithErrors(fields ...string) *Response {
	res.t.Helper()

	return res.AssertRedirectBack().AssertInvalid(fields...)
}

// AssertRedirectBackWithoutErrors combines [Response.AssertRedirectBack] and
// [Response.AssertValid], and returns res for chaining.
func (res *Response) AssertRedirectBackWithoutErrors() *Response {
	res.t.Helper()

	return res.AssertRedirectBack().AssertValid()
}

// redirectsTo reports whether the request the test sent redirected to
// location, comparing them as URLs that the request's own URL resolves.
func (res *Response) redirectsTo(location string) bool {
	sent := res.sent()

	return sent.isRedirect() && res.resolve(sent.Header.Get("Location")) == res.resolve(location)
}

// resolve returns location as a whole URL, resolved against the URL of the
// request the test sent, as a browser resolves a redirect.
func (res *Response) resolve(location string) string {
	parsed, err := url.Parse(location)
	if err != nil {
		return location
	}

	return res.sent().url.ResolveReference(parsed).String()
}

func pathOf(location string) string {
	parsed, err := url.Parse(location)
	if err != nil {
		return location
	}
	if parsed.Host != "" && parsed.Path == "" {
		parsed.Path = "/"
	}
	parsed.Scheme, parsed.Host = "", ""

	return parsed.String()
}

// AssertInvalid fails the test unless validation failed with at least one
// error for each field in fields, and returns res for chaining. It reads
// errors from a 422 JSON response body or from the default session error bag
// flashed on a redirect.
func (res *Response) AssertInvalid(fields ...string) *Response {
	res.t.Helper()

	return res.AssertInvalidIn("", fields...)
}

// AssertInvalidIn behaves like [Response.AssertInvalid] for forms that store
// errors in a named session error bag via r.ValidateIn, and returns res for
// chaining. For 422 JSON responses (which do not name a bag), it checks the
// JSON errors directly.
func (res *Response) AssertInvalidIn(bag string, fields ...string) *Response {
	res.t.Helper()

	errors := res.validationErrors(bag)
	var missing []string
	for _, field := range fields {
		if len(errors[field]) == 0 {
			missing = append(missing, field)
		}
	}
	switch {
	case len(errors) == 0:
		res.fail("validation didn't fail")
	case len(missing) > 0:
		res.fail("validation has no error for %q", missing)
	}

	return res
}

// AssertInvalidMessage fails the test unless validation failed with an error
// for field whose message contains text (from a 422 JSON response or the
// default session error bag), and returns res for chaining.
func (res *Response) AssertInvalidMessage(field, text string) *Response {
	res.t.Helper()

	return res.AssertInvalidMessageIn("", field, text)
}

// AssertInvalidMessageIn behaves like [Response.AssertInvalidMessage] for a
// named session error bag created with r.ValidateIn, and returns res for
// chaining.
func (res *Response) AssertInvalidMessageIn(bag, field, text string) *Response {
	res.t.Helper()

	if !slices.ContainsFunc(res.validationErrors(bag)[field], func(message string) bool { return strings.Contains(message, text) }) {
		res.fail("no error for %q contains %q", field, text)
	}

	return res
}

// AssertValid fails the test if validation reported errors in the default
// error bag (or in a 422 JSON response), and returns res for chaining. When
// fields are given, it checks only that none of those fields has an error;
// when omitted, it asserts that there are no validation errors at all. For a
// named error bag, use [Response.AssertValidIn].
func (res *Response) AssertValid(fields ...string) *Response {
	res.t.Helper()

	return res.AssertValidIn("", fields...)
}

// AssertValidIn behaves like [Response.AssertValid] for a named session error
// bag created with r.ValidateIn, and returns res for chaining.
func (res *Response) AssertValidIn(bag string, fields ...string) *Response {
	res.t.Helper()

	errors := res.validationErrors(bag)
	var invalid []string
	for _, field := range fields {
		if len(errors[field]) > 0 {
			invalid = append(invalid, field)
		}
	}
	switch {
	case res.Status == http.StatusUnprocessableEntity && len(errors) == 0:
		res.fail("validation failed with a 422 that has no JSON errors")
	case len(fields) == 0 && len(errors) > 0:
		res.fail("want validation to pass")
	case len(invalid) > 0:
		res.fail("validation has errors for %q", invalid)
	}

	return res
}

// validationErrors returns the errors of a failed validation, from a 422's
// JSON or from the bag's errors in the session after a redirect.
func (res *Response) validationErrors(bag string) map[string][]string {
	if res.Status == http.StatusUnprocessableEntity {
		var body struct {
			Errors map[string][]string `json:"errors"`
		}
		json.Unmarshal([]byte(res.Body), &body)
		return body.Errors
	}
	if sent := res.sent(); sent.isRedirect() && sent.Request != nil && sent.Request.HasSession() {
		return maps.Collect(sent.Request.Session().Errors(bag).All())
	}

	return nil
}

func (res *Response) isRedirect() bool {
	return res.Status >= 300 && res.Status < 400
}

// AssertHeader fails the test unless header key equals value, and returns res
// for chaining.
func (res *Response) AssertHeader(key, value string) *Response {
	res.t.Helper()

	if got := res.Header.Get(key); got != value {
		res.fail("header %s is %q, want %q", key, got, value)
	}

	return res
}

// AssertHeaderMissing fails the test if header key is present on the response,
// and returns res for chaining.
func (res *Response) AssertHeaderMissing(key string) *Response {
	res.t.Helper()

	if values := res.Header.Values(key); len(values) > 0 {
		res.fail("header %s is %q, want it missing", key, values)
	}

	return res
}

// AssertHeaderPresent fails the test unless header key is present on the
// response with any value, and returns res for chaining.
func (res *Response) AssertHeaderPresent(key string) *Response {
	res.t.Helper()

	if len(res.Header.Values(key)) == 0 {
		res.fail("want the header %s", key)
	}

	return res
}

// AssertHeaderContains fails the test unless header key's value contains text
// (such as "charset=utf-8" in Content-Type), and returns res for chaining.
func (res *Response) AssertHeaderContains(key, text string) *Response {
	res.t.Helper()

	if got := res.Header.Get(key); !strings.Contains(got, text) {
		res.fail("header %s is %q, want it to contain %q", key, got, text)
	}

	return res
}

// AssertDownload fails the test unless the response sends a file attachment
// named name (as [web.Download] and [web.StreamDownload] do via
// Content-Disposition), and returns res for chaining.
func (res *Response) AssertDownload(name string) *Response {
	res.t.Helper()

	disposition := res.Header.Get("Content-Disposition")
	kind, params, err := mime.ParseMediaType(disposition)
	switch {
	case disposition == "":
		res.fail("want a download of %q, but the response has no Content-Disposition header", name)
	case err != nil || kind != "attachment":
		res.fail("want a download of %q, but the Content-Disposition is %q", name, disposition)
	case params["filename"] != name:
		res.fail("want a download of %q, but it downloads %q", name, params["filename"])
	}

	return res
}

// AssertError fails the test unless res or a redirect followed to reach it was
// rendered from an error matching target according to [errors.Is], and returns
// res for chaining:
//
//	client.Post("/checkout", form).AssertStatus(402).AssertError(billing.ErrCardDeclined)
//
// To match by error type and inspect fields, use [Response.AssertErrorWhere]
// or call [errors.AsType] on Cause.
func (res *Response) AssertError(target error) *Response {
	res.t.Helper()

	if !slices.ContainsFunc(res.chain(), func(hop *Response) bool { return errors.Is(hop.Cause, target) }) {
		res.fail("the response was rendered from %s, want %v", describeError(res.sent().Cause), target)
	}

	return res
}

// AssertReported fails the test unless the request or a redirect followed to
// reach it reported an error matching target according to [errors.Is]
// (including errors passed to Request.Report), and returns res for chaining.
func (res *Response) AssertReported(target error) *Response {
	res.t.Helper()

	reported := res.reported()
	if !slices.ContainsFunc(reported, func(err error) bool { return errors.Is(err, target) }) {
		res.fail("the request reported %s, want %v among them", describeErrors(reported), target)
	}

	return res
}

// AssertErrorWhere fails the test unless res or a redirect followed to reach
// it was rendered from an error matching type E via [errors.AsType] that
// satisfies check, and returns res for chaining:
//
//	res.AssertErrorWhere(func(err *billing.DeclinedError) bool { return err.Reason == "insufficient funds" })
func (res *Response) AssertErrorWhere[E error](check func(E) bool) *Response {
	res.t.Helper()

	var found []E
	for _, hop := range res.chain() {
		if err, ok := errors.AsType[E](hop.Cause); ok {
			found = append(found, err)
		}
	}
	switch {
	case len(found) == 0:
		res.fail("the response was rendered from %s, want a %s", describeError(res.sent().Cause), reflect.TypeFor[E]())
	case !slices.ContainsFunc(found, check):
		res.fail("the response was rendered from %s, which fails the check", describeError(found[0]))
	}

	return res
}

// AssertReportedWhere fails the test unless the request or a redirect followed
// to reach it reported an error matching type E via [errors.AsType] that
// satisfies check, and returns res for chaining:
//
//	res.AssertReportedWhere(func(err *httpclient.StatusError) bool { return err.Response.Status == 502 })
func (res *Response) AssertReportedWhere[E error](check func(E) bool) *Response {
	res.t.Helper()

	reported := res.reported()
	var found []E
	for _, item := range reported {
		if err, ok := errors.AsType[E](item); ok {
			found = append(found, err)
		}
	}
	switch {
	case len(found) == 0:
		res.fail("the request reported %s, want a reported %s", describeErrors(reported), reflect.TypeFor[E]())
	case !slices.ContainsFunc(found, check):
		res.fail("the request reported %s, which fails the check", describeError(found[0]))
	}

	return res
}

// AssertNotReported fails the test if the request or any redirect followed to
// reach it reported an error matching target according to [errors.Is], and
// returns res for chaining. Unrelated reported errors are allowed.
func (res *Response) AssertNotReported(target error) *Response {
	res.t.Helper()

	reported := res.reported()
	if i := slices.IndexFunc(reported, func(err error) bool { return errors.Is(err, target) }); i >= 0 {
		res.fail("the request reported %s, want no %v", describeError(reported[i]), target)
	}

	return res
}

// AssertNothingReported fails the test if the request or any redirect followed
// to reach it reported any error, and returns res for chaining.
func (res *Response) AssertNothingReported() *Response {
	res.t.Helper()

	if reported := res.reported(); len(reported) > 0 {
		res.fail("the request reported %s, want none", describeErrors(reported))
	}

	return res
}

// reported returns the errors that the request and the redirects the client
// followed reported, in order.
func (res *Response) reported() []error {
	var reported []error
	for _, hop := range res.chain() {
		reported = append(reported, hop.Reported...)
	}

	return reported
}

func describeError(err error) string {
	if err == nil {
		return "no error"
	}

	return fmt.Sprintf("%T %q", err, err.Error())
}

func describeErrors(errs []error) string {
	if len(errs) == 0 {
		return "no errors"
	}
	described := make([]string, len(errs))
	for i, err := range errs {
		described[i] = describeError(err)
	}

	return strings.Join(described, ", ")
}

// AssertRenders fails the test unless the response body matches view name
// rendered with data in the same request context, helpers, and fragments, and
// returns res for chaining:
//
//	client.Get("/posts/1").AssertRenders("posts.show", post)
func (res *Response) AssertRenders(name string, data any) *Response {
	res.t.Helper()

	if res.Request == nil {
		res.fail("the handler isn't an application, so its view can't be rendered again")
		return res
	}
	want, err := res.Request.Rerender(name, data)
	if errors.Is(err, web.ErrNoView) {
		res.fail("the response rendered no view")
		return res
	}
	if err != nil {
		res.fail("the expected view failed to render: %v", err)
		return res
	}
	if got := res.Body; got != string(want) {
		res.t.Errorf("the response rendered another view, or the same view with other data\n%s\nthe response is %d %s",
			firstDifference(string(want), got), res.Status, http.StatusText(res.Status))
	}

	return res
}

// firstDifference shows where want and got first differ, with some of
// what comes before.
func firstDifference(want, got string) string {
	at := 0
	for at < len(want) && at < len(got) && want[at] == got[at] {
		at++
	}
	start := max(at-40, 0)
	window := func(s string) string {
		end := min(at+80, len(s))
		if start >= len(s) {
			return "(ends here)"
		}
		prefix := ""
		if start > 0 {
			prefix = "..."
		}

		return prefix + s[start:end]
	}

	return fmt.Sprintf("they differ at byte %d:\nwant: %s\ngot:  %s", at, window(want), window(got))
}

// AssertSee fails the test unless the response body contains text either
// literally or as escaped by html/template (so "O'Brien" matches HTML-escaped
// output), and returns res for chaining.
func (res *Response) AssertSee(text string) *Response {
	res.t.Helper()

	if !res.contains(text) {
		res.fail("body doesn't contain %q", text)
	}

	return res
}

// AssertDontSee fails the test if the response body contains text either
// literally or as escaped by html/template, and returns res for chaining.
func (res *Response) AssertDontSee(text string) *Response {
	res.t.Helper()

	if res.contains(text) {
		res.fail("body contains %q", text)
	}

	return res
}

// AssertSeeInOrder fails the test unless the response body contains every
// string in texts in order (each matched literally or as escaped by
// html/template, like [Response.AssertSee]), and returns res for chaining.
func (res *Response) AssertSeeInOrder(texts ...string) *Response {
	res.t.Helper()

	rest := res.Body
	for _, text := range texts {
		end := -1
		for _, form := range []string{text, escaper.Replace(text)} {
			if at := strings.Index(rest, form); at >= 0 && (end < 0 || at+len(form) < end) {
				end = at + len(form)
			}
		}
		if end < 0 {
			res.fail("body doesn't contain %q in order: %q isn't after those before it", texts, text)
			return res
		}
		rest = rest[end:]
	}

	return res
}

// AssertSeeHTML fails the test unless the response body contains markup
// verbatim, without HTML-escaping it, and returns res for chaining.
func (res *Response) AssertSeeHTML(markup string) *Response {
	res.t.Helper()

	if !strings.Contains(res.Body, markup) {
		res.fail("body doesn't contain %q", markup)
	}

	return res
}

// AssertDontSeeHTML fails the test if the response body contains markup
// verbatim, and returns res for chaining.
func (res *Response) AssertDontSeeHTML(markup string) *Response {
	res.t.Helper()

	if strings.Contains(res.Body, markup) {
		res.fail("body contains %q", markup)
	}

	return res
}

// escaper escapes text as html/template does in a page's text and quoted
// attributes.
var escaper = strings.NewReplacer(`"`, "&#34;", "&", "&amp;", "'", "&#39;", "+", "&#43;", "<", "&lt;", ">", "&gt;")

func (res *Response) contains(text string) bool {
	return strings.Contains(res.Body, text) || strings.Contains(res.Body, escaper.Replace(text))
}

// AssertCookie fails the test unless the response (or a followed redirect)
// sets cookie name to value (comparing the decrypted value when encrypted),
// and returns res for chaining.
func (res *Response) AssertCookie(name, value string) *Response {
	res.t.Helper()

	switch set := res.Cookie(name); {
	case set == nil:
		res.fail("the response doesn't set the cookie %q", name)
	case removes(set):
		res.fail("the response removes the cookie %q, want it set to %q", name, value)
	case set.Value != value:
		res.fail("the cookie %q is %q, want %q", name, set.Value, value)
	}

	return res
}

// AssertCookieExpired fails the test unless the response (or a followed
// redirect) expires cookie name, and returns res for chaining.
func (res *Response) AssertCookieExpired(name string) *Response {
	res.t.Helper()

	switch set := res.Cookie(name); {
	case set == nil:
		res.fail("the response doesn't mention the cookie %q, want it removed", name)
	case !removes(set):
		res.fail("the response sets the cookie %q, want it removed", name)
	}

	return res
}

// AssertCookiePresent fails the test unless the response (or a followed
// redirect) sets cookie name to any non-expired value, and returns res for
// chaining.
func (res *Response) AssertCookiePresent(name string) *Response {
	res.t.Helper()

	switch set := res.Cookie(name); {
	case set == nil:
		res.fail("the response doesn't set the cookie %q", name)
	case removes(set):
		res.fail("the response removes the cookie %q, want it set", name)
	}

	return res
}

// AssertCookieMissing fails the test if the response (or a followed redirect)
// sets or expires cookie name, and returns res for chaining.
func (res *Response) AssertCookieMissing(name string) *Response {
	res.t.Helper()

	if res.Cookie(name) != nil {
		res.fail("the response sets the cookie %q, want it missing", name)
	}

	return res
}

// AssertSessionHas fails the test unless the session contains want at key
// after the initial request finishes (including flash data for the next
// request), and returns res for chaining.
func (res *Response) AssertSessionHas(key string, want any) *Response {
	res.t.Helper()

	s, ok := res.session()
	switch {
	case !ok:
	case !s.Exists(key):
		res.fail("the session has nothing at %q; it holds %v", key, s.All())
	default:
		if diff := cmp.Diff(normalize(res.t, want), normalize(res.t, s.Get(key))); diff != "" {
			res.fail("session value at %q differs (-want +got):\n%s", key, diff)
		}
	}

	return res
}

// AssertSessionMissing fails the test if the session contains any entry at
// key after the initial request finishes, and returns res for chaining.
func (res *Response) AssertSessionMissing(key string) *Response {
	res.t.Helper()

	if s, ok := res.session(); ok && s.Exists(key) {
		res.fail("the session has %v at %q, want nothing", s.Get(key), key)
	}

	return res
}

// AssertSessionPresent fails the test unless the session contains a non-nil
// value at key after the initial request finishes (including flash data), and
// returns res for chaining.
func (res *Response) AssertSessionPresent(key string) *Response {
	res.t.Helper()

	if s, ok := res.session(); ok && s.Get(key) == nil {
		res.fail("the session has nothing at %q; it holds %v", key, s.All())
	}

	return res
}

// AssertSessionWhere fails the test unless the session value at key decodes
// into type T (as the next request would read it back) and satisfies check,
// and returns res for chaining:
//
//	res.AssertSessionWhere("cart.items", func(items []int) bool { return slices.Contains(items, 7) })
func (res *Response) AssertSessionWhere[T any](key string, check func(T) bool) *Response {
	res.t.Helper()

	s, ok := res.session()
	switch {
	case !ok:
	case !s.Exists(key):
		res.fail("the session has nothing at %q; it holds %v", key, s.All())
	default:
		if problem := passes(normalize(res.t, s.Get(key)), check); problem != "" {
			res.fail("the session value at %q %s", key, problem)
		}
	}

	return res
}

// AssertSessionHasInput fails the test unless the initial request flashed old
// form input at dot path key equal to want (for example, after validation
// failure or Session.FlashInput), and returns res for chaining:
//
//	client.Post("/sign-up", form).
//		AssertSessionHasInput("email", "taylor@laravel.com").
//		AssertSessionMissingInput("password")
func (res *Response) AssertSessionHasInput(key string, want any) *Response {
	res.t.Helper()

	s, ok := res.session()
	if !ok {
		return res
	}
	got, ok := s.OldInput(key)
	if !ok {
		res.fail("the request flashed no old input at %q", key)
		return res
	}
	if diff := cmp.Diff(normalize(res.t, want), normalize(res.t, got)); diff != "" {
		res.fail("old input at %q differs (-want +got):\n%s", key, diff)
	}

	return res
}

// AssertSessionMissingInput fails the test if the initial request flashed old
// form input at dot path key (such as a password field), and returns res for
// chaining.
func (res *Response) AssertSessionMissingInput(key string) *Response {
	res.t.Helper()

	if s, ok := res.session(); ok {
		if got, ok := s.OldInput(key); ok {
			res.fail("the request flashed %v as old input at %q, want nothing", got, key)
		}
	}

	return res
}

// session returns the session of the request the test sent, and fails the
// test when it had none.
func (res *Response) session() (*session.Session, bool) {
	res.t.Helper()

	sent := res.sent()
	if sent.Request == nil || !sent.Request.HasSession() {
		res.fail("the request had no session: its route needs the StartSession middleware")
		return nil, false
	}

	return sent.Request.Session(), true
}

// fail reports a failed assertion, followed by the response's summary so the
// failure explains itself.
func (res *Response) fail(format string, args ...any) {
	res.t.Helper()

	res.t.Errorf(format+"\n%s", append(args, res.summary())...)
}

// summary describes the response for a failure message: its status, where
// it redirects, its body, and the validation errors it carries.
func (res *Response) summary() string {
	var summary string
	for _, hop := range res.Redirects {
		summary += fmt.Sprintf("the client followed %d %s to %s\n", hop.Status, http.StatusText(hop.Status), hop.Header.Get("Location"))
	}
	summary += fmt.Sprintf("the response is %d %s", res.Status, http.StatusText(res.Status))
	if location := res.Header.Get("Location"); location != "" {
		summary += ", redirecting to " + location
	}
	// A server error's page, such as the debug page, shows its cause, which
	// the summary names instead.
	cause := res.sent().Cause
	if res.Body != "" && (cause == nil || res.Status < 500) {
		summary += "\nbody: " + excerpt(res.Body)
	}
	if errors := res.validationErrors(""); len(errors) > 0 {
		summary += fmt.Sprintf("\nvalidation errors: %v", errors)
	}
	if cause != nil {
		summary += "\nrendered from the error: " + describeError(cause)
	}

	return summary
}

// excerpt shortens a body so a failure stays readable. A page starts at its
// <body>, past the styles in its head.
func excerpt(body string) string {
	if start := strings.Index(body, "<body"); start >= 0 {
		body = body[start:]
	}

	const limit = 600
	if len(body) <= limit {
		return body
	}

	return body[:limit] + "…"
}
