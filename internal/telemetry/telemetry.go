// Package telemetry carries the application's tracer in the context, for
// the framework's spans and package tracing's.
package telemetry

import (
	"context"
	"log/slog"
	"os"
	"path"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/symbol"
)

// Propagator reads and writes W3C Trace Context headers.
var Propagator propagation.TraceContext

type tracerKey struct{}

// WithTracer returns a copy of ctx whose spans the tracer starts.
func WithTracer(ctx context.Context, tracer trace.Tracer) context.Context {
	return context.WithValue(ctx, tracerKey{}, tracer)
}

// Tracer returns ctx's tracer, or nil when the application exports no
// traces.
func Tracer(ctx context.Context) trace.Tracer {
	tracer, _ := ctx.Value(tracerKey{}).(trace.Tracer)

	return tracer
}

// Child returns the tracer for a span inside ctx's span, or nil when ctx
// has no span. Queries, cache operations, and outgoing requests are spans
// only inside another, so a query outside any request, command, or job
// isn't traced.
func Child(ctx context.Context) trace.Tracer {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}

	return Tracer(ctx)
}

// Untraced returns a copy of ctx with no active span so child operations such
// as scheduler polling or queue bookkeeping do not record spans.
func Untraced(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(ctx, trace.SpanContext{})
}

// Continue returns ctx with the trace that carrier names, such as an
// incoming request's traceparent header, as its remote parent. A ctx that
// already has a span keeps it.
func Continue(ctx context.Context, carrier propagation.TextMapCarrier) context.Context {
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}

	return Propagator.Extract(ctx, carrier)
}

// ContinueFromEnv returns ctx with the trace named by the process's TRACEPARENT
// and TRACESTATE environment variables as its remote parent, when ctx has no
// active span.
func ContinueFromEnv(ctx context.Context) context.Context {
	carrier := propagation.MapCarrier{}
	for _, key := range []string{"traceparent", "tracestate"} {
		if value := os.Getenv(strings.ToUpper(key)); value != "" {
			carrier[key] = value
		}
	}

	return Continue(ctx, carrier)
}

// Carrier returns the trace context of ctx's span, for a queued job to
// continue, or nil when ctx has no span.
func Carrier(ctx context.Context) map[string]string {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}
	carrier := propagation.MapCarrier{}
	Propagator.Inject(ctx, carrier)

	return carrier
}

// Env returns TRACEPARENT and TRACESTATE environment entries for ctx's active
// span, or nil when ctx has no valid span.
func Env(ctx context.Context) []string {
	carrier := Carrier(ctx)
	if len(carrier) == 0 {
		return nil
	}
	env := make([]string, 0, len(carrier))
	for _, key := range []string{"traceparent", "tracestate"} {
		if value := carrier[key]; value != "" {
			env = append(env, strings.ToUpper(key)+"="+value)
		}
	}

	return env
}

// SetProviderMessageID attaches id as attrKey on ctx's active span when id is
// non-empty and the span is recording.
func SetProviderMessageID(ctx context.Context, attrKey, id string) {
	if id == "" {
		return
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(attribute.String(attrKey, id))
	}
}

// SpanMethod returns the method that names a span: one of the standard
// methods, or HTTP for any other, as the HTTP conventions name it.
func SpanMethod(method string) string {
	if method = standardMethod(method); method == "_OTHER" {
		return "HTTP"
	}

	return method
}

// MethodAttributes returns the HTTP method attributes for a span:
// http.request.method, and http.request.method_original for a method that
// isn't standard.
func MethodAttributes(raw string) []attribute.KeyValue {
	method := standardMethod(raw)
	attrs := []attribute.KeyValue{attribute.String("http.request.method", method)}
	if method == "_OTHER" && raw != "" {
		attrs = append(attrs, attribute.String("http.request.method_original", raw))
	}

	return attrs
}

// standardMethod returns method when it's one of the standard methods, or
// _OTHER, so a client's made-up methods don't each name spans of their own.
func standardMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE":
		return method
	}

	return "_OTHER"
}

// Provider returns the name of the package that defines v's type, such as
// resend for a *resend.Transport, for the span attribute that names the
// service a driver talks to. A type without a package is its own name.
func Provider(v any) string {
	typ := reflect.TypeOf(v)
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.PkgPath() == "" {
		return typ.String()
	}

	return path.Base(typ.PkgPath())
}

type logEventKey struct{}

// LogEvents records log lines as events on ctx's active span. It holds what a
// log handler's WithAttrs and WithGroup calls added: the attributes, and the
// group that later attributes go in. The zero LogEvents has neither.
type LogEvents struct {
	group string
	attrs []attribute.KeyValue
}

// WithAttrs returns e with attrs added in its group.
func (e LogEvents) WithAttrs(attrs []slog.Attr) LogEvents {
	e.attrs = slices.Clip(e.attrs)
	for _, attr := range attrs {
		e.attrs = appendEventAttr(e.attrs, e.group, attr)
	}

	return e
}

// WithGroup returns e with later attributes in the group name.
func (e LogEvents) WithGroup(name string) LogEvents {
	e.group = joinGroup(e.group, name)

	return e
}

// Add records record, with e's attributes, as an event on ctx's active span,
// and returns a context marking that this record has been recorded so nested
// handlers do not duplicate it.
//
// The app's own log lines are events as they are, since the app wrote them.
// The framework's lines export only the fields that [frameworkFields]
// lists, and each error as its [Summary] under whatever key it has, with SQL
// sanitized as a span's is, and a line logged with [LocalOnly] isn't an
// event. A third-party library's lines aren't events, since the framework
// can't vouch for what they quote.
func (e LogEvents) Add(ctx context.Context, record slog.Record) context.Context {
	if ctx.Value(logEventKey{}) != nil {
		return ctx
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return ctx
	}
	source := sourceOf(record.PC)
	fromFramework := source == framework
	if source == library || fromFramework && ctx.Value(localOnlyKey{}) != nil {
		return context.WithValue(ctx, logEventKey{}, true)
	}
	message := record.Message
	if err, ok := ctx.Value(loggedErrorKey{}).(error); ok && fromFramework {
		_, description := Summary(err)
		message = strings.ReplaceAll(message, err.Error(), description)
	}
	attrs := make([]attribute.KeyValue, 0, 1+len(e.attrs)+record.NumAttrs())
	attrs = append(attrs, attribute.String("level", record.Level.String()))
	attrs = append(attrs, e.attrs...)
	record.Attrs(func(attr slog.Attr) bool {
		if fromFramework {
			var ok bool
			if attr, ok = frameworkField(attr); !ok {
				return true
			}
		}
		attrs = appendEventAttr(attrs, e.group, attr)
		return true
	})
	span.AddEvent(message, trace.WithTimestamp(record.Time), trace.WithAttributes(attrs...))

	return context.WithValue(ctx, logEventKey{}, true)
}

// frameworkFields are the fields that the framework's log lines export as
// span event attributes: IDs, counts, durations, statuses, and names. Other
// fields, such as an email's addresses or an SMS's text, stay in the
// application's logs.
var frameworkFields = map[string]bool{
	"action": true, "asset": true, "attachments": true, "attempt": true, "batch": true, "callback": true,
	"channel": true, "channels": true, "dialect": true, "duration_ms": true, "error": true, "event": true,
	"exit_code": true, "id": true, "job": true, "key": true, "location": true, "mailable": true,
	"mailer": true, "method": true, "path": true, "program": true, "queue": true, "reason": true,
	"route": true, "sender": true, "socket": true, "socket_id": true, "spans": true, "sql": true,
	"stack": true, "status": true, "step": true, "store": true,
}

// frameworkField returns the attribute that a framework log line's attr
// exports, or false when it exports none.
func frameworkField(attr slog.Attr) (slog.Attr, bool) {
	value := attr.Value.Resolve()
	// An error is always exported, as its summary, so no line drops it.
	if value.Kind() == slog.KindAny {
		if err, ok := value.Any().(error); ok {
			_, description := Summary(err)
			return slog.String(attr.Key, description), true
		}
	}
	if !frameworkFields[attr.Key] {
		return attr, false
	}
	if query, ok := attr.Value.Any().(SQL); ok {
		sanitized, ok := SanitizeSQL(query.Text, query.DoubleQuotedStrings)
		return slog.String(attr.Key, sanitized), ok
	}
	if attr.Key == "sql" {
		// SQL that isn't a telemetry.SQL is read as PostgreSQL's and
		// SQLite's, whose double quotes name identifiers.
		sanitized, ok := SanitizeSQL(value.String(), false)
		return slog.String(attr.Key, sanitized), ok
	}

	return slog.Attr{Key: attr.Key, Value: value}, true
}

// A source is the code that logged a line.
type source int

const (
	// app is the application, including its tests, or code whose source
	// is unknown.
	app source = iota
	// framework is the framework's packages.
	framework
	// library is a package of another module, such as a third-party
	// library's.
	library
)

// mainModule is the module path of the running program.
var mainModule = sync.OnceValue(func() string {
	info, _ := debug.ReadBuildInfo()
	if info == nil {
		return ""
	}

	return info.Main.Path
})

func sourceOf(pc uintptr) source {
	pkg := CallerPackage(pc)
	inModule := func(module string) bool { return module != "" && (pkg == module || strings.HasPrefix(pkg, module+"/")) }
	switch {
	case pkg == "" || strings.HasSuffix(pkg, "_test"):
		return app
	case inModule("go.laravel.com"):
		return framework
	case inModule(mainModule()):
		return app
	}

	return library
}

// CallerPackage returns the Go import path of the package containing pc, such
// as "go.laravel.com/sms", or "".
func CallerPackage(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	// A generic function's type arguments may name other packages.
	fn, _, _ := strings.Cut(frame.Function, "[")
	slash := strings.LastIndexByte(fn, '/')
	if dot := strings.IndexByte(fn[slash+1:], '.'); dot >= 0 {
		fn = fn[:slash+1+dot]
	}

	return symbol.Unescape(fn)
}

func joinGroup(prefix, name string) string {
	if prefix == "" {
		return name
	}
	if name == "" {
		return prefix
	}

	return prefix + "." + name
}

func appendEventAttr(attrs []attribute.KeyValue, prefix string, attr slog.Attr) []attribute.KeyValue {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return attrs
	}
	if attr.Value.Kind() == slog.KindGroup {
		next := joinGroup(prefix, attr.Key)
		for _, member := range attr.Value.Group() {
			attrs = appendEventAttr(attrs, next, member)
		}

		return attrs
	}

	key := attr.Key
	if prefix != "" {
		key = prefix + "." + key
	}

	return append(attrs, attribute.String(key, attr.Value.String()))
}
