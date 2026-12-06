package httpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/telemetry"
)

// startSpan starts the span of one attempt of a request, as a child of
// ctx's span, so each attempt is a span of its own that sends its own
// traceparent. It returns a nil span when ctx has no span.
func (c *Client) startSpan(ctx context.Context, method string, u *url.URL, attempt int) (context.Context, trace.Span) {
	tracer := telemetry.Child(ctx)
	if tracer == nil {
		return ctx, nil
	}
	attrs := telemetry.MethodAttributes(method)
	attrs = append(attrs,
		attribute.String("url.full", c.spanURL(u)),
		attribute.String("server.address", u.Hostname()),
	)
	if port, err := strconv.Atoi(u.Port()); err == nil {
		attrs = append(attrs, attribute.Int("server.port", port))
	} else {
		switch u.Scheme {
		case "http":
			attrs = append(attrs, attribute.Int("server.port", 80))
		case "https":
			attrs = append(attrs, attribute.Int("server.port", 443))
		}
	}
	if attempt > 1 {
		attrs = append(attrs, attribute.Int("http.request.resend_count", attempt-1))
	}

	return tracer.Start(ctx, telemetry.SpanMethod(method), trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
}

// spanURL returns u for a span's url.full: without user info or a
// fragment, and with each query string value replaced by REDACTED, keeping
// the parameters' names. When c redacts URLs, spanURL returns only the scheme
// and host.
func (c *Client) spanURL(u *url.URL) string {
	if c.redactURL {
		return originURL(u)
	}
	redacted := *u
	redacted.User, redacted.Fragment, redacted.RawFragment = nil, "", ""
	if redacted.RawQuery != "" {
		params := strings.Split(redacted.RawQuery, "&")
		for i, param := range params {
			if name, _, ok := strings.Cut(param, "="); ok {
				params[i] = name + "=REDACTED"
			}
		}
		redacted.RawQuery = strings.Join(params, "&")
	}

	return redacted.String()
}

// recordOutcome records an attempt's HTTP status on span, and returns what
// fails the span: a 4xx or 5xx response, or the error of an attempt that got
// none.
func recordOutcome(span trace.Span, result sent, err error) error {
	status := 0
	if res := result.response; res != nil {
		status = res.Status
	} else if failed, ok := errors.AsType[*StatusError](err); ok {
		status = failed.Response.Status
	}
	if status > 0 {
		span.SetAttributes(attribute.Int("http.response.status_code", status))
	}
	if status >= 400 {
		return statusFailure(status)
	}

	return err
}

func endSpan(span trace.Span, result sent, err error) {
	if span != nil {
		telemetry.End(span, recordOutcome(span, result, err))
	}
}

func statusFailure(status int) telemetry.Failure {
	code := strconv.Itoa(status)

	return telemetry.Failure{Type: code, Description: "HTTP " + code}
}

// TraceSummary describes the failure by the response's status, never its
// body.
func (e *StatusError) TraceSummary() (string, string) {
	failure := statusFailure(e.Response.Status)

	return failure.Type, failure.Description
}

// TraceSummary describes the failure by its kind: timeout,
// connection_refused, tls, dns, or _OTHER.
func (e *ConnectionError) TraceSummary() (string, string) {
	switch {
	case e.timeout || errors.Is(e.Err, context.DeadlineExceeded):
		return "timeout", "timeout"
	case errors.Is(e.Err, syscall.ECONNREFUSED):
		return "connection_refused", "connection_refused"
	case isError[*net.DNSError](e.Err):
		return "dns", "dns"
	case isError[*tls.CertificateVerificationError](e.Err), isError[tls.RecordHeaderError](e.Err), isError[tls.AlertError](e.Err),
		isError[x509.UnknownAuthorityError](e.Err), isError[x509.HostnameError](e.Err), isError[x509.CertificateInvalidError](e.Err):
		return "tls", "tls"
	default:
		return "_OTHER", "_OTHER"
	}
}

func isError[T error](err error) bool {
	_, ok := errors.AsType[T](err)

	return ok
}

// TraceSummary describes the failure without the body that didn't decode.
func (e *DecodeError) TraceSummary() (string, string) {
	return "decode", "HTTP response decode failed"
}
