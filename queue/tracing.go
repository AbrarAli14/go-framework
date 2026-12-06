package queue

import (
	"cmp"
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/telemetry"
)

// startSpan starts the span of one attempt of a job, which continues the
// trace of the span that dispatched it. Without a tracer it returns ctx as
// it is and a nil span.
func startSpan(ctx context.Context, p *payload, pl place, system string) (context.Context, trace.Span) {
	tracer := telemetry.Tracer(ctx)
	if tracer == nil {
		return ctx, nil
	}
	ctx = telemetry.Continue(ctx, propagation.MapCarrier(p.Trace))

	return tracer.Start(ctx, p.Job, trace.WithSpanKind(trace.SpanKindConsumer), trace.WithAttributes(
		attribute.String("messaging.system", system),
		attribute.String("messaging.operation.name", "process"),
		attribute.String("messaging.operation.type", "process"),
		attribute.String("messaging.destination.name", pl.queue),
		attribute.String("messaging.message.id", string(p.ID)),
	))
}

// messagingSystem names the backend that reserved job for OpenTelemetry's
// messaging.system attribute: aws_sqs for SQS and Laravel Cloud, redis for
// Redis, database for SQL databases, and the job's package name otherwise.
// It names the job rather than the connection's driver because a driver may
// wrap another, such as a Redis driver that connects on first use.
func messagingSystem(job Reserved) string {
	if _, ok := job.(*databaseJob); ok {
		return "database"
	}
	switch provider := telemetry.Provider(job); provider {
	case "sqsqueue":
		return "aws_sqs"
	case "redisqueue":
		return "redis"
	default:
		return provider
	}
}

// endSpan ends an attempt's span. A failed attempt or settlement error marks
// it as failed.
func endSpan(span trace.Span, res result, settleErr error) {
	if span == nil {
		return
	}
	var failed error
	if res.kind == ranFailed {
		failed = res.err
	}
	telemetry.End(span, cmp.Or(failed, settleErr))
}
