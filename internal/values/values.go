// Package values keeps what a context carries for its log lines: the
// attributes of the work it runs for, such as a command or a job, and the
// values an application adds with package log, logged or hidden. Package
// log is the public face of the values, web's log handler adds the logged
// ones and the attributes to each line, and package queue carries the values
// into the jobs it dispatches.
package values

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"slices"
)

type contextKey struct{}

// set is what one context carries. A context's set is never changed: each
// change makes a new one.
type set struct {
	// entry are the attributes of the work the context runs for, such as
	// command=posts:prune. They don't cross into queued jobs.
	entry []slog.Attr
	// logged are the values added with log.With, which every line carries.
	logged []slog.Attr
	// hidden are the values added with log.WithHidden. A value restored from
	// a job's payload is an [encoded] until it's read.
	hidden []hiddenValue
}

type hiddenValue struct {
	key   string
	value any
}

// encoded is a hidden value as a job's payload carried it, which decodes
// into the type it's read as.
type encoded jsontext.Value

func from(ctx context.Context) set {
	s, _ := ctx.Value(contextKey{}).(set)

	return s
}

// Entry returns the attributes of the work that ctx runs for.
func Entry(ctx context.Context) []slog.Attr {
	return from(ctx).entry
}

// WithEntry returns a copy of ctx whose work also has the attributes, such as
// a job's name inside the command that dispatched it. An attribute replaces
// one of the same key, as a sync job's name replaces the job's that
// dispatched it.
func WithEntry(ctx context.Context, attrs ...slog.Attr) context.Context {
	s := from(ctx)
	s.entry = merge(s.entry, attrs)

	return context.WithValue(ctx, contextKey{}, s)
}

// Logged returns the values that ctx's log lines carry, in the order they
// were first added.
func Logged(ctx context.Context) []slog.Attr {
	return from(ctx).logged
}

// WithLogged returns a copy of ctx that also carries the attributes. An
// attribute replaces the value of a key that ctx already has.
func WithLogged(ctx context.Context, attrs ...slog.Attr) context.Context {
	s := from(ctx)
	s.logged = merge(s.logged, attrs)

	return context.WithValue(ctx, contextKey{}, s)
}

// merge returns a copy of attrs with the added attributes, each in place of
// one of the same key.
func merge(attrs, added []slog.Attr) []slog.Attr {
	merged := slices.Clone(attrs)
	for _, attr := range added {
		if at := slices.IndexFunc(merged, func(a slog.Attr) bool { return a.Key == attr.Key }); at >= 0 {
			merged[at] = attr
		} else {
			merged = append(merged, attr)
		}
	}

	return merged
}

// WithoutLogged returns a copy of ctx without the values of the keys.
func WithoutLogged(ctx context.Context, keys ...string) context.Context {
	s := from(ctx)
	s.logged = slices.DeleteFunc(slices.Clone(s.logged), func(a slog.Attr) bool { return slices.Contains(keys, a.Key) })

	return context.WithValue(ctx, contextKey{}, s)
}

// Hidden returns the hidden value of key as a T, and whether ctx has one
// that is a T. A value of another type converts to a T through its JSON, as
// a job's does, so an int added in a request reads as an int64 there too.
func Hidden[T any](ctx context.Context, key string) (T, bool) {
	var zero T
	hidden := from(ctx).hidden
	at := slices.IndexFunc(hidden, func(h hiddenValue) bool { return h.key == key })
	if at < 0 {
		return zero, false
	}

	value := hidden[at].value
	raw, isEncoded := value.(encoded)
	if !isEncoded {
		if value, ok := value.(T); ok {
			return value, true
		}
		marshaled, err := json.Marshal(value)
		if err != nil {
			return zero, false
		}
		raw = marshaled
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return zero, false
	}

	return decoded, true
}

// WithHidden returns a copy of ctx that carries value for key, out of its
// log lines.
func WithHidden(ctx context.Context, key string, value any) context.Context {
	s := from(ctx)
	hidden := slices.DeleteFunc(slices.Clone(s.hidden), func(h hiddenValue) bool { return h.key == key })
	s.hidden = append(hidden, hiddenValue{key, value})

	return context.WithValue(ctx, contextKey{}, s)
}

// WithoutHidden returns a copy of ctx without the hidden values of the keys.
func WithoutHidden(ctx context.Context, keys ...string) context.Context {
	s := from(ctx)
	s.hidden = slices.DeleteFunc(slices.Clone(s.hidden), func(h hiddenValue) bool { return slices.Contains(keys, h.key) })

	return context.WithValue(ctx, contextKey{}, s)
}

// Encode returns ctx's logged and hidden values as JSON objects for a job's
// payload, or nil for none. A logged value that doesn't encode as JSON is
// its text. A hidden value that doesn't is an error that names its key.
func Encode(ctx context.Context) (logged, hidden jsontext.Value, err error) {
	s := from(ctx)
	if len(s.logged) > 0 {
		if logged, err = encodeObject(s.logged); err != nil {
			return nil, nil, err
		}
	}
	if len(s.hidden) == 0 {
		return logged, nil, nil
	}

	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	_ = enc.WriteToken(jsontext.BeginObject)
	for _, h := range s.hidden {
		raw, isEncoded := h.value.(encoded)
		if !isEncoded {
			if raw, err = json.Marshal(h.value); err != nil {
				return nil, nil, fmt.Errorf("the hidden context value `%s` can't be encoded as JSON: %w", h.key, err)
			}
		}
		_ = enc.WriteToken(jsontext.String(h.key))
		if err := enc.WriteValue(jsontext.Value(raw)); err != nil {
			return nil, nil, err
		}
	}
	_ = enc.WriteToken(jsontext.EndObject)

	return logged, bytes.TrimSpace(buf.Bytes()), nil
}

// Restore returns a copy of ctx that carries the logged and hidden values
// that [Encode] returned, in place of any it had.
func Restore(ctx context.Context, logged, hidden jsontext.Value) (context.Context, error) {
	s := from(ctx)
	s.logged, s.hidden = nil, nil

	if len(logged) > 0 {
		attrs, err := decodeObject(jsontext.NewDecoder(bytes.NewReader(logged)))
		if err != nil {
			return ctx, err
		}
		s.logged = attrs
	}
	if len(hidden) > 0 {
		dec := jsontext.NewDecoder(bytes.NewReader(hidden))
		if _, err := dec.ReadToken(); err != nil {
			return ctx, err
		}
		for dec.PeekKind() != '}' {
			name, err := dec.ReadToken()
			if err != nil {
				return ctx, err
			}
			key := name.String()
			raw, err := dec.ReadValue()
			if err != nil {
				return ctx, err
			}
			s.hidden = append(s.hidden, hiddenValue{key, encoded(raw.Clone())})
		}
	}

	return context.WithValue(ctx, contextKey{}, s), nil
}
