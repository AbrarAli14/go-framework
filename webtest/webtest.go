// Package webtest tests HTTP handlers and Laravel applications in memory,
// without opening a network socket.
//
// Create a [Client] with [New] to send requests to any [http.Handler]. The
// client preserves cookies across requests and follows same-host redirects
// like a browser:
//
//	func TestProfile(t *testing.T) {
//		client := webtest.New(t, app)
//
//		client.Post("/login", url.Values{"email": {"taylor@laravel.com"}}).
//			AssertRedirect("/dashboard").
//			AssertSee("Welcome back")
//		client.Get("/profile").AssertOK().AssertSee("taylor@laravel.com")
//	}
//
// Every assertion on [Response] and [JSON] reports failures to the test and
// returns its receiver so calls can chain. Failure messages include the
// response status, redirect chain, body excerpt, validation errors, and error
// cause alongside what the assertion expected.
package webtest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.laravel.com/cookie"
	"go.laravel.com/web"
)

// Client sends in-memory HTTP requests to an [http.Handler] and maintains a
// shared cookie jar across requests. Create one with [New]. Client is safe for
// concurrent use.
type Client struct {
	t       testing.TB
	handler http.Handler
	header  http.Header
	// contexts change each request's context, in order.
	contexts []func(ctx context.Context) context.Context
	// cookies holds the plain cookies from [Client.WithCookie], escaped.
	cookies map[string]string
	// jar holds the cookies that responses set. Every client made from the
	// same [New] shares it.
	jar *jar
	// stay keeps the client from following redirects.
	stay bool
	// ip is the address requests come from, or "" for httptest's.
	ip string
}

// maxRedirects is the most redirects a client follows for one request.
const maxRedirects = 10

// New returns a [*Client] that sends requests to handler and reports assertion
// failures to t.
//
// Requests include Sec-Fetch-Site: same-origin by default so form submissions
// pass CSRF protection as they would from a browser. Override that header with
// [Client.WithHeader] to test cross-site requests.
func New(t testing.TB, handler http.Handler) *Client {
	return &Client{
		t:       t,
		handler: handler,
		header:  http.Header{"Sec-Fetch-Site": {"same-origin"}},
		cookies: map[string]string{},
		jar:     &jar{cookies: map[string]string{}},
	}
}

// A jar holds the cookies that responses set, escaped, as a browser holds
// them. A browser sends requests at once, so a jar is safe for concurrent
// use.
type jar struct {
	mu      sync.Mutex
	cookies map[string]string
}

func (j *jar) all() map[string]string {
	j.mu.Lock()
	defer j.mu.Unlock()

	return maps.Clone(j.cookies)
}

func (j *jar) set(name, value string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.cookies[name] = value
}

// keep stores the cookies a response sets, and drops those it removes.
func (j *jar) keep(set []*http.Cookie) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, cookie := range set {
		if removes(cookie) {
			delete(j.cookies, cookie.Name)
		} else {
			j.cookies[cookie.Name] = cookie.Value
		}
	}
}

// NewBrowser returns a new [*Client] for the same handler with an empty cookie
// jar and default settings, as if opening a second browser or device in the
// same test. It inherits none of c's headers, cookies, or context modifiers:
//
//	laptop.Post("/login", form)
//	phone := laptop.NewBrowser()
//	phone.Post("/login", form)
func (c *Client) NewBrowser() *Client {
	return New(c.t, c.handler)
}

// WithHeader returns a copy of c that sends header key with value on every
// request. The returned client shares its cookie jar with c.
func (c *Client) WithHeader(key, value string) *Client {
	clone := *c
	clone.header = c.header.Clone()
	clone.header.Set(key, value)

	return &clone
}

// WithToken returns a copy of c that sends token as a Bearer token in the
// Authorization header. The returned client shares its cookie jar with c.
func (c *Client) WithToken(token string) *Client {
	return c.WithHeader("Authorization", "Bearer "+token)
}

// From returns a copy of c that sets the Referer header to page (a path or
// full URL) on every request. Pair it with [Response.AssertRedirectBack] to
// test redirects back to the referring page. The returned client shares its
// cookie jar with c.
func (c *Client) From(page string) *Client {
	return c.WithHeader("Referer", page)
}

// WithIP returns a copy of c whose requests originate from ip instead of the
// default 192.0.2.1. Pass a load balancer's address to test trusted proxies,
// or a client address to test Request.IP:
//
//	client.WithIP("10.0.0.1").WithHeader("X-Forwarded-For", "203.0.113.7").Get("/")
//
// The returned client shares its cookie jar with c.
func (c *Client) WithIP(ip string) *Client {
	clone := *c
	clone.ip = ip

	return &clone
}

// WithoutRedirects returns a copy of c that returns redirect responses as-is
// instead of following them. The returned client shares its cookie jar with c.
func (c *Client) WithoutRedirects() *Client {
	clone := *c
	clone.stay = true

	return &clone
}

// WithContext returns a copy of c that transforms each request's context with
// change before dispatching it. The returned client shares its cookie jar with
// c.
func (c *Client) WithContext(change func(ctx context.Context) context.Context) *Client {
	clone := *c
	clone.contexts = append(slices.Clip(c.contexts), change)

	return &clone
}

// WithCookie returns a copy of c that sends cookie name with plain value on
// every request. Handlers read the value as given, bypassing cookie decryption
// middleware. The returned client still shares response-set cookies with c, so
// sessions carry over.
func (c *Client) WithCookie(name, value string) *Client {
	clone := *c
	clone.cookies = maps.Clone(c.cookies)
	clone.cookies[name] = cookie.Escape(value)

	return &clone
}

// SetCookie writes a cookie directly into the shared cookie jar, as if a
// previous response had set it. Every client derived from the same [New] call
// sends it until a response replaces or expires it. Unlike [Client.WithCookie],
// middleware processes the cookie as if it came from a browser, so pass
// already-encrypted values for encrypted cookies.
func (c *Client) SetCookie(name, value string) {
	c.jar.set(name, cookie.Escape(value))
}

// Get sends an HTTP GET request to path.
func (c *Client) Get(path string) *Response {
	return c.send(http.MethodGet, path, "", nil)
}

// Head sends an HTTP HEAD request to path.
func (c *Client) Head(path string) *Response {
	return c.send(http.MethodHead, path, "", nil)
}

// Delete sends an HTTP DELETE request to path.
func (c *Client) Delete(path string) *Response {
	return c.send(http.MethodDelete, path, "", nil)
}

// Post sends form encoded as application/x-www-form-urlencoded in an HTTP POST
// request to path.
func (c *Client) Post(path string, form url.Values) *Response {
	return c.form(http.MethodPost, path, form)
}

// Put sends form encoded as application/x-www-form-urlencoded in an HTTP PUT
// request to path.
func (c *Client) Put(path string, form url.Values) *Response {
	return c.form(http.MethodPut, path, form)
}

// Patch sends form encoded as application/x-www-form-urlencoded in an HTTP
// PATCH request to path.
func (c *Client) Patch(path string, form url.Values) *Response {
	return c.form(http.MethodPatch, path, form)
}

// PostJSON marshals body as JSON, sets Content-Type and Accept to
// application/json, and sends an HTTP POST request to path. It fails the test
// if body cannot be encoded as JSON.
func (c *Client) PostJSON(path string, body any) *Response {
	return c.json(http.MethodPost, path, body)
}

// PutJSON marshals body as JSON, sets Content-Type and Accept to
// application/json, and sends an HTTP PUT request to path. It fails the test
// if body cannot be encoded as JSON.
func (c *Client) PutJSON(path string, body any) *Response {
	return c.json(http.MethodPut, path, body)
}

// PatchJSON marshals body as JSON, sets Content-Type and Accept to
// application/json, and sends an HTTP PATCH request to path. It fails the test
// if body cannot be encoded as JSON.
func (c *Client) PatchJSON(path string, body any) *Response {
	return c.json(http.MethodPatch, path, body)
}

// PostBody sends raw body bytes with the given contentType in an HTTP POST
// request to path.
func (c *Client) PostBody(path, contentType string, body []byte) *Response {
	return c.send(http.MethodPost, path, contentType, bytes.NewReader(body))
}

// PutBody sends raw body bytes with the given contentType in an HTTP PUT
// request to path.
func (c *Client) PutBody(path, contentType string, body []byte) *Response {
	return c.send(http.MethodPut, path, contentType, bytes.NewReader(body))
}

// PatchBody sends raw body bytes with the given contentType in an HTTP PATCH
// request to path.
func (c *Client) PatchBody(path, contentType string, body []byte) *Response {
	return c.send(http.MethodPatch, path, contentType, bytes.NewReader(body))
}

// GetJSON sends an HTTP GET request to path with Accept set to
// application/json.
func (c *Client) GetJSON(path string) *Response {
	return c.WithHeader("Accept", "application/json").Get(path)
}

// DeleteJSON sends an HTTP DELETE request to path with Accept set to
// application/json. When a non-nil body is passed, it is marshaled as JSON
// with Content-Type set to application/json, failing the test if body cannot
// be encoded.
func (c *Client) DeleteJSON(path string, body ...any) *Response {
	c.t.Helper()

	switch {
	case len(body) > 1:
		c.t.Fatalf("webtest: DeleteJSON accepts at most one body argument, got %d", len(body))

		return nil
	case len(body) == 0 || body[0] == nil:
		return c.WithHeader("Accept", "application/json").Delete(path)
	}

	return c.json(http.MethodDelete, path, body[0])
}

// File describes a file to upload in a multipart form request through
// [Client.Upload]. Use [FakeFile] or [FakeImage] to generate test files.
type File struct {
	// Field is the multipart form field name.
	Field string
	// Name is the uploaded filename.
	Name string
	// Content holds the raw file bytes.
	Content []byte
}

// Upload sends a multipart/form-data HTTP POST request to path containing
// fields and files. It fails the test if encoding any file part returns an
// error.
func (c *Client) Upload(path string, fields url.Values, files ...File) *Response {
	c.t.Helper()

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for name, values := range fields {
		for _, value := range values {
			form.WriteField(name, value)
		}
	}
	for _, file := range files {
		part, err := form.CreateFormFile(file.Field, file.Name)
		if err != nil {
			c.t.Fatalf("webtest: adding the file %q: %v", file.Name, err)
		}
		part.Write(file.Content)
	}
	form.Close()

	return c.send(http.MethodPost, path, form.FormDataContentType(), &body)
}

func (c *Client) form(method, path string, form url.Values) *Response {
	return c.send(method, path, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
}

func (c *Client) json(method, path string, body any) *Response {
	c.t.Helper()

	encoded, err := json.Marshal(body)
	if err != nil {
		c.t.Fatalf("webtest: encoding the body of %s %s: %v", method, path, err)
	}

	return c.WithHeader("Accept", "application/json").send(method, path, "application/json", bytes.NewReader(encoded))
}

func (c *Client) send(method, path, contentType string, body io.Reader) *Response {
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}

	return c.Do(request)
}

// Do sends a custom [*http.Request] to the client's handler, adding any
// headers and cookies configured on c that are not already present on request.
//
// Unless created with [Client.WithoutRedirects], c follows same-host redirects
// up to 10 times and returns the final [*Response] with its Redirects chain
// populated. It fails the test if more than 10 redirects occur. Following a
// 301, 302, or 303 switches the method to GET (or keeps HEAD) and drops the
// body; 307 and 308 preserve the method and are followed only for GET and
// HEAD. Redirects to another host are returned without following.
func (c *Client) Do(request *http.Request) *Response {
	c.t.Helper()

	res := c.do(request)
	for hops := 0; !c.stay; hops++ {
		method, location := res.redirect(request.Method)
		if location == nil {
			break
		}
		if hops == maxRedirects {
			res.fail("webtest: the client followed %d redirects without reaching a page", maxRedirects)
			c.t.FailNow()
		}
		next := httptest.NewRequest(method, location.String(), nil)
		next.RequestURI = location.RequestURI()
		next.Header = request.Header.Clone()
		for _, key := range []string{"Content-Type", "Content-Length", "Cookie"} {
			next.Header.Del(key)
		}
		followed := c.do(next)
		followed.Redirects = append(res.Redirects, res)
		res.Redirects = nil
		res, request = followed, next
	}

	return res
}

func (c *Client) do(request *http.Request) *Response {
	for key, values := range c.header {
		if _, set := request.Header[key]; !set {
			request.Header[key] = values
		}
	}
	sent := c.jar.all()
	maps.Copy(sent, c.cookies)
	var plain []string
	for name, value := range sent {
		if _, err := request.Cookie(name); err == nil {
			continue
		}

		request.AddCookie(&http.Cookie{Name: name, Value: value})
		if _, given := c.cookies[name]; given {
			plain = append(plain, name)
		}
	}

	for _, change := range c.contexts {
		request = request.WithContext(change(request.Context()))
	}
	if c.ip != "" {
		request.RemoteAddr = net.JoinHostPort(c.ip, "1234")
	}
	sentURL := *request.URL
	sentURL.Scheme, sentURL.Host = "http", request.Host
	if request.TLS != nil {
		sentURL.Scheme = "https"
	}

	var captured web.Captured
	recorder := httptest.NewRecorder()
	c.handler.ServeHTTP(recorder, web.Capture(request, &captured, plain...))

	result := recorder.Result()
	c.jar.keep(result.Cookies())

	return &Response{
		Status:   result.StatusCode,
		Header:   result.Header,
		Body:     recorder.Body.String(),
		Request:  captured.Request,
		Cause:    captured.Cause,
		Reported: captured.Reported,
		url:      &sentURL,
		referer:  request.Header.Get("Referer"),
		cookies:  result.Cookies(),
		client:   c,
		t:        c.t,
	}
}

// removes reports whether the cookie a response sets removes it from the
// browser: with Max-Age=0, or with only an Expires that has passed.
func removes(set *http.Cookie) bool {
	return set.MaxAge < 0 || set.MaxAge == 0 && !set.Expires.IsZero() && !set.Expires.After(time.Now())
}
