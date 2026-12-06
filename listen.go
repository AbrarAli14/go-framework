package laravel

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.laravel.com/event"
	"go.laravel.com/queue"
)

// Listener handles dispatched application events registered in
// [Options.Listeners]. Create one with [Listen], [ListenAtDispatch], or
// [ListenQueued]:
//
//	var All = []laravel.Listener{
//		laravel.Listen(SendReceipt),
//	}
type Listener interface {
	listener() event.Listener
}

// dispatched is a listener that the dispatch runs.
type dispatched event.Listener

func (l dispatched) listener() event.Listener {
	return event.Listener(l)
}

// Listen creates a [Listener] that calls handle for each dispatched event of
// type E:
//
//	func SendReceipt(ctx context.Context, e events.OrderPlaced) error {
//		// Email the receipt...
//	}
//
// When E is an interface type, handle receives every dispatched event that
// implements E. If an event is dispatched inside a database transaction,
// handle waits until the transaction commits, as [event.Dispatcher.Dispatch]
// describes.
func Listen[E any](handle func(ctx context.Context, event E) error) Listener {
	return dispatched(event.Listen(handle))
}

// ListenAtDispatch creates a [Listener] that runs immediately during dispatch
// with the caller's context rather than waiting for a transaction to commit.
// Inside a database transaction, writes through ctx join that transaction so
// they commit or roll back together, and returning an error fails the
// dispatch:
//
//	func ReserveStock(ctx context.Context, e events.OrderPlaced) error {
//		return model.Create(ctx, &models.Reservation{OrderID: e.OrderID})
//	}
func ListenAtDispatch[E any](handle func(ctx context.Context, event E) error) Listener {
	return dispatched(event.ListenAtDispatch(handle))
}

// ListenQueued creates a [QueuedListener] that turns each dispatched event of
// type E into a job of type J and pushes it onto the application's queue. The
// returned job is a standard queue job with a Handle method and optional
// JobOptions, Failed, Middleware, DebounceID, and JobName methods:
//
//	type SendReceipt struct {
//		OrderID int64
//		Email   string
//	}
//
//	func QueueReceipt(e events.OrderPlaced) SendReceipt {
//		return SendReceipt{OrderID: e.OrderID, Email: e.Email}
//	}
//
//	func (j SendReceipt) Handle(ctx context.Context) error {
//		// Email the receipt...
//	}
//
//	var All = []laravel.Listener{
//		laravel.ListenQueued(QueueReceipt),
//	}
//
// Laravel automatically registers job type J with the queue. If J implements
// ShouldQueue() bool and returns false, the listener skips pushing the job.
// When an event is dispatched inside a transaction, the job is pushed only
// after the transaction commits and is discarded on rollback. Any push error
// (or execution error on the sync connection) is returned as the listener's
// error.
func ListenQueued[E, J any](job func(event E) J) QueuedListener[E, J] {
	return QueuedListener[E, J]{job: job}
}

// QueuedListener is a [Listener] created by [ListenQueued] that dispatches a
// queued job for each matching event.
type QueuedListener[E, J any] struct {
	job        func(event E) J
	connection string
	delay      time.Duration
}

// Connection returns a copy of l that dispatches its jobs to the named queue
// connection instead of the default connection.
func (l QueuedListener[E, J]) Connection(name string) QueuedListener[E, J] {
	l.connection = name

	return l
}

// Delay returns a copy of l that waits d before making dispatched jobs
// available to workers.
func (l QueuedListener[E, J]) Delay(d time.Duration) QueuedListener[E, J] {
	l.delay = d

	return l
}

func (l QueuedListener[E, J]) listener() event.Listener {
	return event.Listen(func(ctx context.Context, e E) error {
		j := l.job(e)
		if skip, ok := any(j).(interface{ ShouldQueue() bool }); ok && !skip.ShouldQueue() {
			return nil
		}
		q := queue.From(ctx)
		if l.connection != "" {
			q = q.Connection(l.connection)
		}
		if l.delay > 0 {
			q = q.Delay(l.delay)
		}
		_, err := q.Dispatch(ctx, j)

		return err
	})
}

func (l QueuedListener[E, J]) queued() (job any, connection string) {
	return *new(J), l.connection
}

// queuedListener is a listener that pushes jobs. Its queued method returns
// a value of its job type, which the application's queue must know, and
// the connection it pushes to.
type queuedListener interface {
	queued() (job any, connection string)
}

func bind(listeners []Listener) []event.Listener {
	bound := make([]event.Listener, len(listeners))
	for i, l := range listeners {
		bound[i] = l.listener()
	}

	return bound
}

// queuedJobs returns a value of each queued listener's job type.
func queuedJobs(listeners []Listener) []any {
	var jobs []any
	for _, l := range listeners {
		if q, ok := l.(queuedListener); ok {
			job, _ := q.queued()
			jobs = append(jobs, job)
		}
	}

	return jobs
}

// checkListeners reports the connections of queued listeners that the
// queue doesn't have.
func checkListeners(listeners []Listener, q *queue.Queue) error {
	var errs []error
	for _, l := range listeners {
		listener, ok := l.(queuedListener)
		if !ok {
			continue
		}
		job, connection := listener.queued()
		if connection == "" {
			continue
		}
		if err := q.CheckConnection(connection); err != nil {
			errs = append(errs, fmt.Errorf("laravel: the queued listener %T can't push to the queue connection %q: %w", job, connection, err))
		}
	}

	return errors.Join(errs...)
}
