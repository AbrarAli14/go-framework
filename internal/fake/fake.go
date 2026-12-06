// Package fake holds the fakes that a test puts in place of an
// application's services once the application is built, and finds the test
// that a test client's context belongs to.
package fake

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"go.laravel.com/internal/scope"
)

// A Slot holds the fake of one of an application's services, or nothing.
// Its zero value is empty, and it's safe for concurrent use.
type Slot[F any] struct {
	fake atomic.Pointer[F]
}

// Get returns the fake, and false when there is none, as for a nil slot.
func (s *Slot[F]) Get() (F, bool) {
	if s != nil {
		if f := s.fake.Load(); f != nil {
			return *f, true
		}
	}
	var zero F

	return zero, false
}

// Set puts f in the slot, and reports false, leaving the slot as it was,
// when it holds a fake already.
func (s *Slot[F]) Set(f F) bool {
	return s.fake.CompareAndSwap(nil, &f)
}

// A List holds what a fake recorded, in the order it arrived. Its zero
// value is empty, and it's safe for concurrent use.
type List[T any] struct {
	mu    sync.Mutex
	items []T
}

// Add records item.
func (l *List[T]) Add(item T) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.items = append(l.items, item)
}

// All returns a copy of every recorded item.
func (l *List[T]) All() []T {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]T(nil), l.items...)
}

// A Sequence hands out a fake's answers in order, and then its fallback.
// Its zero value is empty, and it's safe for concurrent use.
type Sequence[A any] struct {
	mu       sync.Mutex
	answers  []A
	fallback A
}

// Add appends answers to the ones still to hand out.
func (s *Sequence[A]) Add(answers ...A) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = append(s.answers, answers...)
}

// WhenEmpty sets the answer that Next returns once every answer is taken.
func (s *Sequence[A]) WhenEmpty(fallback A) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fallback = fallback
}

// Next takes the next answer, or returns the fallback, which is the zero A
// unless WhenEmpty set one.
func (s *Sequence[A]) Next() A {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.answers) == 0 {
		return s.fallback
	}
	next := s.answers[0]
	s.answers = s.answers[1:]

	return next
}

type testKey struct{}

// WithTest returns a copy of ctx that belongs to t, as a test client's
// context does.
func WithTest(ctx context.Context, t testing.TB) context.Context {
	return context.WithValue(ctx, testKey{}, t)
}

// Test returns the test that ctx belongs to. It panics when ctx isn't a
// test client's, naming function, the exported function that needed it.
func Test(ctx context.Context, function string) testing.TB {
	t, ok := ctx.Value(testKey{}).(testing.TB)
	if !ok {
		panic(function + " needs a test client, such as the one tests.New returns: pass the client, not t.Context() or context.Background()")
	}

	return t
}

// A Client is a test client of an application, such as a
// *laraveltest.Client, whose Context carries the application and the test.
type Client interface {
	Context() context.Context
}

// Install puts a fake in the application that client tests, with install,
// which receives the application as A, and returns the test, for the
// fake's failures. function names the exported function that installs it.
// When install reports false, the application has a fake of the kind
// already, and the test fails with hint, which says what to do instead.
func Install[A any](client Client, function, hint string, install func(app A) bool) testing.TB {
	ctx := client.Context()
	t := Test(ctx, function)
	t.Helper()
	if !install(scope.Get[A](ctx, function)) {
		t.Fatalf("%s: the application under test has this kind of fake already, from an earlier call: %s", function, hint)
	}

	return t
}
