package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/cause"
	"go.laravel.com/internal/telemetry"
)

// errorBodyLimit is how much of a failed streamed response's body its
// error holds.
const errorBodyLimit = 8 << 10

// errTimedOut is the cause of an attempt's context when its timeout passes.
var errTimedOut = errors.New("timed out")

// sent is a request's outcome: a whole response, or a streamed one.
type sent struct {
	response *Response
	stream   *http.Response
}

func (c *Client) send(ctx context.Context, method, rawURL string, streaming bool) (result sent, err error) {
	if c.err != nil {
		return sent{}, invalidError{c.err}
	}
	u, err := c.resolve(rawURL)
	if err != nil {
		return sent{}, invalidError{err}
	}
	body, err := c.body()
	if err != nil {
		return sent{}, invalidError{err}
	}

	transport := c.transport
	fake, faked := c.fake.Get()
	if faked {
		transport = fake.Transport(transport)
	}
	client := &http.Client{Transport: transport, CheckRedirect: c.checkRedirect}

	var deadline time.Time
	if c.totalTimeout > 0 {
		deadline = time.Now().Add(c.totalTimeout)
	}
	for attempt := 1; ; attempt++ {
		spanCtx, span := c.startSpan(ctx, method, u, attempt)
		result, err = c.attempt(spanCtx, client, method, u, body, streaming, c.attemptTimeout(deadline))
		// A streamed response's span lasts until its body is read or
		// closed.
		if idle, ok := streamed(result, err); ok && span != nil {
			idle.span, idle.failed = span, recordOutcome(span, result, nil)
		} else {
			endSpan(span, result, err)
		}
		wait, again := c.retryWait(ctx, err, attempt, deadline)
		if !again {
			return result, err
		}
		// A fake answers at once, so a test doesn't wait for its retries,
		// but the skipped wait still counts toward the total timeout, so a
		// faked request stops retrying where a real one would.
		if faked {
			if !deadline.IsZero() {
				deadline = deadline.Add(-wait)
			}
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return sent{}, &ConnectionError{URL: c.displayURL(u), Err: cause.Of(ctx)}
		case <-timer.C:
		}
	}
}

// streamed returns the body of a streamed response that an attempt
// returned.
func streamed(result sent, err error) (*idleBody, bool) {
	if err != nil || result.stream == nil {
		return nil, false
	}
	idle, ok := result.stream.Body.(*idleBody)

	return idle, ok
}

// attemptTimeout returns how long an attempt that starts now may take: its
// timeout, cut to what's left before deadline, if any.
func (c *Client) attemptTimeout(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return c.timeout
	}
	left := max(time.Until(deadline), time.Nanosecond)
	if c.timeout == 0 {
		return left
	}

	return min(left, c.timeout)
}

// retryWait returns how long to wait before trying a request again after
// it failed with err on this attempt, and false when it isn't tried again.
// A Retry-After header can lengthen the wait.
func (c *Client) retryWait(ctx context.Context, err error, attempt int, deadline time.Time) (time.Duration, bool) {
	var connection *ConnectionError
	var status *StatusError
	if attempt >= c.retry.times || ctx.Err() != nil || !errors.As(err, &connection) && !errors.As(err, &status) {
		return 0, false
	}
	if c.retryWhen != nil && !c.retryWhen(err, attempt) {
		return 0, false
	}

	backoff := c.retry.wait(attempt)
	var asked time.Duration
	if status != nil {
		asked, _ = status.Response.RetryAfter(ctx)
	}
	wait := max(backoff, asked)
	if !deadline.IsZero() {
		return wait, wait < time.Until(deadline)
	}

	return wait, asked <= backoff || c.timeout > 0 && asked <= c.timeout
}

// attempt sends a request once, waiting up to timeout for its response.
func (c *Client) attempt(ctx context.Context, client *http.Client, method string, u *url.URL, body *outgoing, streaming bool, timeout time.Duration) (sent, error) {
	attemptCtx, cancel := context.WithCancelCause(context.WithValue(ctx, connectTimeoutKey{}, c.connectTimeout))
	watch := watch(timeout, cancel)
	done := func() {
		watch.stop()
		cancel(nil)
	}

	req, err := c.request(attemptCtx, method, u, body)
	if err != nil {
		done()
		return sent{}, err
	}

	started := time.Now()
	hres, err := client.Do(req)
	if err != nil {
		done()
		err = connectionError(ctx, attemptCtx, c.displayURL(u), err)
		c.log(ctx, req, 0, err, started)
		return sent{}, err
	}

	res := &Response{Status: hres.StatusCode, Header: hres.Header, URL: u, redactURL: c.redactURL}
	if hres.Request != nil {
		res.URL = hres.Request.URL
	}
	failed := c.ensureSuccessful && !res.Successful()
	switch {
	case !streaming:
		res.Body, err = io.ReadAll(hres.Body)
		hres.Body.Close()
		done()
		if err != nil {
			err = connectionError(ctx, attemptCtx, c.displayURL(u), err)
			c.log(ctx, req, 0, err, started)
			return sent{}, err
		}
	case failed:
		// A diagnostic body mustn't hide the status, or grow without a bound.
		res.Body, _ = io.ReadAll(io.LimitReader(hres.Body, errorBodyLimit))
		hres.Body.Close()
		done()
	default:
		watch.reset()
		hres.Body = &idleBody{ReadCloser: hres.Body, ctx: attemptCtx, url: c.displayURL(u), done: done, watch: watch}
	}
	c.log(ctx, req, res.Status, nil, started)

	for _, hook := range c.afterResponse {
		hook(res)
	}
	if failed {
		return sent{}, &StatusError{Response: res}
	}

	return sent{response: res, stream: hres}, nil
}

// request returns the request for one attempt, after the client's
// BeforeSending hooks.
func (c *Client) request(ctx context.Context, method string, u *url.URL, body *outgoing) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		if c.redactURL {
			err = withoutURL(err)
		}
		return nil, invalidError{fmt.Errorf("httpclient: the request to %s can't be made: %w", c.displayURL(u), err)}
	}
	req.Header = c.header.Clone()
	telemetry.Propagator.Inject(ctx, propagation.HeaderCarrier(req.Header))

	if body != nil {
		contents, err := body.open()
		if err != nil {
			return nil, invalidError{err}
		}
		req.Body, req.GetBody, req.ContentLength = contents, body.open, body.length
		if body.length == 0 {
			contents.Close()
			req.Body = http.NoBody
		}
		// A multipart form's type names its boundary, so nothing may replace it.
		if req.Header.Get("Content-Type") == "" || strings.HasPrefix(body.contentType, "multipart/") {
			req.Header.Set("Content-Type", body.contentType)
		}
	}

	for _, hook := range c.beforeSending {
		if err := hook(req); err != nil {
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, err
		}
	}

	return req, nil
}

// invalidError is a request that's never sent, because its URL, a header,
// or its body is invalid, and whose message may quote them.
type invalidError struct{ error }

func (e invalidError) Unwrap() error { return e.error }

// TraceSummary describes the request without quoting it.
func (invalidError) TraceSummary() (string, string) { return "invalid", "the HTTP request is invalid" }

// connectionError returns the error of an attempt that got no response.
func connectionError(ctx, attemptCtx context.Context, target string, err error) error {
	// The standard error repeats the URL with its query string.
	err = withoutURL(err)
	if errors.Is(err, ErrNotFaked) {
		return err
	}

	failed := &ConnectionError{URL: target, Err: err}
	var netErr net.Error
	switch {
	case ctx.Err() != nil:
		failed.Err = cause.Of(ctx)
	case context.Cause(attemptCtx) == errTimedOut:
		failed.Err, failed.timeout = context.DeadlineExceeded, true
	case errors.As(err, &netErr) && netErr.Timeout():
		failed.timeout = true
	}

	return failed
}

func (c *Client) log(ctx context.Context, req *http.Request, status int, err error, started time.Time) {
	elapsed := time.Since(started)
	durationMS := float64(elapsed.Microseconds()) / 1000
	target := req.Method + " " + c.displayURL(req.URL)
	if err != nil {
		c.logger.DebugContext(ctx, target+" failed", "error", err, "duration_ms", durationMS)
		return
	}

	c.logger.DebugContext(ctx, fmt.Sprintf("%s %d", target, status), "status", status, "duration_ms", durationMS)
}

// A watchdog cancels an attempt once its timeout passes without a reset.
type watchdog struct {
	timeout time.Duration
	timer   *time.Timer
}

// watch returns a watchdog that calls cancel once timeout passes. Zero
// means no limit.
func watch(timeout time.Duration, cancel context.CancelCauseFunc) *watchdog {
	w := &watchdog{timeout: timeout}
	if timeout > 0 {
		w.timer = time.AfterFunc(timeout, func() { cancel(errTimedOut) })
	}

	return w
}

func (w *watchdog) reset() {
	if w.timer != nil {
		w.timer.Reset(w.timeout)
	}
}

func (w *watchdog) stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}

// An idleBody is a streamed response's body, whose timeout limits each wait
// for more of it rather than the whole of it.
type idleBody struct {
	io.ReadCloser
	ctx      context.Context
	url      string
	done     func()
	watch    *watchdog
	span     trace.Span
	spanOnce sync.Once
	// failed is what fails the span once the body ends without an error of
	// its own, such as a 5xx status.
	failed error
}

func (b *idleBody) finishSpan(err error) {
	if b.span == nil {
		return
	}
	b.spanOnce.Do(func() {
		if err == nil || errors.Is(err, io.EOF) {
			err = b.failed
		}
		telemetry.End(b.span, err)
	})
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == nil {
		b.watch.reset()
		return n, nil
	}
	if err != io.EOF && context.Cause(b.ctx) == errTimedOut {
		err = &ConnectionError{URL: b.url, Err: context.DeadlineExceeded, timeout: true}
	}
	b.finishSpan(err)

	return n, err
}

func (b *idleBody) Close() error {
	b.done()
	err := b.ReadCloser.Close()
	b.finishSpan(nil)

	return err
}
