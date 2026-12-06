package httpclient

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
)

// Response holds the status, headers, buffered body, and final URL of a
// completed HTTP request.
type Response struct {
	// Status is the HTTP status code, such as 200.
	Status int
	// Header contains the response headers.
	Header http.Header
	// Body contains the full response body bytes.
	Body []byte
	// URL is the final URL that answered the request after any redirects.
	URL *url.URL

	redactURL bool
}

// Successful reports whether the status code is in the 2xx range.
func (r *Response) Successful() bool {
	return r.Status >= 200 && r.Status < 300
}

// Redirect reports whether the status code is in the 3xx range. Because
// [Client] follows up to 10 redirects automatically, this is typically true
// only when redirect following is customized with [Client.CheckRedirect].
func (r *Response) Redirect() bool {
	return r.Status >= 300 && r.Status < 400
}

// Failed reports whether the status code is in the 4xx or 5xx range.
func (r *Response) Failed() bool {
	return r.ClientError() || r.ServerError()
}

// ClientError reports whether the status code is in the 4xx range.
func (r *Response) ClientError() bool {
	return r.Status >= 400 && r.Status < 500
}

// ServerError reports whether the status code is in the 5xx range.
func (r *Response) ServerError() bool {
	return r.Status >= 500 && r.Status < 600
}

// Text returns the response body as a string.
func (r *Response) Text() string {
	return string(r.Body)
}

// JSON unmarshals the response body as T regardless of status code. It returns
// a [*DecodeError] if the body is not valid JSON matching T:
//
//	user, err := res.JSON[GitHubUser]()
func (r *Response) JSON[T any]() (T, error) {
	var value T
	if err := json.Unmarshal(r.Body, &value); err != nil {
		return value, &DecodeError{URL: r.redactedURL(), Status: r.Status, Type: reflect.TypeFor[T]().String(), Body: summarize(r.Body), Err: err}
	}

	return value, nil
}

func (r *Response) redactedURL() string {
	return formatURL(r.URL, r.redactURL)
}

// EnsureSuccessful returns a [*StatusError] wrapping r if the status code is
// outside the 2xx range, or nil otherwise.
func (r *Response) EnsureSuccessful() error {
	if !r.Successful() {
		return &StatusError{Response: r}
	}

	return nil
}

// ConnectionError is returned when an HTTP request fails without receiving a
// response, such as a DNS lookup failure, unreachable host, TLS handshake
// error, timeout, or faked connection failure.
type ConnectionError struct {
	// URL is the target URL with credentials, query string, and fragment
	// redacted.
	URL string
	// Err is the underlying transport or context error.
	Err error

	timeout bool
}

// Error formats the connection failure with the redacted URL and reason.
func (e *ConnectionError) Error() string {
	reason := e.Err.Error()
	if e.timeout {
		reason = "it timed out"
	}

	return fmt.Sprintf("httpclient: the request to %s failed: %s", e.URL, reason)
}

// Unwrap returns the underlying transport or context error.
func (e *ConnectionError) Unwrap() error {
	return e.Err
}

// Timeout reports whether the request failed because a timeout elapsed.
func (e *ConnectionError) Timeout() bool {
	return e.timeout
}

// StatusError is returned when a response has a non-2xx status code and
// [Client.EnsureSuccessful] or [Client.Retry] is enabled. Its message includes
// the redacted URL, status code, and the beginning of the response body.
type StatusError struct {
	Response *Response
}

// Error formats the status failure with the redacted URL, status, and a body
// preview.
func (e *StatusError) Error() string {
	message := fmt.Sprintf("httpclient: the request to %s returned %d %s", e.Response.redactedURL(), e.Response.Status, http.StatusText(e.Response.Status))
	if summary := summarize(e.Response.Body); summary != "" {
		message += ": " + summary
	}

	return message
}

// Permanent reports whether retrying the request cannot succeed according to
// [PermanentStatus]. Queued mail, SMS, and notifications that fail with a
// permanent status error are not retried automatically.
func (e *StatusError) Permanent() bool {
	return PermanentStatus(e.Response.Status)
}

// PermanentStatus reports whether status indicates a non-retryable client
// error, defined as any 4xx status other than 408 (Request Timeout), 409
// (Conflict), and 429 (Too Many Requests).
func PermanentStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict && status != http.StatusTooManyRequests
}

// DecodeError is returned by [Response.JSON] when the response body cannot be
// decoded into the target Go value.
type DecodeError struct {
	// URL is the response URL with credentials, query string, and fragment
	// redacted.
	URL string
	// Status is the HTTP status code of the response.
	Status int
	// Type is the Go type name of the decoding target.
	Type string
	// Body is a truncated preview of the response body.
	Body string
	// Err is the underlying JSON unmarshaling error.
	Err error
}

// Error formats the decode failure with the redacted URL, status, target type,
// body preview, and underlying error.
func (e *DecodeError) Error() string {
	body := "its body is empty"
	if e.Body != "" {
		body = "its body starts: " + e.Body
	}

	return fmt.Sprintf("httpclient: the response from %s (%d) can't be decoded as %s (%s): %v", e.URL, e.Status, e.Type, body, e.Err)
}

// Unwrap returns the underlying JSON decoding error.
func (e *DecodeError) Unwrap() error {
	return e.Err
}

// summarize returns the start of a body, for error messages.
func summarize(body []byte) string {
	const length = 120

	text := []rune(strings.TrimSpace(string(body)))
	if len(text) > length {
		return string(text[:length]) + " (truncated...)"
	}

	return string(text)
}
