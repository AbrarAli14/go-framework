// Package httpclienttest replaces an application's outgoing HTTP transport with
// a [Fake] that returns scripted responses and records every request, so tests
// never hit the network.
//
// Install a fake on a test client with [New], stub responses with
// [Fake.Respond], and assert on the recorded requests:
//
//	func TestShowsAGitHubProfile(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		github := httpclienttest.New(client).
//			Respond("api.github.com/users/*", httpclienttest.JSON(map[string]any{"login": "taylorotwell"}))
//
//		client.Get("/profile").AssertOK().AssertSee("taylorotwell")
//
//		github.AssertSent(func(req *httpclienttest.Request) bool {
//			return req.URL == "https://api.github.com/users/taylorotwell"
//		})
//	}
//
// Each application under test gets its own fake, so parallel tests never share
// stubs or recorded requests.
package httpclienttest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.laravel.com/httpclient"
	"go.laravel.com/internal/fake"
)

// Fake intercepts an application's outgoing HTTP requests, answers them with
// scripted responses, and records each request. Unmatched requests receive an
// empty 200 OK response unless [Fake.PreventStrayRequests] or
// [Fake.AllowStrayRequests] is configured. Assertions report failures on the
// test associated with the client passed to [New]. Fake is safe for concurrent
// use.
type Fake struct {
	t testing.TB

	mu       sync.Mutex
	patterns []pattern
	allowed  []*regexp.Regexp
	prevent  bool

	sent fake.List[Record]
}

// Record pairs an outgoing [Request] with the fake [httpclient.Response] it
// received.
type Record struct {
	// Request is the snapshot of the outgoing HTTP request as sent.
	Request *Request
	// Response is the fake response returned to the application, or nil if the
	// request failed or reached the network through [Fake.AllowStrayRequests].
	Response *httpclient.Response
}

type pattern struct {
	match  *regexp.Regexp
	answer Answer
}

// New installs a [Fake] on the application that client tests and returns it.
// Assertions on the returned fake report failures to the client's test. New
// fails the test if an HTTP client fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }) *Fake {
	f := &Fake{}
	f.t = fake.Install(client, "httpclienttest.New", "give that fake a pattern for each API with Respond, as in httpclienttest.New(client).Respond(\"api.github.com/*\", ...).Respond(\"api.stripe.com/*\", ...)", func(app interface{ HTTP() *httpclient.Client }) bool {
		return app.HTTP().Fake(f)
	})

	return f
}

// Respond registers answer for outgoing requests whose URL matches urlPattern
// and returns f for chaining. Patterns match anywhere in the URL, with *
// matching any sequence of characters, so "github.com/*" matches
// "https://api.github.com/user". Matching checks both the raw URL and its
// path-unescaped form, so "customers/vip@example.com" matches
// "customers/vip%40example.com". When multiple patterns match, the first one
// registered wins:
//
//	fake.Respond("api.github.com/users/*", httpclienttest.JSON(user)).
//		Respond("api.stripe.com/*", httpclienttest.JSON(declined).WithStatus(402)).
//		Respond("example.com/health", httpclienttest.Status(503)).
//		Respond("*", httpclienttest.Text("Hello World"))
func (f *Fake) Respond(urlPattern string, answer Answer) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patterns = append(f.patterns, pattern{match: compile(urlPattern), answer: answer})

	return f
}

// PreventStrayRequests configures f to fail any request that matches no
// registered pattern with [httpclient.ErrNotFaked] instead of returning an
// empty 200 OK response, and returns f for chaining.
func (f *Fake) PreventStrayRequests() *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prevent = true

	return f
}

// AllowStrayRequests allows unmatched requests whose URL matches any of
// urlPatterns to reach the real network, such as a local test server, and
// returns f for chaining.
func (f *Fake) AllowStrayRequests(urlPatterns ...string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range urlPatterns {
		f.allowed = append(f.allowed, compile(p))
	}

	return f
}

// Transport wraps next in an [http.RoundTripper] that intercepts requests with
// f and forwards only requests permitted by [Fake.AllowStrayRequests] to next.
func (f *Fake) Transport(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		return f.roundTrip(req, next)
	})
}

type roundTripper func(req *http.Request) (*http.Response, error)

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt(req)
}

func (f *Fake) roundTrip(req *http.Request, next http.RoundTripper) (*http.Response, error) {
	sent, err := snapshot(req)
	if err != nil {
		closeBody(req)
		return nil, err
	}

	f.mu.Lock()
	var answer Answer
	for _, p := range f.patterns {
		if matches(p.match, sent.URL) {
			answer = p.answer
			break
		}
	}
	allowed := slices.ContainsFunc(f.allowed, func(p *regexp.Regexp) bool { return matches(p, sent.URL) })
	prevent := f.prevent
	f.mu.Unlock()

	if answer == nil && allowed {
		f.sent.Add(Record{Request: sent})
		return next.RoundTrip(req)
	}
	// A transport closes the body of each request it answers, which stops a multipart form's writer.
	closeBody(req)
	switch {
	case answer == nil && prevent:
		return nil, fmt.Errorf("%w: no fake matches %s %s, and stray requests are prevented: fake it with Respond, or let it reach the network with AllowStrayRequests", httpclient.ErrNotFaked, sent.Method, sent.URL)
	case answer == nil:
		answer = Status(http.StatusOK)
	}

	// The answer may call back into the fake, so it runs without the lock.
	response, err := answer.answer(sent)
	if err != nil {
		f.sent.Add(Record{Request: sent})
		return nil, err
	}
	f.sent.Add(Record{Request: sent, Response: &httpclient.Response{Status: response.status, Header: response.header.Clone(), Body: response.body, URL: req.URL}})

	return &http.Response{
		Status:        fmt.Sprintf("%d %s", response.status, http.StatusText(response.status)),
		StatusCode:    response.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        response.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(response.body)),
		ContentLength: int64(len(response.body)),
		Request:       req,
	}, nil
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		req.Body.Close()
	}
}

// Sent returns every outgoing request recorded by f, in order, including
// retries and requests that received no response.
func (f *Fake) Sent() []*Request {
	var sent []*Request
	for _, record := range f.Recorded() {
		sent = append(sent, record.Request)
	}

	return sent
}

// Recorded returns a copy of every recorded request-response pair, in order.
// A request that failed or reached the network has a nil Response.
func (f *Fake) Recorded() []Record {
	return f.sent.All()
}

// AssertSent fails the test unless at least one recorded request satisfies
// match:
//
//	fake.AssertSent(func(req *httpclienttest.Request) bool {
//		return req.Method == http.MethodPost &&
//			req.URL == "https://example.com/users" &&
//			req.HasHeader("X-Tenant", "acme") &&
//			req.Data()["name"] == "Taylor"
//	})
func (f *Fake) AssertSent(match func(req *Request) bool) {
	f.t.Helper()
	if sent := f.Sent(); !slices.ContainsFunc(sent, match) {
		f.t.Errorf("httpclienttest: expected a matching request to be sent, but none was. Sent:\n%s", describe(sent))
	}
}

// AssertNotSent fails the test if any recorded request satisfies match.
func (f *Fake) AssertNotSent(match func(req *Request) bool) {
	f.t.Helper()
	sent := f.Sent()
	for _, req := range sent {
		if match(req) {
			f.t.Errorf("httpclienttest: expected no matching request to be sent, but %s %s was. Sent:\n%s", req.Method, req.URL, describe(sent))
			return
		}
	}
}

// AssertSentCount fails the test unless the total number of recorded requests,
// including retries, equals count.
func (f *Fake) AssertSentCount(count int) {
	f.t.Helper()
	if sent := f.Sent(); len(sent) != count {
		f.t.Errorf("httpclienttest: expected %d requests to be sent, but %d were. Sent:\n%s", count, len(sent), describe(sent))
	}
}

// AssertNothingSent fails the test if any outgoing request was recorded.
func (f *Fake) AssertNothingSent() {
	f.t.Helper()
	if sent := f.Sent(); len(sent) > 0 {
		f.t.Errorf("httpclienttest: expected no requests to be sent, but %d were. Sent:\n%s", len(sent), describe(sent))
	}
}

func describe(sent []*Request) string {
	if len(sent) == 0 {
		return "  (nothing)"
	}

	var lines []string
	for _, req := range sent {
		lines = append(lines, "  "+req.Method+" "+req.URL)
	}

	return strings.Join(lines, "\n")
}

// compile returns a pattern that matches anywhere in a URL, where *
// matches anything.
func compile(urlPattern string) *regexp.Regexp {
	parts := strings.Split(strings.TrimLeft(urlPattern, "*"), "*")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}

	return regexp.MustCompile("^.*" + strings.Join(parts, ".*") + "$")
}

// matches reports whether pattern matches rawURL, as sent or with its
// escapes decoded, with or without a trailing slash.
func matches(pattern *regexp.Regexp, rawURL string) bool {
	urls := []string{rawURL}
	if decoded, err := url.PathUnescape(rawURL); err == nil && decoded != rawURL {
		urls = append(urls, decoded)
	}
	for _, u := range urls {
		trimmed, slash := strings.CutSuffix(u, "/")
		if pattern.MatchString(u) || slash && pattern.MatchString(trimmed) {
			return true
		}
	}

	return false
}

// Request is a snapshot of an outgoing HTTP request as sent by the
// application, including its final URL, headers, body, and attached files.
type Request struct {
	// Method is the HTTP method, such as GET or POST.
	Method string
	// URL is the full request URL, including the base URL and query string.
	URL string
	// Header holds all request headers, including the client's User-Agent.
	Header http.Header
	// Body holds the raw request body. It is empty when the request has no body
	// or uses multipart/form-data, in which case fields are available through
	// [Request.Data] and uploads through Files.
	Body []byte
	// Files holds the files attached to a multipart form, in order.
	Files []File

	fields url.Values
}

// File is a file uploaded in a multipart form request.
type File struct {
	// Field is the multipart form field name.
	Field string
	// Name is the filename sent in the multipart part header.
	Name string
	// ContentType is the MIME type sent in the multipart part header.
	ContentType string
	// Contents holds the raw bytes of the uploaded file.
	Contents []byte
}

// HasHeader reports whether the request includes a header named name with the
// exact value given.
func (r *Request) HasHeader(name, value string) bool {
	return slices.Contains(r.Header.Values(name), value)
}

// JSON decodes the request body as T and returns any unmarshal error:
//
//	payload, err := req.JSON[CreateUser]()
func (r *Request) JSON[T any]() (T, error) {
	var value T
	err := json.Unmarshal(r.Body, &value)

	return value, err
}

// Data returns the request payload as a map for quick assertions, such as
// req.Data()["name"] == "Taylor". It decodes JSON object bodies and
// URL-encoded or multipart form fields (keeping the first value of each form
// field as a string). It returns nil if the body is neither a form nor a JSON
// object.
func (r *Request) Data() map[string]any {
	fields := r.fields
	if fields == nil && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		fields, _ = url.ParseQuery(string(r.Body))
	}
	if fields == nil {
		var data map[string]any
		_ = json.Unmarshal(r.Body, &data)
		return data
	}

	data := make(map[string]any, len(fields))
	for key := range fields {
		data[key] = fields.Get(key)
	}

	return data
}

// HasFile reports whether the request attached a file named name under the
// form field named field.
func (r *Request) HasFile(field, name string) bool {
	return slices.ContainsFunc(r.Files, func(file File) bool { return file.Field == field && file.Name == name })
}

// snapshot reads the request as it's sent, for the fake to answer and
// record. It reads a copy of the body, so the request may still be sent.
func snapshot(req *http.Request) (*Request, error) {
	sent := &Request{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone()}
	body := req.Body
	if req.GetBody != nil {
		var err error
		if body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	if body == nil {
		return sent, nil
	}
	defer body.Close()

	mediaType, params, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		var err error
		sent.Body, err = io.ReadAll(body)
		return sent, err
	}

	sent.fields = url.Values{}
	form := multipart.NewReader(body, params["boundary"])
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			return sent, nil
		}
		if err != nil {
			return nil, err
		}
		contents, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		if part.FileName() == "" {
			sent.fields.Add(part.FormName(), string(contents))
			continue
		}
		sent.Files = append(sent.Files, File{Field: part.FormName(), Name: part.FileName(), ContentType: part.Header.Get("Content-Type"), Contents: contents})
	}
}
