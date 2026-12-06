package web

import (
	"cmp"
	"net/http"
	"strconv"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/telemetry"
)

// startSpan starts the request's span, which continues the trace that the
// request's traceparent header names. Without a tracer, for a load
// balancer's health check, or for the hot-reload stream that debug mode
// serves, it returns hr as it is and a nil span.
func (k *Kernel) startSpan(hr *http.Request) (*http.Request, trace.Span) {
	if k.Tracer == nil || k.isHealthCheck(hr) || k.isReloadStream(hr) {
		return hr, nil
	}
	attrs := telemetry.MethodAttributes(hr.Method)
	attrs = append(attrs, attribute.String("url.path", hr.URL.Path))
	ctx := telemetry.Continue(telemetry.WithTracer(hr.Context(), k.Tracer), propagation.HeaderCarrier(hr.Header))
	ctx, span := k.Tracer.Start(ctx, telemetry.SpanMethod(hr.Method), trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))

	return hr.WithContext(ctx), span
}

// endSpan names the request's span after its route, and ends it with the
// status that was sent. A 5xx marks it as failed with the error that the
// response rendered, or with the status when it rendered none.
func endSpan(span trace.Span, r *Request, status int) {
	if span == nil {
		return
	}
	span.SetAttributes(attribute.String("url.scheme", scheme(r.state.secure)), attribute.Int("http.response.status_code", status))
	if route := r.state.route.URI; route != "" {
		span.SetName(telemetry.SpanMethod(r.Method) + " " + route)
		span.SetAttributes(attribute.String("http.route", route))
	}
	var failed error
	if status >= 500 {
		failed = cmp.Or(r.state.failure, error(telemetry.Failure{Type: strconv.Itoa(status), Description: http.StatusText(status)}))
	}
	telemetry.End(span, failed)
}
