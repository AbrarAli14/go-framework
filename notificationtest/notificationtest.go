// Package notificationtest replaces an application's notifier with a [Fake]
// that records notifications instead of sending them.
//
// Install a fake on a test client with [New] and assert on the notifications
// your code sent:
//
//	func TestPayingAnInvoiceNotifiesTheCustomer(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options(), laraveltest.RefreshDatabase)
//		sent := notificationtest.New(client)
//
//		client.Post("/invoices/1/pay", nil).AssertRedirect("/invoices/1")
//
//		sent.AssertSentTo[notifications.InvoicePaid](user)
//	}
//
// The fake still builds, renders, and validates every message, and encodes
// each queued message, so a template, channel, or encoding error fails the
// test as it would in production.
package notificationtest

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.laravel.com/internal/fake"
	"go.laravel.com/mail"
	"go.laravel.com/notification"
)

// Fake implements [notification.Recorder] and records notifications for a
// single test. Assertions report failures on the test associated with the
// client passed to [New]. Fake is safe for concurrent use.
type Fake struct {
	t    testing.TB
	sent fake.List[notification.Sent]
}

// New installs a [Fake] on the application that client tests and returns it.
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a notification fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }) *Fake {
	f := &Fake{}
	f.t = fake.Install(client, "notificationtest.New", "keep the fake that call returned, and assert on it", func(app interface{ Notifier() *notification.Notifier }) bool {
		return app.Notifier().Fake(f)
	})

	return f
}

// Record stores the notification messages sent to a single notifiable.
func (f *Fake) Record(sent notification.Sent) {
	f.sent.Add(sent)
}

// Sent holds a notification of type T as delivered to one notifiable.
type Sent[T any] struct {
	// Notification is the notification value that was sent.
	Notification T
	// Notifiable is the recipient that received the notification.
	Notifiable any
	// Mail is the rendered email, or nil if the notification sent no email to
	// this recipient.
	Mail *mail.Email
	// Messages holds the messages produced for package channels, in order. Use
	// [Sent.Message] to extract one by type.
	Messages []any
	// Queued reports whether the notification was queued with
	// [notification.Notifier.Queue] instead of sent immediately.
	Queued bool

	sent notification.Sent
}

// To reports whether notifiable matches the recipient of s, comparing their
// addresses and routes on the channels the notification used.
func (s Sent[T]) To(notifiable any) bool {
	return s.sent.To(notifiable)
}

// Message returns the first package-channel message of type M in s, such as
// sent.Message[discord.Message](). It returns the zero value and false if s
// contains no message of type M.
func (s Sent[T]) Message[M any]() (M, bool) {
	for _, message := range s.Messages {
		if m, ok := message.(M); ok {
			return m, true
		}
	}
	var zero M

	return zero, false
}

// Mailable returns the mailable of type M sent on the mail channel, such as
// sent.Mailable[mail.Message](). It returns the zero value and false if no
// email was sent or its mailable is not of type M.
func (s Sent[T]) Mailable[M mail.Mailable]() (M, bool) {
	if s.Mail != nil {
		if m, ok := s.Mail.Mailable.(M); ok {
			return m, true
		}
	}
	var zero M

	return zero, false
}

// Sent returns all recorded notifications of type T, with one entry per
// recipient, in the order they were recorded.
func (f *Fake) Sent[T any]() []Sent[T] {
	var sent []Sent[T]
	for _, s := range f.sent.All() {
		if n, ok := s.Notification.(T); ok {
			sent = append(sent, Sent[T]{Notification: n, Notifiable: s.Notifiable, Mail: s.Mail, Messages: s.Messages, Queued: s.Queued, sent: s})
		}
	}

	return sent
}

// AssertSent fails the test unless a notification of type T was sent to at
// least one recipient. When match functions are provided, at least one sent
// notification of type T must satisfy every match function:
//
//	sent.AssertSent[notifications.InvoicePaid]()
//	sent.AssertSent(func(s notificationtest.Sent[notifications.InvoicePaid]) bool { return s.Queued })
func (f *Fake) AssertSent[T any](match ...func(sent Sent[T]) bool) {
	f.t.Helper()

	for _, sent := range f.Sent[T]() {
		if matches(sent, match) {
			return
		}
	}
	if len(match) > 0 {
		f.fail("no matching %s was sent", reflect.TypeFor[T]())
		return
	}
	f.fail("no %s was sent", reflect.TypeFor[T]())
}

// AssertSentTo fails the test unless a notification of type T was sent to
// notifiable. When match functions are provided, at least one matching
// delivery to notifiable must satisfy every match function. Recipients are
// compared by their addresses and channel routes, so a user value created in
// the test matches the copy loaded by a handler:
//
//	sent.AssertSentTo[notifications.InvoicePaid](customer)
//	sent.AssertSentTo(customer, func(s notificationtest.Sent[notifications.InvoicePaid]) bool {
//		return s.Mail.Subject == "Invoice #1 is paid"
//	})
func (f *Fake) AssertSentTo[T any](notifiable any, match ...func(sent Sent[T]) bool) {
	f.t.Helper()

	for _, sent := range f.Sent[T]() {
		if sent.To(notifiable) && matches(sent, match) {
			return
		}
	}
	if len(match) > 0 {
		f.fail("no matching %s was sent to the %T", reflect.TypeFor[T](), notifiable)
		return
	}
	f.fail("no %s was sent to the %T", reflect.TypeFor[T](), notifiable)
}

func matches[T any](sent Sent[T], match []func(Sent[T]) bool) bool {
	for _, m := range match {
		if !m(sent) {
			return false
		}
	}

	return true
}

// AssertNotSentTo fails the test if a notification of type T was sent to
// notifiable.
func (f *Fake) AssertNotSentTo[T any](notifiable any) {
	f.t.Helper()

	for _, sent := range f.Sent[T]() {
		if sent.To(notifiable) {
			f.fail("a %s was sent to the %T", reflect.TypeFor[T](), notifiable)

			return
		}
	}
}

// AssertSentTimes fails the test unless notifications of type T were sent to
// exactly count recipients.
func (f *Fake) AssertSentTimes[T any](count int) {
	f.t.Helper()

	if sent := len(f.Sent[T]()); sent != count {
		f.fail("want %s sent %d times, got %d", reflect.TypeFor[T](), count, sent)
	}
}

// AssertNotSent fails the test if any notification of type T was sent.
func (f *Fake) AssertNotSent[T any]() {
	f.t.Helper()

	f.AssertSentTimes[T](0)
}

// AssertNothingSent fails the test if any notification was sent.
func (f *Fake) AssertNothingSent() {
	f.t.Helper()

	if len(f.sent.All()) > 0 {
		f.fail("want no notifications sent")
	}
}

func (f *Fake) fail(format string, args ...any) {
	f.t.Helper()

	recorded := f.sent.All()
	lines := make([]string, len(recorded))
	for i, sent := range recorded {
		lines[i] = "\t" + sent.String()
	}
	if len(lines) == 0 {
		lines = []string{"\tnone"}
	}
	f.t.Errorf("%s\nrecorded notifications:\n%s", fmt.Sprintf(format, args...), strings.Join(lines, "\n"))
}
