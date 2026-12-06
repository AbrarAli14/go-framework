// Package mailtest replaces an application's mail transport with a [Fake] that
// records sent and queued emails instead of delivering them to a mail provider.
//
// Install a fake on a test client with [New] and assert on what was sent or
// queued:
//
//	func TestShippingEmailsTheCustomer(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		sent := mailtest.New(client)
//
//		client.Post("/orders/1/ship", nil).AssertRedirect("/orders/1")
//
//		sent.AssertSent(func(m mails.OrderShipped, email *mail.Email) bool {
//			return email.HasTo("taylor@laravel.com")
//		})
//	}
//
// The fake records rendered emails, so a view that fails to render still fails
// the send, and assertions can inspect the rendered HTML and plain-text bodies.
package mailtest

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.laravel.com/internal/fake"
	"go.laravel.com/mail"
)

// Fake is a mail transport that records each sent or queued email instead of
// delivering it. Assertions report failures on the test associated with the
// client passed to [New]. Fake is safe for concurrent use.
type Fake struct {
	t testing.TB

	emails fake.List[*mail.Email]
	queued fake.List[mail.QueuedEmail]
}

// New installs a [Fake] on the application that client tests and returns it.
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a mail fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }) *Fake {
	f := &Fake{}
	f.t = fake.Install(client, "mailtest.New", "keep the fake that call returned, and assert on it", func(app interface{ Mailer() *mail.Mailer }) bool {
		return app.Mailer().Fake(f)
	})

	return f
}

// Send records a sent email. It always returns a nil error.
func (f *Fake) Send(_ context.Context, email *mail.Email) error {
	f.emails.Add(email)

	return nil
}

// RecordQueued records an email that [mail.Mailer.Queue] would have queued.
// Inside a database transaction, the mailer calls RecordQueued only after the
// transaction commits. It always returns a nil error.
func (f *Fake) RecordQueued(_ context.Context, email mail.QueuedEmail) error {
	f.queued.Add(email)

	return nil
}

// Emails returns a copy of every sent email recorded by the fake, in the order
// they were sent.
func (f *Fake) Emails() []*mail.Email {
	return f.emails.All()
}

// QueuedEmails returns a copy of every queued email recorded by the fake, in
// the order they were queued.
func (f *Fake) QueuedEmails() []mail.QueuedEmail {
	return f.queued.All()
}

// AssertNothingSent fails the test if any email was sent or queued.
func (f *Fake) AssertNothingSent() {
	f.t.Helper()
	if emails := f.Emails(); len(emails) > 0 {
		f.t.Errorf("mailtest: expected no email, but %d were sent:\n%s", len(emails), describe(emails))
	}
	if queued := f.QueuedEmails(); len(queued) > 0 {
		f.t.Errorf("mailtest: expected no email, but %d were queued:\n%s", len(queued), describeQueued(queued))
	}
}

// Sent returns all sent mailables of type M along with their rendered emails,
// in the order they were sent.
func (f *Fake) Sent[M mail.Mailable]() []Email[M] {
	var sent []Email[M]
	for _, email := range f.Emails() {
		if mailable, ok := email.Mailable.(M); ok {
			sent = append(sent, Email[M]{Mailable: mailable, Email: email})
		}
	}

	return sent
}

// Email pairs a sent mailable of type M with the [mail.Email] rendered from it.
type Email[M mail.Mailable] struct {
	// Mailable is the original mailable value that produced Email.
	Mailable M
	*mail.Email
}

// AssertSent fails the test unless a mailable of type M was sent. When match
// functions are provided, at least one sent mailable of type M must satisfy
// every match function:
//
//	sent.AssertSent[mails.Welcome]()
//	sent.AssertSent(func(m mails.OrderShipped, email *mail.Email) bool {
//		return m.Order.ID == order.ID && email.HasTo("taylor@laravel.com")
//	})
func (f *Fake) AssertSent[M mail.Mailable](match ...func(M, *mail.Email) bool) {
	f.t.Helper()
	for _, sent := range f.Sent[M]() {
		if matches(sent.Mailable, sent.Email, match) {
			return
		}
	}

	what := "a"
	if len(match) > 0 {
		what = "a matching"
	}
	f.t.Errorf("mailtest: expected %s %s to be sent, but none was. Sent:\n%s", what, reflect.TypeFor[M](), describe(f.Emails()))
}

// AssertSentTimes fails the test unless mailables of type M were sent exactly
// count times.
func (f *Fake) AssertSentTimes[M mail.Mailable](count int) {
	f.t.Helper()
	if sent := len(f.Sent[M]()); sent != count {
		f.t.Errorf("mailtest: expected %s to be sent %d times, but it was sent %d times. Sent:\n%s", reflect.TypeFor[M](), count, sent, describe(f.Emails()))
	}
}

// AssertNotSent fails the test if any mailable of type M was sent or queued.
func (f *Fake) AssertNotSent[M mail.Mailable]() {
	f.t.Helper()
	if sent := len(f.Sent[M]()); sent > 0 {
		f.t.Errorf("mailtest: expected no %s to be sent, but %d were", reflect.TypeFor[M](), sent)
	}
	if queued := len(f.Queued[M]()); queued > 0 {
		f.t.Errorf("mailtest: expected no %s to be sent, but %d were queued", reflect.TypeFor[M](), queued)
	}
}

// Queued returns all queued mailables of type M along with their rendered
// emails and queue metadata, in the order they were queued.
func (f *Fake) Queued[M mail.Mailable]() []QueuedEmail[M] {
	var queued []QueuedEmail[M]
	for _, email := range f.QueuedEmails() {
		if mailable, ok := email.Mailable.(M); ok {
			queued = append(queued, QueuedEmail[M]{Mailable: mailable, QueuedEmail: email})
		}
	}

	return queued
}

// QueuedEmail pairs a queued mailable of type M with its rendered email and
// queue metadata.
type QueuedEmail[M mail.Mailable] struct {
	// Mailable is the original mailable value that produced QueuedEmail.
	Mailable M
	mail.QueuedEmail
}

// AssertQueued fails the test unless a mailable of type M was queued. When
// match functions are provided, at least one queued mailable of type M must
// satisfy every match function:
//
//	sent.AssertQueued(func(m mails.OrderShipped, email mail.QueuedEmail) bool {
//		return email.HasTo("taylor@laravel.com") && email.Queue == "mail"
//	})
func (f *Fake) AssertQueued[M mail.Mailable](match ...func(M, mail.QueuedEmail) bool) {
	f.t.Helper()
	for _, queued := range f.Queued[M]() {
		if matches(queued.Mailable, queued.QueuedEmail, match) {
			return
		}
	}

	what := "a"
	if len(match) > 0 {
		what = "a matching"
	}
	f.t.Errorf("mailtest: expected %s %s to be queued, but none was. Queued:\n%s", what, reflect.TypeFor[M](), describeQueued(f.QueuedEmails()))
}

// AssertQueuedTimes fails the test unless mailables of type M were queued
// exactly count times.
func (f *Fake) AssertQueuedTimes[M mail.Mailable](count int) {
	f.t.Helper()
	if queued := len(f.Queued[M]()); queued != count {
		f.t.Errorf("mailtest: expected %s to be queued %d times, but it was queued %d times. Queued:\n%s", reflect.TypeFor[M](), count, queued, describeQueued(f.QueuedEmails()))
	}
}

func matches[M, E any](mailable M, email E, match []func(M, E) bool) bool {
	for _, fn := range match {
		if !fn(mailable, email) {
			return false
		}
	}

	return true
}

func describe(emails []*mail.Email) string {
	if len(emails) == 0 {
		return "  (nothing)"
	}

	var lines []string
	for _, email := range emails {
		var to []string
		for _, address := range email.To {
			to = append(to, address.Email)
		}
		lines = append(lines, fmt.Sprintf("  %T to %s: %q", email.Mailable, strings.Join(to, ", "), email.Subject))
	}

	return strings.Join(lines, "\n")
}

func describeQueued(queued []mail.QueuedEmail) string {
	emails := make([]*mail.Email, len(queued))
	for i, email := range queued {
		emails[i] = email.Email
	}

	return describe(emails)
}
