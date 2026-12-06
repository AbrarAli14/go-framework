// Package task runs functions concurrently, with a time limit, or in separate
// goroutines while keeping the application's scope in each piece of work:
//
//	users := task.Go(r, db.Table("users").Count)
//	orders := task.Go(r, db.Table("orders").Count)
//
//	userCount, err := users.Wait()
//	// ...
//	orderCount, err := orders.Wait()
//
// Use [Run] to run functions concurrently and wait for all of them, [Both] to
// run two value-returning functions concurrently, [NewGroup] to collect a
// dynamic set of concurrent functions, [Map] and [Each] to process a slice
// with a concurrency limit, [First] to race competing functions, [Timeout] to
// bound how long a function may run, [Sleep] to pause with context
// cancellation, and [Go] to start background work you collect later with
// [Task.Wait].
//
// Each function receives a context that preserves the caller's values, such as
// the application, the authenticated user, and the active trace, so the
// database, cache, and HTTP client work as they do in the caller. A panic in a
// function is recovered and returned as a [*web.PanicError], which produces a
// 500 response instead of crashing the process.
//
// Inside a database transaction, such as in [db.Transaction] or a test using
// laraveltest.RefreshDatabase, functions still run concurrently and their
// queries share the transaction's connection in turn.
//
// For fire-and-forget work that no caller waits for, use web.Request.Background
// or laravel.Background, which the server waits for during shutdown.
package task

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/callsite"
	"go.laravel.com/internal/cause"
	"go.laravel.com/web"
)

// Run executes the given functions concurrently, waits for all of them to
// finish, and returns the first non-nil error:
//
//	var user models.User
//	var orders []models.Order
//	err := task.Run(r,
//		func(ctx context.Context) (err error) {
//			user, err = model.Find[models.User](ctx, id)
//			return err
//		},
//		func(ctx context.Context) (err error) {
//			orders, err = model.Query[models.Order]().Where("user_id", "=", id).Get(ctx)
//			return err
//		},
//	)
//
// When one function fails, Run cancels the context passed to the remaining
// functions with that error as the cause so they can stop early. Each function
// writes to its own variables, and Run returns only after every function has
// returned, so the caller can read those results safely once Run completes.
func Run(ctx context.Context, fns ...func(ctx context.Context) error) error {
	g := NewGroup(ctx)
	for _, fn := range fns {
		g.Go(fn)
	}

	return g.Wait()
}

// Both executes fnA and fnB concurrently and returns both values once both
// finish. If either function fails or panics, Both cancels the other's context
// with that error as the cause, waits for both to return, and returns the zero
// values with the first error:
//
//	user, orders, err := task.Both(r,
//		func(ctx context.Context) (models.User, error) { return model.Find[models.User](ctx, id) },
//		func(ctx context.Context) ([]models.Order, error) {
//			return model.Query[models.Order]().WhereEq("user_id", id).Get(ctx)
//		},
//	)
func Both[A, B any](ctx context.Context, fnA func(ctx context.Context) (A, error), fnB func(ctx context.Context) (B, error)) (A, B, error) {
	var (
		a A
		b B
	)
	err := Run(ctx,
		func(ctx context.Context) (err error) {
			a, err = fnA(ctx)
			return err
		},
		func(ctx context.Context) (err error) {
			b, err = fnB(ctx)
			return err
		},
	)
	if err != nil {
		var zeroA A
		var zeroB B
		return zeroA, zeroB, err
	}

	return a, b, nil
}

// Group runs a dynamic set of functions concurrently with shared cancellation
// on the first error, preserving the application scope and recovering panics
// as [*web.PanicError]. Create a Group with [NewGroup], add functions with
// [Group.Go], and wait for them with [Group.Wait]:
//
//	g := task.NewGroup(r)
//	g.Go(func(ctx context.Context) error { return syncContacts(ctx) })
//	if includeBilling {
//		g.Go(func(ctx context.Context) error { return syncInvoices(ctx) })
//	}
//	if err := g.Wait(); err != nil {
//		return web.Fail(err)
//	}
type Group struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
	once   sync.Once
	first  error
}

// NewGroup creates a [*Group] derived from ctx. Always call [Group.Wait] to
// release resources and wait for every started function to finish.
func NewGroup(ctx context.Context) *Group {
	ctx, cancel := context.WithCancelCause(ctx)

	return &Group{ctx: ctx, cancel: cancel}
}

// Go starts fn in a new goroutine belonging to g. The function receives the
// group's context, which is canceled when any function in g returns an error
// or panics.
func (g *Group) Go(fn func(ctx context.Context) error) {
	g.wg.Go(func() {
		if _, err := result(g.ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, fn(ctx) }); err != nil {
			g.once.Do(func() {
				g.first = err
				g.cancel(err)
			})
		}
	})
}

// Wait blocks until every function started with [Group.Go] returns, releases
// the group's context, and returns the first non-nil error, if any.
func (g *Group) Wait() error {
	g.wg.Wait()
	g.cancel(nil)

	return g.first
}

// Map calls fn for each element of items with at most limit calls running at
// once, and returns the results in the same order as items. Use it to fan out
// work, such as fetching pages from an API, without flooding the upstream
// service:
//
//	responses, err := task.Map(r, orgs, 5, func(ctx context.Context, org string) (*httpclient.Response, error) {
//		return httpclient.URLParameters("org", org).Get(ctx, "https://api.github.com/orgs/{org}")
//	})
//
// When a call returns an error, Map stops starting new calls, cancels the
// context of calls still in flight, waits for them to finish, and returns that
// first error. Map panics if limit is less than 1.
func Map[T, R any](ctx context.Context, items []T, limit int, fn func(ctx context.Context, item T) (R, error)) ([]R, error) {
	if limit < 1 {
		panic(fmt.Sprintf("task.Map: the limit is %d, but it must be at least 1, such as 5", limit))
	}
	results := make([]R, len(items))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var (
		wg    sync.WaitGroup
		next  atomic.Int64
		once  sync.Once
		first error
	)
	fail := func(err error) {
		once.Do(func() {
			first = err
			cancel(err)
		})
	}
	for range min(limit, len(items)) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < len(items); i = int(next.Add(1) - 1) {
				if ctx.Err() != nil {
					fail(cause.Of(ctx))
					return
				}
				var err error
				if results[i], err = result(ctx, func(ctx context.Context) (R, error) { return fn(ctx, items[i]) }); err != nil {
					fail(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if first != nil {
		return nil, first
	}

	return results, nil
}

// Each calls fn for each element of items with at most limit calls running at
// once, stopping at the first error as [Map] does. Use it for bounded
// concurrent work that produces no result slice:
//
//	err := task.Each(r, emails, 5, func(ctx context.Context, email string) error {
//		return mail.Send(ctx, email, welcome)
//	})
//
// Each panics if limit is less than 1.
func Each[T any](ctx context.Context, items []T, limit int, fn func(ctx context.Context, item T) error) error {
	if limit < 1 {
		panic(fmt.Sprintf("task.Each: the limit is %d, but it must be at least 1, such as 5", limit))
	}
	_, err := Map(ctx, items, limit, func(ctx context.Context, item T) (struct{}, error) {
		return struct{}{}, fn(ctx, item)
	})

	return err
}

// First runs the given functions concurrently and returns the result of
// whichever finishes first, such as racing a primary and backup service:
//
//	rates, err := task.First(r, primary.LatestRates, backup.LatestRates)
//
// The first function to return wins, even if it returns an error. Once one
// function finishes, First cancels the context of the others and returns
// immediately without waiting for them, discarding their results. Pass
// functions that stop promptly when their context is canceled, such as database
// queries and HTTP requests. First panics if no functions are provided.
func First[T any](ctx context.Context, fns ...func(ctx context.Context) (T, error)) (T, error) {
	if len(fns) == 0 {
		panic("task.First: pass at least one function")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	finished := make(chan outcome[T], len(fns))
	for _, fn := range fns {
		go func() {
			value, err := result(ctx, fn)
			finished <- outcome[T]{value, err}
		}()
	}
	won := <-finished

	return won.value, won.err
}

// Timeout runs fn with a context that expires after limit and returns fn's
// result, or a [*TimeoutError] if the limit expires first:
//
//	res, err := task.Timeout(r, 3*time.Second, func(ctx context.Context) (*httpclient.Response, error) {
//		return httpclient.Get(ctx, "https://rates.example.com/latest")
//	})
//	if _, ok := errors.AsType[*task.TimeoutError](err); ok {
//		// Fall back to the rates from the cache...
//	}
//
// A handler that fails with a [*TimeoutError] responds with 504 Gateway
// Timeout. When the limit expires, Timeout cancels fn's context and returns
// immediately without waiting for fn to finish, discarding its result.
func Timeout[T any](ctx context.Context, limit time.Duration, fn func(ctx context.Context) (T, error)) (T, error) {
	timedOut := &TimeoutError{Limit: limit}
	limited, cancel := context.WithTimeoutCause(ctx, limit, timedOut)
	defer cancel()

	finished := make(chan outcome[T], 1)
	go func() {
		value, err := result(limited, fn)
		finished <- outcome[T]{value, err}
	}()

	select {
	case done := <-finished:
		return done.value, timeoutOf(limited, done.err)
	case <-limited.Done():
		var zero T

		return zero, cause.Of(limited)
	}
}

// timeoutOf returns err, or the context's cause along with its error when err
// is the context ending, so fn returning ctx.Err() at the limit reads as a
// timeout.
func timeoutOf(ctx context.Context, err error) error {
	if err != nil && err == ctx.Err() {
		return cause.Of(ctx)
	}

	return err
}

// TimeoutError reports that work started by [Timeout] did not finish within its
// time limit. Returning it from a handler produces a 504 Gateway Timeout
// response, and it matches [context.DeadlineExceeded] with errors.Is.
type TimeoutError struct {
	// Limit is the duration allowed for the work.
	Limit time.Duration
}

// Error returns a message describing the exceeded time limit.
func (e *TimeoutError) Error() string {
	return fmt.Sprintf("task: the work didn't finish within %s", e.Limit)
}

// Unwrap returns [context.DeadlineExceeded].
func (e *TimeoutError) Unwrap() error {
	return context.DeadlineExceeded
}

// Timeout reports true, implementing the net.Error timeout interface.
func (e *TimeoutError) Timeout() bool {
	return true
}

// StatusCode returns 504 Gateway Timeout.
func (e *TimeoutError) StatusCode() int {
	return http.StatusGatewayTimeout
}

// Sleep pauses for d, such as between calls to a rate-limited API, and returns
// nil. If ctx is canceled before d elapses, Sleep returns immediately with an
// error that matches both the context's error and its cause with errors.Is:
//
//	if err := task.Sleep(ctx, 500*time.Millisecond); err != nil {
//		return err
//	}
func Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return cause.Of(ctx)
	}
}

// Task represents a function running in a goroutine started by [Go]. Call
// [Task.Wait] to wait for it and collect its result.
type Task[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// Go starts fn in a separate goroutine and returns immediately so the caller
// can do other work and collect the result later with [Task.Wait]:
//
//	orders := task.Go(r, db.Table("orders").Count)
//
//	users, err := db.Table("users").Count(r)
//	if err != nil {
//		return web.Fail(err)
//	}
//	count, err := orders.Wait()
//
// The function receives a context that preserves ctx's values and cancellation,
// so it stops when the request ends. Errors are not reported automatically, so
// check the error returned by [Task.Wait]. A task that no caller waits for
// keeps running, and the server does not wait for it during shutdown. For
// shutdown-tracked background work, use web.Request.Background instead.
func Go[T any](ctx context.Context, fn func(ctx context.Context) (T, error)) *Task[T] {
	t := &Task[T]{done: make(chan struct{})}
	go func() {
		defer close(t.done)
		t.value, t.err = result(ctx, fn)
	}()

	return t
}

// Wait blocks until the task's function finishes and returns its value and
// error. A panic in the function is returned as a [*web.PanicError]. Wait is
// safe to call more than once and from multiple goroutines.
func (t *Task[T]) Wait() (T, error) {
	<-t.done

	return t.value, t.err
}

type outcome[T any] struct {
	value T
	err   error
}

// result runs fn as work of its own in ctx's transaction, if it has one,
// and returns a panic in it as a [web.PanicError].
func result[T any](ctx context.Context, fn func(ctx context.Context) (T, error)) (value T, err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			err = &web.PanicError{Value: panicked, Stack: callsite.Stack()}
		}
	}()

	return fn(db.Concurrent(ctx))
}
