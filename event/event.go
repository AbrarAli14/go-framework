// Package event dispatches application events to registered listeners.
//
// An event can be a value of any type, such as an OrderPlaced struct, and a
// [Listener] is a function created with [Listen] or [ListenAtDispatch] that
// handles it:
//
//	events := event.New([]event.Listener{
//		event.Listen(func(ctx context.Context, e OrderPlaced) error {
//			slog.InfoContext(ctx, "Order placed.", "order", e.OrderID)
//			return nil
//		}),
//	})
//
//	err := events.Dispatch(ctx, OrderPlaced{OrderID: 42})
//
// Register listeners on the application in Options.Listeners with
// laravel.Listen, and call [Dispatch] to deliver events to the listeners of the
// application carried by ctx. When an event is dispatched inside a database
// transaction, listeners created with [Listen] wait until the outermost
// transaction commits before running.
package event

import (
	"context"
	"errors"
	"reflect"
	"sync"

	"go.laravel.com/db"
	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/hooks"
	"go.laravel.com/internal/scope"
)

// Listener handles dispatched events of a single type. Create one with
// [Listen] or [ListenAtDispatch].
//
// A listener whose event type is an interface receives every dispatched event
// that implements that interface, so a listener for any receives every event.
type Listener struct {
	event           reflect.Type
	handle          func(ctx context.Context, event any) error
	atDispatch      bool
	continueOnError bool
	// only, when it isn't nil, narrows the event types the listener
	// receives, as hooks.OnlyEvents describes.
	only func(event reflect.Type) bool
}

// Listen returns a [Listener] that calls handle for each dispatched event of
// type E. When the event is dispatched inside a database transaction, handle
// waits until the outermost transaction commits and then runs with a context
// outside the transaction.
func Listen[E any](handle func(ctx context.Context, event E) error) Listener {
	return Listener{
		event: reflect.TypeFor[E](),
		handle: func(ctx context.Context, event any) error {
			return handle(ctx, event.(E))
		},
	}
}

// ListenAtDispatch returns a [Listener] that calls handle for each event of
// type E as soon as it is dispatched, using the dispatch's ctx rather than
// waiting for a transaction to commit. Inside a transaction, writes performed
// through ctx join the transaction, and returning an error fails the dispatch
// so returning it from the transaction callback rolls the transaction back.
func ListenAtDispatch[E any](handle func(ctx context.Context, event E) error) Listener {
	l := Listen(handle)
	l.atDispatch = true

	return l
}

// ContinueOnError returns a copy of l whose error does not stop later
// listeners from running. [Dispatcher.Dispatch] runs the remaining listeners
// and returns the error from l joined with any errors they return. Laravel's
// broadcasting listener uses this option so a failed broadcast does not skip
// other listeners.
func (l Listener) ContinueOnError() Listener {
	l.continueOnError = true

	return l
}

func init() {
	hooks.OnlyEvents = func(listener any, accepts func(event reflect.Type) bool) any {
		l := listener.(Listener)
		l.only = accepts

		return l
	}
}

func (l Listener) receives(t reflect.Type) bool {
	if l.only != nil && !l.only(t) {
		return false
	}
	if l.event.Kind() == reflect.Interface {
		return t.Implements(l.event)
	}

	return t == l.event
}

// Fake intercepts dispatched events in tests instead of running their
// listeners. Install one with [Dispatcher.Fake] or through eventtest.New.
type Fake interface {
	// Records reports whether the fake intercepts events of this type. Events
	// for which Records returns false still run their real listeners.
	Records(event any) bool
	// Record stores a dispatched event.
	Record(event any)
}

// Dispatcher delivers dispatched events to their matching listeners. A nil
// *Dispatcher is valid and delivers events to no listeners.
type Dispatcher struct {
	all  []Listener
	fake fake.Slot[Fake]
	// byType holds each event type's listeners, in registration order,
	// once an event of the type has been dispatched.
	byType sync.Map
}

// New returns a [Dispatcher] configured with the given listeners.
func New(all []Listener) *Dispatcher {
	return &Dispatcher{all: all}
}

// Fake installs f to record matching events instead of running their
// listeners. It returns false and makes no change if a fake is already
// installed. Tests typically install a fake through eventtest.New.
func (d *Dispatcher) Fake(f Fake) bool {
	return d.fake.Set(f)
}

// Dispatch delivers event to the listeners of the application carried by ctx,
// matching [Dispatcher.Dispatch]. Use it in code below a handler that has only
// a [context.Context]:
//
//	func Place(ctx context.Context, order models.Order) error {
//		return db.Transaction(ctx, func(ctx context.Context) error {
//			if err := model.Create(ctx, &order); err != nil {
//				return err
//			}
//
//			return event.Dispatch(ctx, events.OrderPlaced{OrderID: order.ID})
//		})
//	}
//
// Dispatch panics if ctx does not carry an application scope, such as
// [context.Background], or if event is nil.
func Dispatch(ctx context.Context, event any) error {
	return scope.Get[interface{ Events() *Dispatcher }](ctx, "event.Dispatch").Events().Dispatch(ctx, event)
}

type mutedKey struct{}

// Muted returns a copy of ctx for which dispatched events reach neither
// listeners nor fakes. Use it when bulk writes, such as in a seeder, should
// not trigger side effects like sending email:
//
//	err := model.Create(event.Muted(ctx), &user)
func Muted(ctx context.Context) context.Context {
	return context.WithValue(ctx, mutedKey{}, true)
}

func muted(ctx context.Context) bool {
	return ctx.Value(mutedKey{}) != nil
}

// Dispatch runs every matching listener for event in registration order on the
// caller's goroutine with ctx. If a listener returns an error, Dispatch stops
// and returns that error unless the listener was configured with
// [Listener.ContinueOnError], in which case Dispatch runs the remaining
// listeners and returns all errors joined together. Dispatch panics if event
// is nil.
//
// When ctx is inside a database transaction, such as in [db.Transaction],
// Dispatch runs listeners created with [ListenAtDispatch] immediately inside
// the transaction and defers all other listeners until the outermost
// transaction commits, using [db.AfterCommit]. Rolling back the transaction
// discards deferred listeners. If a deferred listener fails, the committed
// data remains and the transaction reports the error as a
// [*db.AfterCommitError].
//
// If an event type defines an AtDispatch() bool method that returns true,
// Dispatch runs all of its listeners immediately in the transaction, as if
// each had been registered with [ListenAtDispatch], and any active [Fake]
// records the event immediately:
//
//	func (OrderPlaced) AtDispatch() bool { return true }
func (d *Dispatcher) Dispatch(ctx context.Context, event any) error {
	if d == nil || muted(ctx) {
		return nil
	}
	if event == nil {
		panic("event: Dispatch needs an event, such as OrderPlaced{OrderID: 42}, but got nil")
	}

	now := !db.InTransaction(ctx) || runsAtDispatch(event)
	if f, ok := d.fake.Get(); ok && f.Records(event) {
		if now {
			f.Record(event)
			return nil
		}
		return db.AfterCommit(ctx, func(context.Context) error {
			f.Record(event)
			return nil
		})
	}

	listeners := d.of(reflect.TypeOf(event))
	if now {
		return d.run(ctx, listeners, event)
	}

	var atDispatch, afterCommit []Listener
	for _, l := range listeners {
		if l.atDispatch {
			atDispatch = append(atDispatch, l)
		} else {
			afterCommit = append(afterCommit, l)
		}
	}
	if err := d.run(ctx, atDispatch, event); err != nil {
		return err
	}
	if len(afterCommit) == 0 {
		return nil
	}

	return db.AfterCommit(ctx, func(ctx context.Context) error {
		return d.run(ctx, afterCommit, event)
	})
}

func runsAtDispatch(event any) bool {
	e, ok := event.(interface{ AtDispatch() bool })

	return ok && e.AtDispatch()
}

// HasListeners reports whether dispatching event with ctx would invoke at
// least one listener or be recorded by an active [Fake].
func (d *Dispatcher) HasListeners(ctx context.Context, event any) bool {
	if d == nil || muted(ctx) {
		return false
	}

	f, ok := d.fake.Get()

	return (ok && f.Records(event)) || len(d.of(reflect.TypeOf(event))) > 0
}

func (d *Dispatcher) run(ctx context.Context, listeners []Listener, event any) error {
	var errs []error
	for _, l := range listeners {
		if err := l.handle(ctx, event); err != nil {
			errs = append(errs, err)
			if !l.continueOnError {
				break
			}
		}
	}
	if len(errs) == 1 {
		return errs[0]
	}

	return errors.Join(errs...)
}

// of returns the listeners of events of type t.
func (d *Dispatcher) of(t reflect.Type) []Listener {
	if cached, ok := d.byType.Load(t); ok {
		return cached.([]Listener)
	}

	var matching []Listener
	for _, listener := range d.all {
		if listener.receives(t) {
			matching = append(matching, listener)
		}
	}
	d.byType.Store(t, matching)

	return matching
}
