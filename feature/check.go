package feature

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
)

// inactive is how the store encodes an inactive value.
var inactive = []byte("false")

// value returns the feature's value for the scope. In order: a fake, the
// guest rule, the before hook, what f already read, the store, and finally
// the feature's function, whose value is stored.
func (flag *Flag[S, V]) value(ctx context.Context, f *Features, scope S) (V, error) {
	value, key, decided := flag.lookup(ctx, f, scope)
	if decided {
		return value, nil
	}

	stored, err := f.shared.store.Get(ctx, []string{flag.name}, []string{key})
	if err != nil {
		var zero V
		return zero, err
	}
	raw, found := stored[Pair{Feature: flag.name, Scope: key}]

	return flag.settle(ctx, f, scope, key, raw, found)
}

// lookup decides the value without the store when it can, and otherwise
// returns the key to read.
func (flag *Flag[S, V]) lookup(ctx context.Context, f *Features, scope S) (V, string, bool) {
	var zero V
	guest := isGuest(scope) && !flag.guests
	if fake, ok := f.shared.fake(flag.name).(*fake[S, V]); ok {
		switch {
		case fake.using == nil:
			return fake.value, "", true
		case guest:
			return zero, "", true
		}

		return fake.using(scope), "", true
	}
	if guest {
		return zero, "", true
	}
	if flag.before != nil {
		if value, ok := flag.before(ctx, scope); ok {
			return value, "", true
		}
	}

	key := keyOf(scope)
	if value, ok := f.memo.get[V](flag.name, key); ok {
		return value, key, true
	}

	return zero, key, false
}

// settle returns the stored value when it decodes, or else runs the
// feature's function and stores its value. When another check stores a
// value first, that value wins.
func (flag *Flag[S, V]) settle(ctx context.Context, f *Features, scope S, key string, stored []byte, found bool) (V, error) {
	if found {
		if value, ok := decode[V](stored); ok {
			return f.memo.publish(flag.name, key, value), nil
		}
	}

	value, err := flag.resolve(ctx, scope)
	if err != nil {
		return value, fmt.Errorf("feature: deciding %s for %s: %w", flag.name, key, err)
	}
	encoded, err := encode(flag.name, value)
	if err != nil {
		return value, err
	}

	replace := found
	if !found {
		earlier, err := f.shared.store.Add(ctx, flag.name, key, encoded)
		if err != nil {
			return value, err
		}
		if earlier != nil {
			if won, ok := decode[V](earlier); ok {
				return f.memo.publish(flag.name, key, won), nil
			}
			replace = true
		}
	}
	if replace {
		slog.WarnContext(ctx, fmt.Sprintf("the stored value of feature %s for %s no longer decodes as a %s, so it was decided again", flag.name, key, reflect.TypeFor[V]()))
		if err := f.shared.store.Set(ctx, flag.name, key, encoded); err != nil {
			return value, err
		}
	}

	return f.memo.publish(flag.name, key, value), nil
}

func (flag *Flag[S, V]) write(ctx context.Context, f *Features, scope S, value V) error {
	if err := flag.changeable(scope); err != nil {
		return err
	}
	encoded, err := encode(flag.name, value)
	if err != nil {
		return err
	}
	key := keyOf(scope)
	if err := f.shared.store.Set(ctx, flag.name, key, encoded); err != nil {
		return err
	}
	f.memo.put(flag.name, key, value)

	return nil
}

func (flag *Flag[S, V]) forget(ctx context.Context, f *Features, scope S) error {
	if err := flag.changeable(scope); err != nil {
		return err
	}
	key := keyOf(scope)
	if err := f.shared.store.Forget(ctx, flag.name, key); err != nil {
		return err
	}
	f.memo.forget(flag.name, key)

	return nil
}

func (flag *Flag[S, V]) changeable(scope S) error {
	if isGuest(scope) && !flag.guests {
		return fmt.Errorf("feature: %s can't change for a guest, since it doesn't run for guests: call ForGuests where it's defined", flag.name)
	}

	return nil
}

// asScope restores a scope from an untyped interface value. A nil interface
// scope boxes to an untyped nil, where a bare scope.(S) assertion panics.
func asScope[S Scope](scope any) S {
	if scope == nil {
		var zero S
		return zero
	}

	return scope.(S)
}

func (flag *Flag[S, V]) lookupAny(ctx context.Context, f *Features, scope any) (any, string, bool) {
	value, key, decided := flag.lookup(ctx, f, asScope[S](scope))

	return value, key, decided
}

func (flag *Flag[S, V]) settleAny(ctx context.Context, f *Features, scope any, key string, stored []byte, found bool) (any, error) {
	return flag.settle(ctx, f, asScope[S](scope), key, stored, found)
}

func (flag *Flag[S, V]) valueAny(ctx context.Context, f *Features, scope any) (any, error) {
	return flag.value(ctx, f, asScope[S](scope))
}

// setAny stores a value that arrived without its type, such as JSON from an
// admin page, once it fits the feature's type.
func (flag *Flag[S, V]) setAny(ctx context.Context, f *Features, scope any, value any) error {
	var typed V
	switch value := value.(type) {
	case nil:
	case V:
		typed = value
	default:
		raw, err := json.Marshal(value)
		if err == nil {
			err = json.Unmarshal(raw, &typed)
		}
		if err != nil {
			return &ValueError{Feature: flag.name, Err: err}
		}
	}

	return flag.write(ctx, f, asScope[S](scope), typed)
}

// ValueError is returned by [Scoped.Set] when a dynamically supplied value
// cannot be converted to the feature's value type. Its HTTP status is 422, so
// failing a handler with web.Fail renders it as a validation-style error.
type ValueError struct {
	// Feature is the name of the feature that rejected the value.
	Feature string
	// Err is the underlying conversion or JSON decoding error.
	Err error
}

// Error returns a message naming the feature and describing why the value was
// rejected.
func (e *ValueError) Error() string {
	return fmt.Sprintf("The value doesn't fit the %s feature: %v", e.Feature, e.Err)
}

// Unwrap returns the underlying error in [ValueError.Err].
func (e *ValueError) Unwrap() error {
	return e.Err
}

// StatusCode returns HTTP 422 Unprocessable Content.
func (e *ValueError) StatusCode() int {
	return 422
}

// encode returns the value as the store keeps it: false when it's
// inactive, and its JSON otherwise.
func encode[V any](name string, value V) ([]byte, error) {
	if isZero(value) {
		return inactive, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("feature: encoding the value of %s: %w", name, err)
	}
	if bytes.Equal(raw, inactive) {
		return nil, errors.New("feature: the value of " + name + " encodes as false, which the store keeps as inactive")
	}

	return raw, nil
}

// decode returns the stored value, and reports false when it doesn't fit
// the type, so the feature is decided again. A bool feature is active for
// any stored value other than false.
func decode[V any](stored []byte) (V, bool) {
	var value V
	if bytes.Equal(stored, inactive) {
		return value, true
	}
	if active, ok := any(&value).(*bool); ok {
		*active = true

		return value, true
	}

	return value, json.Unmarshal(stored, &value) == nil
}
