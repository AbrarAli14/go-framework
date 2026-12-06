// Package httpclient sends outgoing HTTP requests to external APIs, such as
// GitHub or a payment provider, and supports faking them in tests.
//
// Call a verb helper such as [Get] directly, or chain configuration helpers
// such as [Token], [AcceptJSON], and [EnsureSuccessful] first. Requests execute
// through the [Client] belonging to the application carried in ctx, so HTTP
// handlers pass r while jobs, listeners, and console commands pass their ctx:
//
//	res, err := httpclient.Get(r, "https://api.github.com/users/taylorotwell")
//	res, err := httpclient.Token(token).AcceptJSON().EnsureSuccessful().Get(ctx, "https://api.github.com/user")
//
// A [Client] is immutable: every option method returns a new client so you can
// configure a shared template for an API and reuse it across goroutines. Use
// [Stream] and [Events] for streaming downloads or server-sent events. In
// tests, install a [Fake] through httpclienttest to intercept outgoing requests
// without touching the network.
package httpclient

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/scope"
)

// Client configures and sends outgoing HTTP requests. Package-level helpers
// such as [BaseURL] and [Get] create a client bound to the application in ctx
// and apply their options on top of the application's base client.
//
// Every configuration method returns a new Client without modifying the
// receiver, so a configured Client is safe to share across goroutines and reuse
// as an API template:
//
//	github := httpclient.BaseURL("https://api.github.com").Token(token).AcceptJSON()
//
//	user, err := github.Get(ctx, "/user")
//	repos, err := github.Get(ctx, "/user/repos")
//
// By default, requests wait up to 30 seconds for the full response, up to 10
// seconds to establish a connection, and follow up to 10 redirects.
type Client struct {
	// app reports whether a package function started the client. Such a
	// client holds only changes, its options, which each request applies
	// to the client of the application that its ctx carries.
	app     bool
	changes []func(c *Client)

	logger   *slog.Logger
	basePath string
	// fake is shared by the clients made from this one, so a fake that a
	// test installs answers them all.
	fake *fake.Slot[Fake]

	transport     http.RoundTripper
	checkRedirect func(req *http.Request, via []*http.Request) error
	timeout       time.Duration
	totalTimeout  time.Duration
	beforeSending []func(req *http.Request) error
	afterResponse []func(res *Response)
	// pool is the transport that New made, which dials with each
	// request's connectTimeout.
	pool           *http.Transport
	connectTimeout time.Duration

	baseURL          string
	header           http.Header
	query            url.Values
	params           map[string]string
	payload          payload
	attachments      []attachment
	retry            retry
	retryWhen        func(err error, attempt int) bool
	ensureSuccessful bool
	redactURL        bool

	// err is the first invalid option, which every request fails with.
	err error
}

// Options configures a standalone [Client] created with [New], such as the
// client created by laravel.New for an application.
type Options struct {
	// BasePath is the directory against which relative file paths for
	// [Client.BodyFile] and [AttachFile] are resolved. An empty value uses the
	// current working directory.
	BasePath string
	// Logger receives a debug log entry for each request attempt. When nil,
	// [slog.Default] is used.
	Logger *slog.Logger
	// UserAgent is the default User-Agent header sent when a request does not
	// set its own. An empty value defaults to "Laravel-Go".
	UserAgent string
}

// Fake intercepts outgoing HTTP requests in tests, recording requests and
// returning canned responses instead of contacting the network. Install one
// through [Client.Fake] or httpclienttest.New.
type Fake interface {
	// Transport returns an [http.RoundTripper] that answers faked requests and
	// delegates allowed requests to next.
	Transport(next http.RoundTripper) http.RoundTripper
}

// ErrNotFaked is returned when a [Fake] cannot answer a request, either because
// stray requests are blocked and no pattern matched or because a configured
// response sequence has been exhausted. Retries do not retry ErrNotFaked.
var ErrNotFaked error = notFaked{}

type notFaked struct{}

func (notFaked) Error() string { return "httpclient: no fake answers the request" }

// TraceSummary describes a stray request for its span.
func (notFaked) TraceSummary() (string, string) { return "stray", "no fake answers the HTTP request" }

// New creates a standalone [Client] with default timeouts (30 seconds overall,
// 10 seconds to connect) using the provided [Options].
func New(options Options) *Client {
	pool := newTransport()

	return &Client{
		logger:         cmp.Or(options.Logger, slog.Default()),
		basePath:       options.BasePath,
		fake:           &fake.Slot[Fake]{},
		transport:      pool,
		pool:           pool,
		connectTimeout: 10 * time.Second,
		timeout:        30 * time.Second,
		header:         http.Header{"User-Agent": {cmp.Or(options.UserAgent, "Laravel-Go")}},
	}
}

// Fake installs f to intercept requests sent by c and any clients derived from
// c. If a fake is already installed, Fake leaves it unchanged and returns
// false.
func (c *Client) Fake(f Fake) bool {
	return c.fake.Set(f)
}

// connectTimeoutKey carries a request's connect timeout in its context.
type connectTimeoutKey struct{}

// newTransport returns a transport with its own connections, which waits as
// long as each request's [Client.ConnectTimeout] to connect.
func newTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		timeout, _ := ctx.Value(connectTimeoutKey{}).(time.Duration)
		dialer := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}

		return dialer.DialContext(ctx, network, address)
	}

	return transport
}

// with returns a copy of c changed by change. Slices and maps are copied
// before change sees them, so the copy never changes c.
func (c *Client) with(change func(c *Client)) *Client {
	if c.app {
		return &Client{app: true, changes: append(slices.Clip(c.changes), change)}
	}

	next := *c
	next.header = c.header.Clone()
	next.query = maps.Clone(c.query)
	next.params = maps.Clone(c.params)
	next.beforeSending = slices.Clip(c.beforeSending)
	next.afterResponse = slices.Clip(c.afterResponse)
	next.attachments = slices.Clip(c.attachments)
	change(&next)

	return &next
}

// invalid returns a copy of c whose requests fail with err, unless an
// earlier option was invalid.
func (c *Client) invalid(err error) *Client {
	return c.with(func(c *Client) {
		c.err = cmp.Or(c.err, err)
	})
}

// BaseURL returns a [Client] that resolves relative URLs against base. For
// example, with "https://api.example.com/v1", Get(ctx, "/users") requests
// "https://api.example.com/v1/users". Any query parameters on base are placed
// before those on the request URL. Absolute URLs starting with http:// or
// https:// are used as given.
func (c *Client) BaseURL(base string) *Client {
	return c.with(func(c *Client) { c.baseURL = base })
}

// Header returns a [Client] that sets HTTP header name to value, replacing any
// previous value for that header. If name is not a valid HTTP token or value
// contains invalid control characters, sending a request fails with an error.
func (c *Client) Header(name, value string) *Client {
	if !validHeaderName(name) {
		return c.invalid(fmt.Errorf("httpclient: %q isn't a valid header name", name))
	}
	if strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
		return c.invalid(fmt.Errorf("httpclient: the %s header's value isn't valid", name))
	}

	return c.with(func(c *Client) { c.header.Set(name, value) })
}

// Headers returns a [Client] that sets each header in headers, replacing any
// previous values for those keys. Invalid names or values fail when a request
// is sent.
func (c *Client) Headers(headers map[string]string) *Client {
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		c = c.Header(name, headers[name])
	}

	return c
}

// Accept returns a [Client] that sets the Accept header to contentType.
func (c *Client) Accept(contentType string) *Client {
	return c.Header("Accept", contentType)
}

// AcceptJSON returns a [Client] that sets the Accept header to
// "application/json".
func (c *Client) AcceptJSON() *Client {
	return c.Accept("application/json")
}

// Token returns a [Client] that sets the Authorization header to a bearer
// token ("Bearer <token>").
func (c *Client) Token(token string) *Client {
	return c.Header("Authorization", "Bearer "+token)
}

// BasicAuth returns a [Client] that sets the Authorization header for HTTP
// Basic authentication using username and password.
func (c *Client) BasicAuth(username, password string) *Client {
	return c.Header("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
}

// UserAgent returns a [Client] that sets the User-Agent header.
func (c *Client) UserAgent(userAgent string) *Client {
	return c.Header("User-Agent", userAgent)
}

// Query returns a [Client] that appends values to each request's query string
// after any parameters already present in the URL. Repeated calls accumulate
// parameters.
func (c *Client) Query(values url.Values) *Client {
	return c.with(func(c *Client) {
		if c.query == nil {
			c.query = url.Values{}
		}
		for key, list := range values {
			c.query[key] = append(slices.Clip(c.query[key]), list...)
		}
	})
}

// QueryParam returns a [Client] that appends a single query parameter to each
// request's query string, matching [Client.Query]:
//
//	res, err := httpclient.QueryParam("page", "2").QueryParam("per_page", "50").Get(r, url)
func (c *Client) QueryParam(key, value string) *Client {
	return c.Query(url.Values{key: {value}})
}

// URLParameters returns a [Client] that substitutes {name} placeholders in the
// request URL using alternating name-value pairs:
//
//	res, err := httpclient.URLParameters("owner", owner, "repo", repo).Get(ctx, "https://api.github.com/repos/{owner}/{repo}")
//
// Standard {name} placeholders percent-encode values for a single path segment
// and reject empty strings, ".", and ".." so values cannot traverse paths. Use
// {+name} to insert a pre-structured value such as a full base URL without
// escaping reserved characters. An odd number of arguments or a missing
// placeholder value causes sending the request to return an error.
func (c *Client) URLParameters(pairs ...any) *Client {
	if len(pairs)%2 != 0 {
		return c.invalid(fmt.Errorf("httpclient: give the URL parameters as names and values in pairs"))
	}

	return c.with(func(c *Client) {
		if c.params == nil {
			c.params = map[string]string{}
		}
		for i := 0; i < len(pairs); i += 2 {
			c.params[fmt.Sprint(pairs[i])] = fmt.Sprint(pairs[i+1])
		}
	})
}

// JSON returns a [Client] that encodes body as JSON with Content-Type
// "application/json". If body cannot be marshaled to JSON, sending a request
// returns the encoding error.
func (c *Client) JSON(body any) *Client {
	encoded, err := json.Marshal(body)
	if err != nil {
		return c.invalid(fmt.Errorf("httpclient: the JSON body can't be encoded: %w", err))
	}

	return c.Body(encoded, "application/json")
}

// Form returns a [Client] that sends values as an
// "application/x-www-form-urlencoded" request body. When combined with
// [Client.Attach], the fields are encoded into a multipart form alongside the
// attached files.
func (c *Client) Form(values url.Values) *Client {
	return c.with(func(c *Client) { c.payload = payload{form: values} })
}

// Body returns a [Client] that sends raw bytes with the given contentType.
func (c *Client) Body(body []byte, contentType string) *Client {
	return c.with(func(c *Client) {
		c.payload = payload{bytes: body, contentType: contentType}
	})
}

// BodyFile returns a [Client] that streams the file at path as the request body
// directly from disk rather than buffering it in memory. Relative paths are
// resolved against the application's base path.
func (c *Client) BodyFile(path, contentType string) *Client {
	return c.with(func(c *Client) {
		c.payload = payload{file: path, contentType: contentType}
	})
}

// Attach returns a [Client] that attaches file under form field in a multipart
// request alongside any [Client.Form] fields. Call Attach multiple times to
// upload several files, reusing the same field name when sending multiple files
// under one field.
func (c *Client) Attach(field string, file Attachment) *Client {
	return c.with(func(c *Client) {
		c.attachments = append(c.attachments, attachment{field: field, Attachment: file})
	})
}

// Timeout returns a [Client] whose requests time out after waiting this long
// for the entire response, replacing the 30-second default. Pass 0 for no
// limit. For [Client.Stream] responses, Timeout limits the idle wait between
// body reads rather than the total download duration.
func (c *Client) Timeout(timeout time.Duration) *Client {
	return c.with(func(c *Client) { c.timeout = timeout })
}

// TotalTimeout returns a [Client] that caps total elapsed time across all
// [Client.Retry] attempts and the backoff waits between them:
//
//	httpclient.Timeout(2*time.Second).Retry(5, 200*time.Millisecond).TotalTimeout(5*time.Second)
//
// Each attempt uses the shorter of [Client.Timeout] and the remaining budget,
// and retries stop early if the next backoff wait would exceed the deadline.
// Pass 0 (the default) for no overall limit.
func (c *Client) TotalTimeout(timeout time.Duration) *Client {
	return c.with(func(c *Client) { c.totalTimeout = timeout })
}

// ConnectTimeout returns a [Client] that waits up to timeout to establish TCP
// connections, replacing the 10-second default and any previous
// [Client.Transport]. Pass 0 for no connection timeout. Requests still share
// the client's pool of idle connections, whatever their connect timeouts.
func (c *Client) ConnectTimeout(timeout time.Duration) *Client {
	return c.with(func(c *Client) {
		c.transport = c.pool
		c.connectTimeout = timeout
	})
}

// Transport returns a [Client] that sends requests through transport, such as
// an [*http.Transport] configured with a proxy, custom root CAs, or client
// certificates. Fakes installed in tests still wrap and intercept requests sent
// through a custom transport.
func (c *Client) Transport(transport http.RoundTripper) *Client {
	return c.with(func(c *Client) { c.transport = transport })
}

// CheckRedirect returns a [Client] that uses policy to decide whether to follow
// redirects, matching [http.Client.CheckRedirect]. Return
// [http.ErrUseLastResponse] to disable redirect following.
func (c *Client) CheckRedirect(policy func(req *http.Request, via []*http.Request) error) *Client {
	return c.with(func(c *Client) { c.checkRedirect = policy })
}

// Retry returns a [Client] that makes up to times total attempts when a request
// fails to connect or receives a non-2xx status code, enabling
// [Client.EnsureSuccessful] automatically.
//
// Provide one wait duration for a fixed backoff, or multiple durations to step
// through them in order and repeat the final duration for remaining retries:
//
//	httpclient.Retry(3, 100*time.Millisecond)
//	httpclient.Retry(5, 100*time.Millisecond, 200*time.Millisecond, 400*time.Millisecond, 800*time.Millisecond)
//
// If all attempts fail, the request returns the last attempt's error. Requests
// are not retried when ctx is canceled, when client options are invalid, or
// when a fake returns [ErrNotFaked].
//
// When a 429 or 503 response includes a Retry-After header (seconds or HTTP
// date), Retry waits at least that long before the next attempt. If the
// requested delay exceeds [Client.Timeout] (or the configured backoff when
// Timeout is 0), Retry returns the [*StatusError] immediately instead of
// waiting. When [Client.TotalTimeout] is set, retries stop whenever the next
// wait would extend past the total deadline. Inspect the header on the returned
// error with [Response.RetryAfter].
//
// Faked requests skip sleeping between attempts, but skipped waits still count
// against [Client.TotalTimeout] so tests observe the same attempt count.
func (c *Client) Retry(times int, waits ...time.Duration) *Client {
	return c.with(func(c *Client) {
		c.retry = retry{times: times, waits: waits}
		c.ensureSuccessful = true
	})
}

// RetryWhen returns a [Client] that retries a failed attempt only when retry
// returns true. The attempt number starts at 1:
//
//	httpclient.Retry(3, 100*time.Millisecond).RetryWhen(func(err error, attempt int) bool {
//		var failed *httpclient.ConnectionError
//		return errors.As(err, &failed)
//	})
func (c *Client) RetryWhen(retry func(err error, attempt int) bool) *Client {
	return c.with(func(c *Client) { c.retryWhen = retry })
}

// EnsureSuccessful returns a [Client] whose requests return a [*StatusError]
// whenever the response status code is outside the 2xx range.
func (c *Client) EnsureSuccessful() *Client {
	return c.with(func(c *Client) { c.ensureSuccessful = true })
}

// RedactURL returns a [Client] that omits each request URL's path, query
// string, and fragment from traces, debug logs, and error messages, keeping
// only its scheme and host (such as "https://hooks.slack.com"). Use RedactURL
// for URLs whose path carries a secret, such as Slack or Discord incoming
// webhooks.
func (c *Client) RedactURL() *Client {
	return c.with(func(c *Client) { c.redactURL = true })
}

// BeforeSending returns a [Client] that invokes hook on each attempt's
// [*http.Request] immediately before sending it, such as to add headers or sign
// the request. Hooks run in registration order; if a hook returns an error, the
// request fails immediately without retrying. Check req.URL to restrict a hook
// to a specific host:
//
//	client.BeforeSending(func(req *http.Request) error {
//		if req.URL.Host == "api.example.com" {
//			req.Header.Set("X-Tenant", "acme")
//		}
//		return nil
//	})
//
// To inspect the request body without consuming it, call req.GetBody.
func (c *Client) BeforeSending(hook func(req *http.Request) error) *Client {
	return c.with(func(c *Client) { c.beforeSending = append(c.beforeSending, hook) })
}

// AfterResponse returns a [Client] that invokes hook after every response,
// including retried attempts and faked responses, such as to record metrics.
// For [Client.Stream] responses, res.Body is nil unless the status code failed
// [Client.EnsureSuccessful].
func (c *Client) AfterResponse(hook func(res *Response)) *Client {
	return c.with(func(c *Client) { c.afterResponse = append(c.afterResponse, hook) })
}

// Get sends an HTTP GET request to url, following [Client.Send].
func (c *Client) Get(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Get").Send(ctx, http.MethodGet, url)
}

// Head sends an HTTP HEAD request to url, following [Client.Send].
func (c *Client) Head(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Head").Send(ctx, http.MethodHead, url)
}

// Post sends an HTTP POST request to url, following [Client.Send]. Attach a
// request body first with [Client.JSON], [Client.Form], [Client.Body], or
// [Client.BodyFile].
func (c *Client) Post(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Post").Send(ctx, http.MethodPost, url)
}

// Put sends an HTTP PUT request to url, following [Client.Send].
func (c *Client) Put(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Put").Send(ctx, http.MethodPut, url)
}

// Patch sends an HTTP PATCH request to url, following [Client.Send].
func (c *Client) Patch(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Patch").Send(ctx, http.MethodPatch, url)
}

// Delete sends an HTTP DELETE request to url, following [Client.Send].
func (c *Client) Delete(ctx context.Context, url string) (*Response, error) {
	return c.in(ctx, "httpclient.Delete").Send(ctx, http.MethodDelete, url)
}

// GetJSON sends an HTTP GET request to url, fails with a [*StatusError] if the
// status code is not 2xx, and decodes the response body as T with
// [Response.JSON]:
//
//	user, err := httpclient.Token(token).GetJSON[GitHubUser](r, "https://api.github.com/user")
func (c *Client) GetJSON[T any](ctx context.Context, url string) (T, error) {
	return sendJSON[T](c, ctx, http.MethodGet, url, "httpclient.GetJSON")
}

// PostJSON sends an HTTP POST request to url, fails with a [*StatusError] if
// the status code is not 2xx, and decodes the response body as T with
// [Response.JSON]. Attach a request body first with [Client.JSON],
// [Client.Form], [Client.Body], or [Client.BodyFile].
func (c *Client) PostJSON[T any](ctx context.Context, url string) (T, error) {
	return sendJSON[T](c, ctx, http.MethodPost, url, "httpclient.PostJSON")
}

// PutJSON sends an HTTP PUT request to url, fails with a [*StatusError] if the
// status code is not 2xx, and decodes the response body as T with
// [Response.JSON].
func (c *Client) PutJSON[T any](ctx context.Context, url string) (T, error) {
	return sendJSON[T](c, ctx, http.MethodPut, url, "httpclient.PutJSON")
}

// PatchJSON sends an HTTP PATCH request to url, fails with a [*StatusError] if
// the status code is not 2xx, and decodes the response body as T with
// [Response.JSON].
func (c *Client) PatchJSON[T any](ctx context.Context, url string) (T, error) {
	return sendJSON[T](c, ctx, http.MethodPatch, url, "httpclient.PatchJSON")
}

// DeleteJSON sends an HTTP DELETE request to url, fails with a [*StatusError]
// if the status code is not 2xx, and decodes the response body as T with
// [Response.JSON].
func (c *Client) DeleteJSON[T any](ctx context.Context, url string) (T, error) {
	return sendJSON[T](c, ctx, http.MethodDelete, url, "httpclient.DeleteJSON")
}

func sendJSON[T any](c *Client, ctx context.Context, method, url, caller string) (T, error) {
	var zero T
	res, err := c.in(ctx, caller).Send(ctx, method, url)
	if err != nil {
		return zero, err
	}
	if err := res.EnsureSuccessful(); err != nil {
		return zero, err
	}

	return res.JSON[T]()
}

// Send executes an HTTP request with method and url, buffering the entire
// response body into a [*Response]. Any HTTP status returns a Response and a
// nil error unless [Client.EnsureSuccessful] or [Client.Retry] is enabled, in
// which case non-2xx statuses return a [*StatusError].
//
// Send returns a [*ConnectionError] if no response is received after any
// configured retries. If c was created via a package-level helper, Send panics
// when ctx does not carry an application scope.
func (c *Client) Send(ctx context.Context, method, url string) (*Response, error) {
	res, err := c.in(ctx, "httpclient.Send").send(ctx, method, url, false)
	if err != nil {
		return nil, err
	}

	return res.response, nil
}

// Stream executes an HTTP request and returns the [*http.Response] as soon as
// response headers arrive so you can read large downloads or [Events]
// incrementally. Always close res.Body when finished.
//
// Retries, [Client.EnsureSuccessful], and fakes behave the same as in
// [Client.Send]. When a non-2xx status fails the request, the [*StatusError]
// buffers up to 8 KiB of the response body for diagnostics. If c was created
// via a package-level helper, Stream panics when ctx does not carry an
// application scope.
func (c *Client) Stream(ctx context.Context, method, url string) (*http.Response, error) {
	res, err := c.in(ctx, "httpclient.Stream").send(ctx, method, url, true)
	if err != nil {
		return nil, err
	}

	return res.stream, nil
}

// in returns the client that sends c's requests: c, or the client of
// ctx's application with c's options when a package function started c.
// function names the exported function that sends, for the panic when ctx
// carries no application.
func (c *Client) in(ctx context.Context, function string) *Client {
	if !c.app {
		return c
	}

	client := scope.Get[interface{ HTTP() *Client }](ctx, function).HTTP()
	for _, change := range c.changes {
		client = client.with(change)
	}

	return client
}

// validHeaderName reports whether name is an HTTP token.
func validHeaderName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return r > 0x7e || r <= ' ' || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r)
	})
}
