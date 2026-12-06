package httpclient

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// application returns a client that sends with the client of the
// application that each request's ctx carries.
func application() *Client {
	return &Client{app: true}
}

// Get sends an HTTP GET request using the application's [Client] from ctx,
// following [Client.Get]:
//
//	res, err := httpclient.Get(r, "https://api.github.com/users/taylorotwell")
//
// Get panics if ctx does not carry an application scope.
func Get(ctx context.Context, url string) (*Response, error) {
	return application().Get(ctx, url)
}

// Head sends an HTTP HEAD request using the application's [Client] from ctx,
// following [Client.Head]. Head panics if ctx does not carry an application
// scope.
func Head(ctx context.Context, url string) (*Response, error) {
	return application().Head(ctx, url)
}

// Post sends an HTTP POST request using the application's [Client] from ctx,
// following [Client.Post]. Chain [JSON], [Form], [Body], or [BodyFile] first to
// attach a request body. Post panics if ctx does not carry an application
// scope.
func Post(ctx context.Context, url string) (*Response, error) {
	return application().Post(ctx, url)
}

// Put sends an HTTP PUT request using the application's [Client] from ctx,
// following [Client.Put]. Put panics if ctx does not carry an application
// scope.
func Put(ctx context.Context, url string) (*Response, error) {
	return application().Put(ctx, url)
}

// Patch sends an HTTP PATCH request using the application's [Client] from ctx,
// following [Client.Patch]. Patch panics if ctx does not carry an application
// scope.
func Patch(ctx context.Context, url string) (*Response, error) {
	return application().Patch(ctx, url)
}

// Delete sends an HTTP DELETE request using the application's [Client] from
// ctx, following [Client.Delete]. Delete panics if ctx does not carry an
// application scope.
func Delete(ctx context.Context, url string) (*Response, error) {
	return application().Delete(ctx, url)
}

// GetJSON sends an HTTP GET request using the application's [Client] from ctx,
// following [Client.GetJSON]. GetJSON panics if ctx does not carry an
// application scope.
func GetJSON[T any](ctx context.Context, url string) (T, error) {
	return application().GetJSON[T](ctx, url)
}

// PostJSON sends an HTTP POST request using the application's [Client] from
// ctx, following [Client.PostJSON]. PostJSON panics if ctx does not carry an
// application scope.
func PostJSON[T any](ctx context.Context, url string) (T, error) {
	return application().PostJSON[T](ctx, url)
}

// PutJSON sends an HTTP PUT request using the application's [Client] from ctx,
// following [Client.PutJSON]. PutJSON panics if ctx does not carry an
// application scope.
func PutJSON[T any](ctx context.Context, url string) (T, error) {
	return application().PutJSON[T](ctx, url)
}

// PatchJSON sends an HTTP PATCH request using the application's [Client] from
// ctx, following [Client.PatchJSON]. PatchJSON panics if ctx does not carry an
// application scope.
func PatchJSON[T any](ctx context.Context, url string) (T, error) {
	return application().PatchJSON[T](ctx, url)
}

// DeleteJSON sends an HTTP DELETE request using the application's [Client]
// from ctx, following [Client.DeleteJSON]. DeleteJSON panics if ctx does not
// carry an application scope.
func DeleteJSON[T any](ctx context.Context, url string) (T, error) {
	return application().DeleteJSON[T](ctx, url)
}

// Send executes an HTTP request with method and url using the application's
// [Client] from ctx, following [Client.Send]. Send panics if ctx does not carry
// an application scope.
func Send(ctx context.Context, method, url string) (*Response, error) {
	return application().Send(ctx, method, url)
}

// Stream executes an HTTP request using the application's [Client] from ctx and
// returns the [*http.Response] as soon as headers arrive, following
// [Client.Stream]. Stream panics if ctx does not carry an application scope.
func Stream(ctx context.Context, method, url string) (*http.Response, error) {
	return application().Stream(ctx, method, url)
}

// BaseURL returns an application-scoped [Client] configured with
// [Client.BaseURL].
func BaseURL(base string) *Client {
	return application().BaseURL(base)
}

// Header returns an application-scoped [Client] configured with
// [Client.Header].
func Header(name, value string) *Client {
	return application().Header(name, value)
}

// Headers returns an application-scoped [Client] configured with
// [Client.Headers].
func Headers(headers map[string]string) *Client {
	return application().Headers(headers)
}

// Accept returns an application-scoped [Client] configured with
// [Client.Accept].
func Accept(contentType string) *Client {
	return application().Accept(contentType)
}

// AcceptJSON returns an application-scoped [Client] configured with
// [Client.AcceptJSON].
func AcceptJSON() *Client {
	return application().AcceptJSON()
}

// Token returns an application-scoped [Client] configured with [Client.Token].
func Token(token string) *Client {
	return application().Token(token)
}

// BasicAuth returns an application-scoped [Client] configured with
// [Client.BasicAuth].
func BasicAuth(username, password string) *Client {
	return application().BasicAuth(username, password)
}

// UserAgent returns an application-scoped [Client] configured with
// [Client.UserAgent].
func UserAgent(userAgent string) *Client {
	return application().UserAgent(userAgent)
}

// Query returns an application-scoped [Client] configured with [Client.Query].
func Query(values url.Values) *Client {
	return application().Query(values)
}

// QueryParam returns an application-scoped [Client] configured with
// [Client.QueryParam].
func QueryParam(key, value string) *Client {
	return application().QueryParam(key, value)
}

// URLParameters returns an application-scoped [Client] configured with
// [Client.URLParameters].
func URLParameters(pairs ...any) *Client {
	return application().URLParameters(pairs...)
}

// JSON returns an application-scoped [Client] configured with [Client.JSON].
func JSON(body any) *Client {
	return application().JSON(body)
}

// Form returns an application-scoped [Client] configured with [Client.Form].
func Form(values url.Values) *Client {
	return application().Form(values)
}

// Body returns an application-scoped [Client] configured with [Client.Body].
func Body(body []byte, contentType string) *Client {
	return application().Body(body, contentType)
}

// BodyFile returns an application-scoped [Client] configured with
// [Client.BodyFile].
func BodyFile(path, contentType string) *Client {
	return application().BodyFile(path, contentType)
}

// Attach returns an application-scoped [Client] configured with
// [Client.Attach].
func Attach(field string, file Attachment) *Client {
	return application().Attach(field, file)
}

// Timeout returns an application-scoped [Client] configured with
// [Client.Timeout].
func Timeout(timeout time.Duration) *Client {
	return application().Timeout(timeout)
}

// TotalTimeout returns an application-scoped [Client] configured with
// [Client.TotalTimeout].
func TotalTimeout(timeout time.Duration) *Client {
	return application().TotalTimeout(timeout)
}

// ConnectTimeout returns an application-scoped [Client] configured with
// [Client.ConnectTimeout].
func ConnectTimeout(timeout time.Duration) *Client {
	return application().ConnectTimeout(timeout)
}

// Transport returns an application-scoped [Client] configured with
// [Client.Transport].
func Transport(transport http.RoundTripper) *Client {
	return application().Transport(transport)
}

// CheckRedirect returns an application-scoped [Client] configured with
// [Client.CheckRedirect].
func CheckRedirect(policy func(req *http.Request, via []*http.Request) error) *Client {
	return application().CheckRedirect(policy)
}

// Retry returns an application-scoped [Client] configured with [Client.Retry].
func Retry(times int, waits ...time.Duration) *Client {
	return application().Retry(times, waits...)
}

// RetryWhen returns an application-scoped [Client] configured with
// [Client.RetryWhen].
func RetryWhen(retry func(err error, attempt int) bool) *Client {
	return application().RetryWhen(retry)
}

// EnsureSuccessful returns an application-scoped [Client] configured with
// [Client.EnsureSuccessful].
func EnsureSuccessful() *Client {
	return application().EnsureSuccessful()
}

// RedactURL returns an application-scoped [Client] configured with
// [Client.RedactURL].
func RedactURL() *Client {
	return application().RedactURL()
}

// BeforeSending returns an application-scoped [Client] configured with
// [Client.BeforeSending].
func BeforeSending(hook func(req *http.Request) error) *Client {
	return application().BeforeSending(hook)
}

// AfterResponse returns an application-scoped [Client] configured with
// [Client.AfterResponse].
func AfterResponse(hook func(res *Response)) *Client {
	return application().AfterResponse(hook)
}
