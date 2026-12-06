package mail

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/httpclient"
)

// QueuedEmail pairs a rendered [*Email] with its target mailer and queue
// placement.
type QueuedEmail struct {
	*Email
	// Mailer names the configured mailer that delivers the email when a worker
	// runs the job.
	Mailer string
	// Connection names the queue connection. An empty string uses the default
	// queue connection.
	Connection string
	// Queue names the queue on that connection. An empty string uses the
	// connection's default queue.
	Queue string
	// Delay specifies how long the email waits before a worker can deliver it.
	Delay time.Duration
}

// QueueFunc pushes a queued email onto the queue. Pass one in [Options.Queue].
// The encoded slice holds the JSON-encoded [Email] stored with the job.
type QueueFunc func(ctx context.Context, email QueuedEmail, encoded []byte) error

// QueueRecorder is an optional interface implemented by fake transports that
// record queued emails instead of pushing them onto a queue. Inside a database
// transaction, [Mailer.Queue] records the email after the transaction commits.
type QueueRecorder interface {
	RecordQueued(ctx context.Context, email QueuedEmail) error
}

// OnConnection returns a copy of m whose [Mailer.Queue] pushes jobs to the
// queue connection named name instead of MAIL_QUEUE_CONNECTION.
func (m *Mailer) OnConnection(name string) *Mailer {
	c := m.clone()
	c.placement.connection = name

	return c
}

// OnQueue returns a copy of m whose [Mailer.Queue] pushes jobs to the queue
// named name instead of MAIL_QUEUE.
func (m *Mailer) OnQueue(name string) *Mailer {
	c := m.clone()
	c.placement.queue = name

	return c
}

// Delay returns a copy of m whose [Mailer.Queue] delays delivery by d. It has
// no effect on [Mailer.Send].
func (m *Mailer) Delay(d time.Duration) *Mailer {
	c := m.clone()
	c.placement.delay = d

	return c
}

// Queue renders mailable and pushes a delivery job onto the queue so a worker
// sends it through m's mailer:
//
//	err := mail.To(customer).Queue(r, mails.OrderShipped{Order: order})
//
// The queued job encrypts the rendered email with the application key. Workers
// retry up to three times (10 seconds, then 1 minute apart) and stop
// immediately on a permanent error whose Permanent() bool method returns true,
// such as a [*RejectedError] for a 4xx HTTP response.
//
// Queue returns an error if rendering fails, if the email has no recipients,
// if an attachment cannot be serialized (such as one from [AttachFS]), or if
// pushing the job fails. Queue panics if m is unbound and ctx does not carry
// an application scope.
func (m *Mailer) Queue(ctx context.Context, mailable Mailable) error {
	m = m.bind(ctx, "mail.Mailer.Queue")
	email, err := m.Render(ctx, mailable)
	if err != nil {
		return err
	}

	return m.QueueEmail(ctx, email)
}

// QueueEmail enqueues a previously rendered [*Email] for background delivery
// like [Mailer.Queue]. It returns an error if email has no recipients, cannot
// encode as JSON, or cannot be pushed to the queue. QueueEmail panics if m is
// unbound and ctx does not carry an application scope.
func (m *Mailer) QueueEmail(ctx context.Context, email *Email) error {
	m = m.bind(ctx, "mail.Mailer.QueueEmail")
	if email.recipients() == 0 {
		return errNoRecipients
	}
	encoded, err := json.Marshal(email)
	if err != nil {
		return fmt.Errorf("mail: the email can't be queued: %w", err)
	}
	queued := QueuedEmail{
		Email:      email,
		Mailer:     m.name,
		Connection: cmp.Or(m.placement.connection, m.app.config.Mail.QueueConnection),
		Queue:      cmp.Or(m.placement.queue, m.app.config.Mail.Queue),
		Delay:      m.placement.delay,
	}

	if recorder, ok := m.transport().(QueueRecorder); ok {
		return db.AfterCommit(ctx, func(ctx context.Context) error { return recorder.RecordQueued(ctx, queued) })
	}
	if m.app.queue == nil {
		return errors.New("mail: Queue needs Options.Queue, which laravel.New sets")
	}

	return m.app.queue(ctx, queued, encoded)
}

// RejectedError reports that an HTTP email provider refused an email with a
// non-2xx status.
type RejectedError struct {
	// Provider names the provider, such as Resend, for the span that
	// sent the email.
	Provider string
	// Status is the HTTP status code returned by the provider.
	Status int
	// Err describes the provider's rejection.
	Err error
}

// Error returns the rejection message.
func (e *RejectedError) Error() string {
	return e.Err.Error()
}

// TraceSummary describes the rejection by its provider and status, never
// the provider's message, which may repeat an address.
func (e *RejectedError) TraceSummary() (string, string) {
	return strconv.Itoa(e.Status), fmt.Sprintf("%s rejected the email with HTTP %d", cmp.Or(e.Provider, "the provider"), e.Status)
}

// Unwrap returns the underlying rejection error.
func (e *RejectedError) Unwrap() error {
	return e.Err
}

// Permanent reports whether retrying cannot succeed, which is true for 4xx
// responses other than 408, 409, and 429. Queued email jobs stop retrying when
// Permanent returns true.
func (e *RejectedError) Permanent() bool {
	return httpclient.PermanentStatus(e.Status)
}

type placement struct {
	connection, queue string
	delay             time.Duration
}
