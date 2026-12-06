// Package feature manages feature flags so you can roll out changes gradually,
// such as enabling a new API for staff first and then for one percent of
// customers.
//
// Define each feature as a package-level [Flag] with [Define], providing a
// function that resolves its initial value for a [Scope] such as a user, a
// team, or [Global]. The [Store] persists that resolved value so subsequent
// checks return the stored result instead of running the resolver again:
//
//	var NewAPI = feature.Define("new_api", func(ctx context.Context, user *models.User) (bool, error) {
//		return user.IsStaff || lottery.Odds(1, 100).Draw(ctx), nil
//	})
//
// Use [For] to check a feature for a scope, passing the context of a request,
// job, command, or test:
//
//	active, err := feature.For(user).Active(r, features.NewAPI)
//	if err != nil {
//		return web.Fail(err)
//	}
//
// A feature's value can be a bool or any JSON-serializable rich value, such as
// a variant name or configuration struct. The zero value (false, "", or a nil
// pointer) represents an inactive feature.
package feature

import (
	"context"
	"fmt"
	"reflect"
)

// Scope is implemented by values that features can be evaluated for, such as a
// user or a team. FeatureScope returns the unique storage key for the scope.
// Keep this key stable across deploys, because changing it orphans previously
// stored values for that type. Use [KeyOf] to construct keys:
//
//	func (t *Team) FeatureScope() string {
//		return feature.KeyOf("Team", t.ID)
//	}
//
// A nil pointer represents a guest, such as an unauthenticated visitor.
type Scope interface {
	FeatureScope() string
}

// KeyOf formats a storage key from a stable type label and an identifier, such
// as "Team|42". Use a short kind string that will not change across refactors.
func KeyOf(kind string, id any) string {
	return fmt.Sprintf("%s|%v", kind, id)
}

// Global is the [Scope] for application-wide features that share a single value
// across all users, such as a maintenance banner:
//
//	var MaintenanceBanner = feature.Define("maintenance_banner", func(ctx context.Context, _ feature.Global) (bool, error) {
//		return false, nil
//	})
//
// Evaluate global features with package-level functions such as [Active],
// [Value], and [Activate].
type Global struct{}

// FeatureScope returns the fixed storage key used for application-wide
// features.
func (Global) FeatureScope() string {
	return "__laravel_global"
}

// guestKey is the storage key shared by all guest scopes.
const guestKey = "__laravel_null"

// Flag describes a feature with a stable name and a resolver function that
// determines its initial value of type V for a [Scope] of type S. The zero
// value of V represents an inactive feature. Create flags with [Define].
//
// Declare flags as package-level variables and register them in
// laravel.Options.Features (or Registrar.Features in a package). Configure
// [Flag.Before] and [Flag.ForGuests] when defining the flag, not while the
// application is running.
type Flag[S Scope, V any] struct {
	name    string
	resolve func(ctx context.Context, scope S) (V, error)
	before  func(ctx context.Context, scope S) (V, bool)
	guests  bool
}

// Define creates a [Flag] with the given name and resolver function. On the
// first check for a scope, resolve runs and the [Store] persists its result so
// future checks read the stored value instead of calling resolve again. If
// resolve returns an error, nothing is stored and the next check calls resolve
// again.
//
// The store keys values by name, so renaming a flag orphans its stored values.
// Values are stored as JSON. If a stored value can no longer be decoded as V
// (for example, after changing V from a string to a struct), the feature is
// resolved again and the stored value is replaced. Guests see the feature as
// inactive without running resolve unless you call [Flag.ForGuests].
func Define[S Scope, V any](name string, resolve func(ctx context.Context, scope S) (V, error)) *Flag[S, V] {
	return &Flag[S, V]{name: name, resolve: resolve}
}

// Name returns the storage name of f.
func (f *Flag[S, V]) Name() string {
	return f.name
}

// Before registers a hook that runs on every check before reading the [Store].
// If hook returns true, its value is returned immediately without modifying
// stored state. If hook returns false, evaluation continues with the stored
// value or resolver. Before returns f so calls can be chained:
//
//	var NewCheckout = feature.Define("new_checkout", decideNewCheckout).Before(func(ctx context.Context, user *models.User) (bool, bool) {
//		if os.Getenv("CHECKOUT_PAUSED") != "true" {
//			return false, false
//		}
//		return user.IsStaff, true
//	})
func (f *Flag[S, V]) Before(hook func(ctx context.Context, scope S) (V, bool)) *Flag[S, V] {
	f.before = hook

	return f
}

// ForGuests allows f's resolver and [Flag.Before] hook to run for guests
// (receiving a nil scope). All guests share a single stored value. ForGuests
// returns f so calls can be chained.
func (f *Flag[S, V]) ForGuests() *Flag[S, V] {
	f.guests = true

	return f
}

// Definition is the type-erased view of a [Flag], allowing an application to
// register heterogeneous flags in laravel.Options.Features and look them up by
// name with [Find]. Only [Flag] implements Definition.
type Definition interface {
	// Name returns the storage name of the feature.
	Name() string
	// IsGlobal reports whether the feature is application-wide (scoped to [Global]).
	IsGlobal() bool

	scope() reflect.Type
	lookupAny(ctx context.Context, f *Features, scope any) (value any, key string, decided bool)
	settleAny(ctx context.Context, f *Features, scope any, key string, stored []byte, found bool) (any, error)
	valueAny(ctx context.Context, f *Features, scope any) (any, error)
	setAny(ctx context.Context, f *Features, scope any, value any) error
}

// IsGlobal reports whether f is an application-wide feature scoped to [Global].
func (f *Flag[S, V]) IsGlobal() bool {
	return reflect.TypeFor[S]() == reflect.TypeFor[Global]()
}

func (f *Flag[S, V]) scope() reflect.Type {
	return reflect.TypeFor[S]()
}

// isGuest reports whether the scope is a nil pointer, or another nil value
// that has no key.
func isGuest[S Scope](scope S) bool {
	v := reflect.ValueOf(scope)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		return v.IsNil()
	}

	return false
}

func keyOf[S Scope](scope S) string {
	if isGuest(scope) {
		return guestKey
	}

	return scope.FeatureScope()
}

// isZero reports whether the value is its type's zero value, which is
// inactive.
func isZero[V any](value V) bool {
	return reflect.ValueOf(&value).Elem().IsZero()
}
