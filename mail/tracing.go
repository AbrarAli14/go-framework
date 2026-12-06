package mail

import (
	"context"

	otelattr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/telemetry"
)

// startRender starts the mail.render span of the email with this ID, which
// the mailable named mailable builds, or returns a nil span when ctx has no
// span to be its parent. Spans carry IDs and type names, never addresses,
// subjects, or bodies.
func startRender(ctx context.Context, id, mailable string) (context.Context, trace.Span) {
	tracer := telemetry.Child(ctx)
	if tracer == nil {
		return ctx, nil
	}

	return tracer.Start(ctx, "mail.render", trace.WithAttributes(
		otelattr.String("mail.mailable", mailable),
		otelattr.String("mail.message.id", id),
	))
}

// startSend starts the mail.send span of an email that the mailer named
// mailer sends through transport, or returns a nil span when ctx has no
// span to be its parent.
func startSend(ctx context.Context, mailer string, transport Transport, email *Email) (context.Context, trace.Span) {
	tracer := telemetry.Child(ctx)
	if tracer == nil {
		return ctx, nil
	}

	return tracer.Start(ctx, "mail.send", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		otelattr.String("mail.mailer", mailer),
		otelattr.String("mail.transport", transportName(transport)),
		otelattr.String("mail.message.id", email.ID),
		otelattr.Int("mail.recipients", email.recipients()),
	))
}

func endSpan(span trace.Span, err error) {
	if span != nil {
		telemetry.End(span, err)
	}
}

// transportName names a transport for its spans: log or failover for this
// package's transports, and the package's name for another's, such as
// resend or ses.
func transportName(transport Transport) string {
	switch transport.(type) {
	case LogTransport, *LogTransport:
		return "log"
	case failover:
		return "failover"
	}

	return telemetry.Provider(transport)
}
