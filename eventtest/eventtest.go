// Package eventtest replaces an application's event dispatcher with a [Fake]
// that records dispatched events instead of running their listeners.
//
// Install a fake on a test client with [New], optionally scoped with [Only] or
// [Except], and assert on the events your code dispatched:
//
//	func TestPlacingAnOrder(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		dispatched := eventtest.New(client)
//
//		client.Post("/orders", url.Values{"total": {"2500"}}).AssertRedirect("/orders")
//
//		dispatched.AssertDispatched(func(e events.OrderPlaced) bool {
//			return e.Total == 2500
//		})
//	}
package eventtest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"go.laravel.com/event"
	"go.laravel.com/internal/fake"
)

// Fake records the events an application dispatches instead of running their
// listeners. Create and install one with [New]. Fake is safe for concurrent
// use.
type Fake struct {
	t      testing.TB
	only   []reflect.Type
	except []reflect.Type
	events fake.List[any]
}

// Option configures which event types a [Fake] records.
type Option func(f *Fake)

// Only restricts a [Fake] to record only events matching the concrete types of
// the given values, such as eventtest.Only(events.OrderPlaced{}). Events of
// other types still run their listeners and are not recorded.
func Only(events ...any) Option {
	return func(f *Fake) {
		f.only = append(f.only, types(events)...)
	}
}

// Except excludes the concrete types of the given values from being recorded.
// Excluded events run their listeners as usual, while all other events are
// recorded.
func Except(events ...any) Option {
	return func(f *Fake) {
		f.except = append(f.except, types(events)...)
	}
}

// New installs a [Fake] on the application that client tests and returns it.
// Recorded events include model lifecycle events such as model.Created. Inside
// a database transaction, the fake records an event only after the transaction
// commits, and discards it if the transaction rolls back.
//
// Assertions on the returned fake report failures to the client's test. New
// fails the test if an event fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }, with ...Option) *Fake {
	f := &Fake{}
	for _, option := range with {
		option(f)
	}
	f.t = fake.Install(client, "eventtest.New", "keep the fake that call returned, and assert on it", func(app interface{ Events() *event.Dispatcher }) bool {
		return app.Events().Fake(f)
	})

	return f
}

// Records reports whether the fake intercepts and records events of event's
// concrete type, based on any [Only] and [Except] options.
func (f *Fake) Records(event any) bool {
	t := reflect.TypeOf(event)

	return (len(f.only) == 0 || slices.Contains(f.only, t)) && !slices.Contains(f.except, t)
}

// Record stores a dispatched event in the fake.
func (f *Fake) Record(event any) {
	f.events.Add(event)
}

// Dispatched returns all recorded events of type E in the order they were
// dispatched. When E is an interface type, Dispatched returns every recorded
// event that implements E.
func (f *Fake) Dispatched[E any]() []E {
	var dispatched []E
	for _, event := range f.events.All() {
		if e, ok := event.(E); ok {
			dispatched = append(dispatched, e)
		}
	}

	return dispatched
}

// AssertDispatched fails the test unless an event of type E was dispatched.
// When match functions are provided, at least one dispatched event of type E
// must satisfy every match function:
//
//	dispatched.AssertDispatched[events.OrderPlaced]()
//	dispatched.AssertDispatched(func(e events.OrderPlaced) bool { return e.Total == 2500 })
func (f *Fake) AssertDispatched[E any](match ...func(E) bool) {
	f.t.Helper()

	dispatched := f.Dispatched[E]()
	if len(matching(dispatched, match)) > 0 {
		return
	}
	if len(match) > 0 && len(dispatched) > 0 {
		f.t.Errorf("eventtest: expected a %s that matches, but none of the %d dispatched matches", name[E](), len(dispatched))
		return
	}
	f.t.Errorf("eventtest: expected a %s to be dispatched, but it wasn't. Dispatched: %s", name[E](), f.names())
}

// AssertDispatchedTimes fails the test unless events of type E were dispatched
// the exact number of times given by times.
func (f *Fake) AssertDispatchedTimes[E any](times int) {
	f.t.Helper()

	if dispatched := len(f.Dispatched[E]()); dispatched != times {
		f.t.Errorf("eventtest: expected %s to be dispatched %d times, but it was dispatched %d", name[E](), times, dispatched)
	}
}

// AssertNotDispatched fails the test if any event of type E was dispatched.
// When match functions are provided, it fails only if a dispatched event of
// type E satisfies every match function.
func (f *Fake) AssertNotDispatched[E any](match ...func(E) bool) {
	f.t.Helper()

	if found := len(matching(f.Dispatched[E](), match)); found > 0 {
		f.t.Errorf("eventtest: expected no %s to be dispatched, but %d were", name[E](), found)
	}
}

// AssertNothingDispatched fails the test if the fake recorded any event.
func (f *Fake) AssertNothingDispatched() {
	f.t.Helper()

	if len(f.events.All()) > 0 {
		f.t.Errorf("eventtest: expected no events to be dispatched. Dispatched: %s", f.names())
	}
}

func (f *Fake) names() string {
	events := f.events.All()
	if len(events) == 0 {
		return "nothing"
	}
	names := make([]string, len(events))
	for i, event := range events {
		names[i] = fmt.Sprintf("%T", event)
	}

	return fmt.Sprint(names)
}

func matching[E any](events []E, match []func(E) bool) []E {
	return slices.DeleteFunc(events, func(e E) bool {
		return slices.ContainsFunc(match, func(m func(E) bool) bool { return !m(e) })
	})
}

func name[E any]() string {
	return reflect.TypeFor[E]().String()
}

func types(events []any) []reflect.Type {
	t := make([]reflect.Type, len(events))
	for i, event := range events {
		t[i] = reflect.TypeOf(event)
	}

	return t
}
