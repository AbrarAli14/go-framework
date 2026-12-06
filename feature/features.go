package feature

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"go.laravel.com/internal/scope"
)

// Features holds an application's feature [Store], registered [Flag]
// definitions, and test fakes. laravel.New constructs it from the application's
// options.
//
// Each request, job attempt, command run, and test receives a [Features.Fresh]
// instance on its context. That instance caches resolved values in memory so
// repeated checks for the same feature and scope return a consistent value and
// read the store only once. Package functions such as [Active] and [For] read
// from the Features carried by ctx. All methods are safe for concurrent use.
type Features struct {
	shared *shared
	memo   memo
}

// shared is what every Features of one application shares.
type shared struct {
	store Store
	flags map[string]Definition
	// defined holds the flags in name order.
	defined []Definition

	mu    sync.Mutex
	fakes map[string]any
}

// New constructs a [Features] manager backed by store for the given flags. It
// returns an error if any flag has an empty name or if two flags share the same
// name. laravel.New calls New automatically from the application's options.
func New(store Store, flags ...Definition) (*Features, error) {
	s := &shared{store: store, flags: map[string]Definition{}, fakes: map[string]any{}}
	var errs []error
	for _, flag := range flags {
		name := flag.Name()
		switch _, taken := s.flags[name]; {
		case name == "":
			errs = append(errs, errors.New("feature: a feature needs a name"))
		case taken:
			errs = append(errs, fmt.Errorf("feature: two features are named %s: give one of them another name", name))
		default:
			s.flags[name] = flag
			s.defined = append(s.defined, flag)
		}
	}
	slices.SortFunc(s.defined, func(a, b Definition) int { return cmp.Compare(a.Name(), b.Name()) })

	return &Features{shared: s}, errors.Join(errs...)
}

// Fresh returns a [Features] instance that shares f's store, flag definitions,
// and fakes while starting with an empty per-unit-of-work cache. The framework
// attaches a fresh instance to every request, job attempt, command, and test
// context.
func (f *Features) Fresh() *Features {
	return &Features{shared: f.shared}
}

// Store returns the underlying [Store] that persists feature values.
func (f *Features) Store() Store {
	return f.shared.store
}

// ValueOf evaluates flag for scope, returning the resolved value (or its
// type's zero value when inactive). When scope is a value of type T and flag
// expects *T, ValueOf passes a pointer to a copy of scope (and dereferences a
// non-nil *T when flag expects T). It returns an error if scope does not match
// flag's scope type.
func (f *Features) ValueOf(ctx context.Context, flag Definition, scope any) (any, error) {
	own(f, flag)
	target, err := matchScope(flag, scope)
	if err != nil {
		return nil, err
	}

	return flag.valueAny(ctx, f, target)
}

func matchScope(flag Definition, scope any) (any, error) {
	want := flag.scope()
	if scope == nil {
		if want.Kind() == reflect.Pointer {
			return nil, nil
		}
		return nil, fmt.Errorf("feature: %s is checked for %s, not <nil>", flag.Name(), want)
	}

	got := reflect.TypeOf(scope)
	if got == want {
		return scope, nil
	}
	if want.Kind() == reflect.Pointer && got == want.Elem() {
		copy := reflect.New(got)
		copy.Elem().Set(reflect.ValueOf(scope))
		return copy.Interface(), nil
	}
	if got.Kind() == reflect.Pointer && got.Elem() == want && !reflect.ValueOf(scope).IsNil() {
		return reflect.ValueOf(scope).Elem().Interface(), nil
	}

	return nil, fmt.Errorf("feature: %s is checked for %s, not %s", flag.Name(), want, got)
}

// application is what package feature reads from the application that a
// context carries.
type application interface {
	Features() *Features
}

// from returns the features of ctx's unit of work. function names the
// exported function that needed them, for the panic.
func from(ctx context.Context, function string) *Features {
	return scope.Get[application](ctx, function).Features()
}

// Defined returns every feature registered on the application in ctx, sorted by
// name. It panics if ctx does not carry an application scope.
func Defined(ctx context.Context) []Definition {
	return slices.Clone(from(ctx, "feature.Defined").shared.defined)
}

// Find looks up a registered feature by name and reports whether it exists. Use
// it when handling dynamic feature names, such as from an admin interface. It
// panics if ctx does not carry an application scope.
func Find(ctx context.Context, name string) (Definition, bool) {
	flag, ok := from(ctx, "feature.Find").shared.flags[name]

	return flag, ok
}

// own panics when the application doesn't list the flag, since listing it
// is part of the program.
func own(f *Features, flag Definition) {
	if f.shared.flags[flag.Name()] != flag {
		panic(fmt.Sprintf("feature: %s isn't one of the application's features: add it to laravel.Options.Features, or to Registrar.Features in the package that defines it", flag.Name()))
	}
}

// For returns a [Scoped] handle for checking and updating features for scope,
// such as a user or a team. A nil pointer represents a guest:
//
//	if active, err := feature.For(user).Active(r, features.NewAPI); err != nil {
//		return web.Fail(err)
//	} else if active {
//		// ...
//	}
func For[S Scope](scope S) Scoped[S] {
	return Scoped[S]{scope: scope}
}

// Active reports whether the [Global] feature flag is active in ctx. It panics
// if ctx does not carry an application scope or if flag is not registered.
func Active[V any](ctx context.Context, flag *Flag[Global, V]) (bool, error) {
	return active(flag.value(ctx, owned(ctx, "feature.Active", flag), Global{}))
}

// Value returns the resolved value of the [Global] feature flag in ctx. It
// panics if ctx does not carry an application scope or if flag is not
// registered.
func Value[V any](ctx context.Context, flag *Flag[Global, V]) (V, error) {
	return flag.value(ctx, owned(ctx, "feature.Value", flag), Global{})
}

// Activate stores true for the [Global] boolean feature flag. It panics if ctx
// does not carry an application scope or if flag is not registered.
func Activate(ctx context.Context, flag *Flag[Global, bool]) error {
	return flag.write(ctx, owned(ctx, "feature.Activate", flag), Global{}, true)
}

// ActivateWith stores value for the [Global] rich-value feature flag. It
// returns an error if value is the zero value. Call [Deactivate] instead. It
// panics if ctx does not carry an application scope or if flag is not
// registered.
func ActivateWith[V any](ctx context.Context, flag *Flag[Global, V], value V) error {
	return activateWith(ctx, owned(ctx, "feature.ActivateWith", flag), Global{}, flag, value)
}

// Deactivate stores the inactive zero value for the [Global] feature flag. It
// panics if ctx does not carry an application scope or if flag is not
// registered.
func Deactivate[V any](ctx context.Context, flag *Flag[Global, V]) error {
	var zero V

	return flag.write(ctx, owned(ctx, "feature.Deactivate", flag), Global{}, zero)
}

// Forget deletes the stored value of the [Global] feature flag so the next
// check runs its resolver again. It panics if ctx does not carry an application
// scope or if flag is not registered.
func Forget[V any](ctx context.Context, flag *Flag[Global, V]) error {
	return flag.forget(ctx, owned(ctx, "feature.Forget", flag), Global{})
}

// All returns a map of every registered [Global] feature's value keyed by name,
// using a single [Store.Get] call for any uncached features. Inactive values
// are represented as false. It panics if ctx does not carry an application
// scope.
func All(ctx context.Context) (map[string]any, error) {
	return all(ctx, from(ctx, "feature.All"), Global{})
}

// Load preloads flag for multiple scopes in a single [Store.Get] call and
// resolves any missing scopes, so subsequent checks for those scopes do not hit
// the store. Scopes already cached in ctx keep their cached values. It panics
// if ctx does not carry an application scope or if flag is not registered:
//
//	if err := feature.Load(r, features.BillingV2, teams...); err != nil {
//		return web.Fail(err)
//	}
func Load[S Scope, V any](ctx context.Context, flag *Flag[S, V], scopes ...S) error {
	f := owned(ctx, "feature.Load", flag)
	keys := map[string]S{}
	for _, scope := range scopes {
		if _, key, decided := flag.lookup(ctx, f, scope); !decided {
			keys[key] = scope
		}
	}
	if len(keys) == 0 {
		return nil
	}

	names := slices.Sorted(maps.Keys(keys))
	stored, err := f.shared.store.Get(ctx, []string{flag.name}, names)
	if err != nil {
		return err
	}
	for _, key := range names {
		raw, found := stored[Pair{Feature: flag.name, Scope: key}]
		if _, err := flag.settle(ctx, f, keys[key], key, raw, found); err != nil {
			return err
		}
	}

	return nil
}

// ForEveryone returns an [Everyone] handle for updating or purging a feature's
// stored values across all scopes at once.
func ForEveryone() Everyone {
	return Everyone{}
}

// Fake overrides flag to return value for every scope for the remainder of the
// application's lifetime, without reading or writing the [Store]. Use it in
// tests, where each test runs against its own isolated application. It panics
// if ctx does not carry an application scope or if flag is not registered:
//
//	feature.Fake(client.Context(), features.NewAPI, true)
func Fake[S Scope, V any](ctx context.Context, flag *Flag[S, V], value V) {
	owned(ctx, "feature.Fake", flag).shared.setFake(flag.name, &fake[S, V]{value: value})
}

// FakeUsing overrides flag to call using on every check without reading or
// writing the [Store], allowing tests to return different values per scope.
// Like a flag's resolver, using does not run for guests unless the flag called
// [Flag.ForGuests]. It panics if ctx does not carry an application scope or if
// flag is not registered:
//
//	feature.FakeUsing(client.Context(), features.NewAPI, func(user *models.User) bool {
//		return user.ID == 1
//	})
func FakeUsing[S Scope, V any](ctx context.Context, flag *Flag[S, V], using func(scope S) V) {
	owned(ctx, "feature.FakeUsing", flag).shared.setFake(flag.name, &fake[S, V]{using: using})
}

// owned returns the features of ctx's unit of work, after checking that
// the application lists the flag. function names the exported function
// that needed them, for the panic.
func owned[S Scope, V any](ctx context.Context, function string, flag *Flag[S, V]) *Features {
	f := from(ctx, function)
	own(f, flag)

	return f
}

type fake[S Scope, V any] struct {
	value V
	using func(scope S) V
}

func (s *shared) setFake(name string, fake any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fakes[name] = fake
}

func (s *shared) fake(name string) any {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.fakes[name]
}

// Scoped evaluates and updates features for a single [Scope], obtained from
// [For]. Typed methods accept a [Flag] matching S at compile time, while
// [Scoped.ValueOf] and [Scoped.Set] accept a [Definition] and verify the scope
// type at runtime.
type Scoped[S Scope] struct {
	scope S
}

// Active reports whether flag is active for the scope, meaning true for boolean
// flags or any non-zero value for rich-value flags. It panics if ctx does not
// carry an application scope or if flag is not registered.
func (s Scoped[S]) Active[V any](ctx context.Context, flag *Flag[S, V]) (bool, error) {
	return active(flag.value(ctx, owned(ctx, "feature.Scoped.Active", flag), s.scope))
}

func active[V any](value V, err error) (bool, error) {
	return err == nil && !isZero(value), err
}

// Value returns the resolved value of flag for the scope. It panics if ctx does
// not carry an application scope or if flag is not registered:
//
//	color, err := feature.For(user).Value(r, features.PurchaseButton)
func (s Scoped[S]) Value[V any](ctx context.Context, flag *Flag[S, V]) (V, error) {
	return flag.value(ctx, owned(ctx, "feature.Scoped.Value", flag), s.scope)
}

// Activate stores true for flag on the scope. It returns an error if the scope
// is a guest and flag did not call [Flag.ForGuests]. It panics if ctx does not
// carry an application scope or if flag is not registered.
func (s Scoped[S]) Activate(ctx context.Context, flag *Flag[S, bool]) error {
	return flag.write(ctx, owned(ctx, "feature.Scoped.Activate", flag), s.scope, true)
}

// ActivateWith stores value for flag on the scope. It returns an error if value
// is the zero value (call [Scoped.Deactivate] instead) or if the scope is a
// guest and flag did not call [Flag.ForGuests]. It panics if ctx does not carry
// an application scope or if flag is not registered.
func (s Scoped[S]) ActivateWith[V any](ctx context.Context, flag *Flag[S, V], value V) error {
	return activateWith(ctx, owned(ctx, "feature.Scoped.ActivateWith", flag), s.scope, flag, value)
}

func activateWith[S Scope, V any](ctx context.Context, f *Features, scope S, flag *Flag[S, V], value V) error {
	if err := activating(flag.name, value); err != nil {
		return err
	}

	return flag.write(ctx, f, scope, value)
}

// activating fails for the zero value, which is inactive, so activating
// with it would deactivate the feature.
func activating[V any](name string, value V) error {
	if isZero(value) {
		return fmt.Errorf("feature: %s can't activate with the zero value, which is inactive: call Deactivate", name)
	}

	return nil
}

// Deactivate stores the inactive zero value for flag on the scope. It returns
// an error if the scope is a guest and flag did not call [Flag.ForGuests]. It
// panics if ctx does not carry an application scope or if flag is not
// registered.
func (s Scoped[S]) Deactivate[V any](ctx context.Context, flag *Flag[S, V]) error {
	var zero V

	return flag.write(ctx, owned(ctx, "feature.Scoped.Deactivate", flag), s.scope, zero)
}

// Forget deletes the stored value of flag for the scope so the next check runs
// its resolver again. It returns an error if the scope is a guest and flag did
// not call [Flag.ForGuests]. It panics if ctx does not carry an application
// scope or if flag is not registered.
func (s Scoped[S]) Forget[V any](ctx context.Context, flag *Flag[S, V]) error {
	return flag.forget(ctx, owned(ctx, "feature.Scoped.Forget", flag), s.scope)
}

// All returns the value of every registered feature for scope type S, keyed by
// name, loading uncached values in a single [Store.Get] call. Inactive values
// are returned as false so the map encodes cleanly to JSON for frontend pages,
// such as {"new_api": true, "purchase_button": "seafoam-green"}. It panics if
// ctx does not carry an application scope.
func (s Scoped[S]) All(ctx context.Context) (map[string]any, error) {
	return all(ctx, from(ctx, "feature.Scoped.All"), s.scope)
}

func all[S Scope](ctx context.Context, f *Features, scope S) (map[string]any, error) {
	values := map[string]any{}
	var wanted []Definition
	var names []string
	var key string
	for _, flag := range f.shared.defined {
		if flag.scope() != reflect.TypeFor[S]() {
			continue
		}
		value, k, decided := flag.lookupAny(ctx, f, scope)
		if decided {
			values[flag.Name()] = shown(value)
			continue
		}
		wanted = append(wanted, flag)
		names = append(names, flag.Name())
		key = k
	}
	if len(wanted) == 0 {
		return values, nil
	}

	stored, err := f.shared.store.Get(ctx, names, []string{key})
	if err != nil {
		return nil, err
	}
	for _, flag := range wanted {
		raw, found := stored[Pair{Feature: flag.Name(), Scope: key}]
		value, err := flag.settleAny(ctx, f, scope, key, raw, found)
		if err != nil {
			return nil, err
		}
		values[flag.Name()] = shown(value)
	}

	return values, nil
}

// shown is how [Scoped.All] lists a value: false when it's inactive.
func shown(value any) any {
	if value == nil || reflect.ValueOf(value).IsZero() {
		return false
	}

	return value
}

// ValueOf returns the value of a dynamically looked-up [Definition] for the
// scope, returning false when inactive. It returns an error if flag expects a
// different scope type than S, and panics if ctx does not carry an application
// scope or if flag is not registered.
func (s Scoped[S]) ValueOf(ctx context.Context, flag Definition) (any, error) {
	f := from(ctx, "feature.Scoped.ValueOf")
	if err := fits[S](f, flag); err != nil {
		return nil, err
	}
	value, err := flag.valueAny(ctx, f, s.scope)

	return shown(value), err
}

// Set stores a dynamically supplied value for a [Definition] looked up by name,
// such as JSON submitted from an admin page. Pass false, nil, or the zero value
// to deactivate the feature. Set returns a [*ValueError] without modifying the
// store if value does not match the feature's type, or an error if flag expects
// a different scope type than S. It panics if ctx does not carry an application
// scope or if flag is not registered.
func (s Scoped[S]) Set(ctx context.Context, flag Definition, value any) error {
	f := from(ctx, "feature.Scoped.Set")
	if err := fits[S](f, flag); err != nil {
		return err
	}
	if value == false {
		value = nil
	}

	return flag.setAny(ctx, f, s.scope, value)
}

func fits[S Scope](f *Features, flag Definition) error {
	own(f, flag)
	if want := flag.scope(); want != reflect.TypeFor[S]() {
		return fmt.Errorf("feature: %s is checked for %s, not %s", flag.Name(), want, reflect.TypeFor[S]())
	}

	return nil
}

// Everyone updates or deletes a feature's stored values across all scopes at
// once, obtained from [ForEveryone]. Scopes that have no stored value yet still
// run the feature's resolver on their next check, so update the resolver as
// well when making a rollout permanent.
type Everyone struct{}

// Activate overwrites every stored value of flag with true. It panics if ctx
// does not carry an application scope or if flag is not registered.
func (Everyone) Activate[S Scope](ctx context.Context, flag *Flag[S, bool]) error {
	return updateAll(ctx, owned(ctx, "feature.Everyone.Activate", flag), flag.name, true)
}

// ActivateWith overwrites every stored value of flag with value. It returns an
// error if value is the zero value. Call [Everyone.Deactivate] instead. It
// panics if ctx does not carry an application scope or if flag is not
// registered.
func (Everyone) ActivateWith[S Scope, V any](ctx context.Context, flag *Flag[S, V], value V) error {
	f := owned(ctx, "feature.Everyone.ActivateWith", flag)
	if err := activating(flag.name, value); err != nil {
		return err
	}

	return updateAll(ctx, f, flag.name, value)
}

// Deactivate overwrites every stored value of flag with the inactive zero
// value. It panics if ctx does not carry an application scope or if flag is not
// registered.
func (Everyone) Deactivate[S Scope, V any](ctx context.Context, flag *Flag[S, V]) error {
	var zero V

	return updateAll(ctx, owned(ctx, "feature.Everyone.Deactivate", flag), flag.name, zero)
}

// Forget deletes every stored value of flag across all scopes so every scope
// runs the resolver again on its next check. It panics if ctx does not carry an
// application scope or if flag is not registered.
func (Everyone) Forget[S Scope, V any](ctx context.Context, flag *Flag[S, V]) error {
	f := owned(ctx, "feature.Everyone.Forget", flag)
	if err := f.shared.store.Purge(ctx, flag.name); err != nil {
		return err
	}
	f.memo.forgetFeature(flag.name)

	return nil
}

func updateAll[V any](ctx context.Context, f *Features, name string, value V) error {
	encoded, err := encode(name, value)
	if err != nil {
		return err
	}
	if err := f.shared.store.UpdateAll(ctx, name, encoded); err != nil {
		return err
	}
	f.memo.forgetFeature(name)

	return nil
}

// memo holds the values one Features read or decided.
type memo struct {
	mu     sync.Mutex
	values map[Pair]any
}

func (m *memo) get[V any](feature, scope string) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[Pair{feature, scope}]
	typed, _ := value.(V)

	return typed, ok
}

// publish keeps the value unless the memo has one already, and returns the
// one it keeps, so checks that race agree.
func (m *memo) publish[V any](feature, scope string, value V) V {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[Pair]any{}
	} else if earlier, ok := m.values[Pair{feature, scope}]; ok {
		typed, _ := earlier.(V)
		return typed
	}
	m.values[Pair{feature, scope}] = value

	return value
}

func (m *memo) put(feature, scope string, value any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[Pair]any{}
	}
	m.values[Pair{feature, scope}] = value
}

func (m *memo) forget(feature, scope string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, Pair{feature, scope})
}

func (m *memo) forgetFeature(feature string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for pair := range m.values {
		if pair.Feature == feature {
			delete(m.values, pair)
		}
	}
}
