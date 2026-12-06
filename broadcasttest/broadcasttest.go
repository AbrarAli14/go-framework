// Package broadcasttest replaces an application's broadcaster with a [Fake]
// that records broadcasts instead of publishing or queueing them.
//
// Install a fake on a test client with [New], run the code under test, and
// assert against the recorded broadcasts:
//
//	func TestShippingAnOrderBroadcastsIt(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		broadcasts := broadcasttest.New(client)
//
//		client.Post("/orders/42/ship", nil).AssertOK()
//
//		broadcasts.AssertBroadcasted(func(e events.OrderShipped, b broadcasttest.Broadcast) bool {
//			return b.Payload()["tracking_number"] == "TRACK-123"
//		})
//	}
package broadcasttest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.laravel.com/broadcast"
	"go.laravel.com/internal/fake"
)

// Fake is a broadcast driver that records each broadcast instead of queueing
// or publishing it. Assertions report failures on the test associated with the
// client passed to [New]. Fake is safe for concurrent use.
type Fake struct {
	t          testing.TB
	broadcasts fake.List[Broadcast]
}

// Broadcast is a message recorded by a [Fake].
type Broadcast struct {
	broadcast.QueuedMessage
	// Queued reports whether the broadcaster would have queued a job to publish
	// the message instead of publishing it immediately. When Queued is true,
	// QueueConnection and Queue name the destination queue.
	Queued bool
}

// New installs a [Fake] on the application that client tests and returns it.
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a broadcast fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }) *Fake {
	f := &Fake{}
	f.t = fake.Install(client, "broadcasttest.New", "keep the fake that call returned, and assert on it", func(app interface{ Broadcast() *broadcast.Broadcaster }) bool {
		return app.Broadcast().Fake(f)
	})

	return f
}

// Publish records a message that would have been published immediately. It
// always returns a nil error.
func (f *Fake) Publish(_ context.Context, message broadcast.Message) error {
	f.broadcasts.Add(Broadcast{QueuedMessage: broadcast.QueuedMessage{Message: message}})

	return nil
}

// RecordQueued records a message that would have been queued for publishing.
// Inside a database transaction, the broadcaster calls RecordQueued only after
// the transaction commits. It always returns a nil error.
func (f *Fake) RecordQueued(_ context.Context, message broadcast.QueuedMessage) error {
	f.broadcasts.Add(Broadcast{QueuedMessage: message, Queued: true})

	return nil
}

// Broadcasts returns a copy of every recorded broadcast, oldest first.
func (f *Fake) Broadcasts() []Broadcast {
	return f.broadcasts.All()
}

// Broadcasted returns all recorded broadcasts whose event has type E, oldest
// first.
func (f *Fake) Broadcasted[E any]() []Broadcast {
	var of []Broadcast
	for _, b := range f.Broadcasts() {
		if _, ok := b.Event.(E); ok {
			of = append(of, b)
		}
	}

	return of
}

// Named returns all recorded broadcasts with the event name that subscribers
// listen for, oldest first. It includes both broadcasted events and messages
// sent with [broadcast.Broadcaster.Send].
func (f *Fake) Named(name string) []Broadcast {
	var named []Broadcast
	for _, b := range f.Broadcasts() {
		if b.Name == name {
			named = append(named, b)
		}
	}

	return named
}

// AssertBroadcasted fails the test unless an event of type E was broadcast.
// When match functions are provided, at least one recorded broadcast of E must
// satisfy every match function. Each match function receives the event and its
// [Broadcast] metadata, including its channels and payload:
//
//	broadcasts.AssertBroadcasted(func(e events.OrderShipped, b broadcasttest.Broadcast) bool {
//		return e.OrderID == 42 && b.Queued && b.Queue == "broadcasts"
//	})
func (f *Fake) AssertBroadcasted[E any](match ...func(event E, b Broadcast) bool) {
	f.t.Helper()
	broadcasts := f.Broadcasted[E]()
	if len(broadcasts) == 0 {
		f.t.Errorf("%s wasn't broadcast; the broadcasts were: %s", eventType[E](), f.recorded())
		return
	}
	if slices.ContainsFunc(broadcasts, func(b Broadcast) bool {
		return !slices.ContainsFunc(match, func(m func(E, Broadcast) bool) bool { return !m(b.Event.(E), b) })
	}) {
		return
	}
	payloads := make([]string, len(broadcasts))
	for i, b := range broadcasts {
		payloads[i] = string(b.Data)
	}
	f.t.Errorf("no broadcast of %s matches; its payloads were: %s", eventType[E](), listed(payloads))
}

// AssertBroadcastedTimes fails the test unless events of type E were broadcast
// the exact number of times given by times.
func (f *Fake) AssertBroadcastedTimes[E any](times int) {
	f.t.Helper()
	if count := len(f.Broadcasted[E]()); count != times {
		f.t.Errorf("%s was broadcast %d times, not %d; the broadcasts were: %s", eventType[E](), count, times, f.recorded())
	}
}

// AssertNotBroadcasted fails the test if any event of type E was broadcast.
func (f *Fake) AssertNotBroadcasted[E any]() {
	f.t.Helper()
	if count := len(f.Broadcasted[E]()); count > 0 {
		f.t.Errorf("%s was broadcast %d times; the broadcasts were: %s", eventType[E](), count, f.recorded())
	}
}

// AssertNothingBroadcasted fails the test if any event or message was
// broadcast.
func (f *Fake) AssertNothingBroadcasted() {
	f.t.Helper()
	if len(f.Broadcasts()) > 0 {
		f.t.Errorf("nothing should have been broadcast, but these were: %s", f.recorded())
	}
}

func (f *Fake) recorded() string {
	var lines []string
	for _, b := range f.Broadcasts() {
		channels := make([]string, len(b.Channels))
		for i, channel := range b.Channels {
			channels[i] = channel.String()
		}
		lines = append(lines, fmt.Sprintf("%s on %s", b.Name, strings.Join(channels, ", ")))
	}

	return listed(lines)
}

func listed(lines []string) string {
	if len(lines) == 0 {
		return "none"
	}

	return "\n\t" + strings.Join(lines, "\n\t")
}

func eventType[E any]() string {
	return reflect.TypeFor[E]().String()
}
