// Package tracing creates custom OpenTelemetry spans within your application's
// traces.
//
// When OTEL_EXPORTER_OTLP_ENDPOINT is set, Laravel exports traces automatically
// for HTTP requests, console commands, queued jobs, database queries, cache
// operations, and outgoing HTTP requests. Call [Start] to wrap a section of
// your own code in a span so traces show which operation triggered a slow query
// or external request:
//
//	ctx, span := tracing.Start(ctx, "PopularPosts", "user.id", user.ID)
//	defer span.End()
package tracing

import (
	"context"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"go.laravel.com/internal/telemetry"
)

// Span is an active OpenTelemetry span returned by [Start].
type Span = trace.Span

// Start creates a new span with the given name and optional attributes,
// returning a derived context that carries it. The span becomes a child of any
// active span in ctx, such as a request, command, or job span. When ctx has no
// active span, such as inside a long-running command, Start begins a new trace.
// Database queries, cache operations, and outgoing HTTP requests that use the
// returned context are recorded as children of the new span.
//
// Attributes may be passed as alternating key-value pairs (like [slog]), as
// [slog.Attr] values, or as OpenTelemetry [attribute.KeyValue] values:
//
//	ctx, span := tracing.Start(ctx, "PopularPosts", "user.id", user.ID, "limit", 10)
//	defer span.End()
//
// Always call span.End when the operation finishes. If the application is not
// exporting traces, Start returns ctx unchanged and a no-op span that records
// nothing.
func Start(ctx context.Context, name string, args ...any) (context.Context, Span) {
	tracer := telemetry.Tracer(ctx)
	if tracer == nil {
		return ctx, noop.Span{}
	}
	if len(args) == 0 {
		return tracer.Start(ctx, name)
	}

	return tracer.Start(ctx, name, trace.WithAttributes(parseAttrs(args)...))
}

func parseAttrs(args []any) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch a := args[i].(type) {
		case attribute.KeyValue:
			attrs = append(attrs, a)
		case slog.Attr:
			attrs = append(attrs, toAttribute(a.Key, a.Value))
		case string:
			if i+1 == len(args) {
				attrs = append(attrs, attribute.String("!BADKEY", a))
				break
			}
			i++
			attrs = append(attrs, toAttribute(a, slog.AnyValue(args[i])))
		default:
			attrs = append(attrs, attribute.String("!BADKEY", fmt.Sprint(a)))
		}
	}

	return attrs
}

// toAttribute converts value, which slog has normalized to its kinds, such
// as an int64 for any signed integer, to an OpenTelemetry attribute.
func toAttribute(key string, value slog.Value) attribute.KeyValue {
	switch value.Kind() {
	case slog.KindString:
		return attribute.String(key, value.String())
	case slog.KindBool:
		return attribute.Bool(key, value.Bool())
	case slog.KindInt64:
		return attribute.Int64(key, value.Int64())
	case slog.KindUint64:
		return attribute.Int64(key, int64(value.Uint64()))
	case slog.KindFloat64:
		return attribute.Float64(key, value.Float64())
	}
	switch v := value.Any().(type) {
	case []string:
		return attribute.StringSlice(key, v)
	case []int:
		return attribute.IntSlice(key, v)
	case []int64:
		return attribute.Int64Slice(key, v)
	case []float64:
		return attribute.Float64Slice(key, v)
	case []bool:
		return attribute.BoolSlice(key, v)
	}

	return attribute.String(key, value.String())
}
