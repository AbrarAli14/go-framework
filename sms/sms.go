// Package sms sends text messages through [Telnyx] or writes them to the
// application log during local development.
//
// Start with [To] or [Use], then call [Texter.Send] to deliver immediately or
// [Texter.Queue] to send from a queue worker:
//
//	err := sms.To("+15555550123").Send(r, "Your sign-in code is 913642")
//	err := sms.To("+15555550123").Delay(5*time.Minute).Queue(ctx, "Your order shipped.")
//	err := sms.Use("alerts").To("+15555550123").Send(ctx, "The deploy finished.")
//
// Every send validates the message before invoking a [Sender], so an invalid
// phone number, an empty body, or a sender ID with control characters returns
// an error immediately. Laravel does not count characters or split long
// messages. The SMS_SENDER environment variable chooses the default sender and
// is checked at startup, while a missing Telnyx API key fails when a message
// is sent.
package sms

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
)

// Sender delivers validated SMS messages to a provider such as [Telnyx], logs
// them with [LogSender], or records them in tests.
type Sender interface {
	// Send delivers message and returns once the provider accepts it.
	Send(ctx context.Context, message Message) error
}

// QueueRecorder is an optional interface implemented by fake senders that
// record queued messages instead of pushing them onto a queue. Inside a
// database transaction, [Texter.Queue] records the message after the
// transaction commits.
type QueueRecorder interface {
	RecordQueued(ctx context.Context, message QueuedMessage) error
}

// QueuedMessage pairs a validated [Message] with the sender and queue
// placement used when a worker delivers it.
type QueuedMessage struct {
	Message
	// Sender names the configured sender that delivers the message when a
	// worker runs the job.
	Sender string
	// Connection names the queue connection. An empty string uses the default
	// queue connection.
	Connection string
	// Queue names the queue on that connection. An empty string uses the
	// connection's default queue.
	Queue string
	// Delay specifies how long the message waits before a worker can deliver
	// it.
	Delay time.Duration
}

// QueueFunc pushes a queued SMS onto the queue. Pass one in [Options.Queue].
// The encoded slice holds the JSON-encoded [Message] stored with the job.
type QueueFunc func(ctx context.Context, message QueuedMessage, encoded []byte) error

// Options configures the [Texter] returned by [New].
type Options struct {
	// Config supplies the SMS settings. [New] registers a "log" sender, a
	// "telnyx" sender, and one [Telnyx] sender for each entry in
	// Config.Senders.
	Config config.SMS
	// Queue enqueues messages from [Texter.Queue]. Nil causes Queue to return
	// an error.
	Queue QueueFunc
	// Logger receives output from [LogSender] and a debug log entry for each
	// sent message. Nil uses [slog.Default].
	Logger *slog.Logger
}

// Texter builds and delivers SMS messages. Start one with [To] or [Use].
//
// Builder methods such as [Texter.To], [Texter.Use], [Texter.From],
// [Texter.OnConnection], [Texter.OnQueue], and [Texter.Delay] return a
// modified copy without mutating the receiver, so a texter can be shared
// safely across goroutines.
type Texter struct {
	// app is nil in a texter that [To] or [Use] started, until a ctx
	// gives it the application's.
	app *app
	// name is the sender to send through, or "" for the default.
	name string

	to, from  string
	placement placement
}

type placement struct {
	connection, queue string
	delay             time.Duration
}

// app is what every texter of an application shares.
type app struct {
	config  config.SMS
	senders map[string]Sender
	fake    fake.Slot[Sender]
	queue   QueueFunc
	logger  *slog.Logger
}

// New constructs a [Texter] configured with options. It returns an error if
// options.Config.Sender names a sender that is not registered.
func New(options Options) (*Texter, error) {
	cfg := options.Config
	logger := cmp.Or(options.Logger, slog.Default())
	senders := map[string]Sender{
		"log":    LogSender{Logger: logger},
		"telnyx": Telnyx{Settings: cfg.Telnyx},
	}
	for name, settings := range cfg.Senders {
		senders[name] = Telnyx{Settings: settings}
	}
	t := &Texter{
		app:  &app{config: cfg, senders: senders, queue: options.Queue, logger: logger},
		name: cmp.Or(cfg.Sender, "log"),
	}
	if _, ok := senders[t.name]; !ok {
		return nil, fmt.Errorf("laravel: SMS_SENDER is set to %q, which isn't a sender: use one of %s", t.name, names(senders))
	}

	return t, nil
}

func names(senders map[string]Sender) string {
	return strings.Join(slices.Sorted(maps.Keys(senders)), ", ")
}

// To returns an unbound [Texter] addressed to number using the application's
// default sender:
//
//	err := sms.To(customer.Phone).Send(r, fmt.Sprintf("Order #%d has shipped.", order.ID))
func To(number string) *Texter {
	return new(Texter).To(number)
}

// Use returns an unbound [Texter] that delivers through the configured sender
// named name instead of the default sender:
//
//	err := sms.Use("alerts").To("+15555550123").Send(ctx, "The deploy finished.")
func Use(name string) *Texter {
	return new(Texter).Use(name)
}

// To returns a copy of t addressed to number. Spaces, hyphens, dots, and
// parentheses are stripped before validation, so "+1 (555) 555-0123" is
// normalized to "+15555550123".
func (t *Texter) To(number string) *Texter {
	c := *t
	c.to = number

	return &c
}

// Use returns a copy of t that delivers through the sender named name. Calling
// [Texter.Send] or [Texter.Queue] panics if the application has no sender with
// that name.
func (t *Texter) Use(name string) *Texter {
	c := *t
	c.name = name

	return &c
}

// From returns a copy of t that sends from the given number, short code, or
// alphanumeric sender ID, overriding the sender's setting and SMS_FROM.
func (t *Texter) From(from string) *Texter {
	c := *t
	c.from = from

	return &c
}

// OnConnection returns a copy of t whose [Texter.Queue] pushes to the queue
// connection named name instead of SMS_QUEUE_CONNECTION.
func (t *Texter) OnConnection(name string) *Texter {
	c := *t
	c.placement.connection = name

	return &c
}

// OnQueue returns a copy of t whose [Texter.Queue] pushes to the queue named
// name instead of SMS_QUEUE.
func (t *Texter) OnQueue(name string) *Texter {
	c := *t
	c.placement.queue = name

	return &c
}

// Delay returns a copy of t whose [Texter.Queue] delays delivery by d. It has
// no effect on [Texter.Send].
func (t *Texter) Delay(d time.Duration) *Texter {
	c := *t
	c.placement.delay = d

	return &c
}

// bind returns t with the senders of the application that ctx carries,
// when t has none yet. function names the exported function that needed
// them, for the panic when ctx carries no application.
func (t *Texter) bind(ctx context.Context, function string) *Texter {
	if t.app != nil {
		return t
	}
	application := scope.Get[interface{ SMS() *Texter }](ctx, function).SMS()
	c := *t
	c.app = application.app
	if c.name == "" {
		c.name = application.name
	}

	return &c
}

// Fake replaces all configured senders with sender for subsequent sends after
// validation passes. It returns false without making changes if a fake is
// already installed.
func (t *Texter) Fake(sender Sender) bool {
	return t.app.fake.Set(sender)
}

// sender returns the sender that t sends through, or the fake when there is
// one. It panics when there's no sender with t's name.
func (t *Texter) sender() Sender {
	sender, ok := t.app.senders[t.name]
	if !ok {
		panic(fmt.Sprintf("sms: there's no sender named %q: use one of %s", t.name, names(t.app.senders)))
	}
	if fake, faked := t.app.fake.Get(); faked {
		return fake
	}

	return sender
}

// Send validates the message and delivers it immediately, returning once the
// provider accepts it:
//
//	err := sms.To("+15555550123").Send(r, "Your sign-in code is 913642")
//
// Send does not wait for an open database transaction to commit. It returns an
// error if the phone number or body is invalid, or if the provider rejects the
// message. Send panics if ctx does not carry an application scope or if the
// selected sender name is not registered.
func (t *Texter) Send(ctx context.Context, text string) error {
	return t.bind(ctx, "sms.Texter.Send").send(ctx, "", text)
}

// send checks the text and sends it now, with id as its idempotency key,
// or a new one when id is empty.
func (t *Texter) send(ctx context.Context, id, text string) error {
	sender := t.sender()
	message, err := t.message(id, text)
	if err != nil {
		return err
	}

	return t.deliver(ctx, t.name, sender, message)
}

// Queue validates the message and pushes a delivery job onto the queue so a
// worker sends it and retries transient provider failures:
//
//	err := sms.To("+15555550123").OnQueue("sms").Delay(5*time.Minute).Queue(r, "Your order shipped.")
//
// The queued job encrypts the message payload with the application key so
// sensitive content such as sign-in codes stays protected, and waits for any
// active database transaction to commit. Workers retry up to three times using
// the same idempotency key so retries do not deliver duplicates, and stop
// immediately on a permanent [*RejectedError].
//
// Queue returns an error if the phone number or body is invalid, if queueing
// is not configured, or if pushing the job fails. Queue panics if ctx does not
// carry an application scope or if the selected sender name is not registered.
func (t *Texter) Queue(ctx context.Context, text string) error {
	t = t.bind(ctx, "sms.Texter.Queue")
	sender := t.sender()
	message, err := t.message("", text)
	if err != nil {
		return err
	}
	queued := QueuedMessage{
		Message:    message,
		Sender:     t.name,
		Connection: cmp.Or(t.placement.connection, t.app.config.QueueConnection),
		Queue:      cmp.Or(t.placement.queue, t.app.config.Queue),
		Delay:      t.placement.delay,
	}

	if recorder, ok := sender.(QueueRecorder); ok {
		return db.AfterCommit(ctx, func(ctx context.Context) error { return recorder.RecordQueued(ctx, queued) })
	}
	if t.app.queue == nil {
		return errors.New("sms: Queue needs Options.Queue, which laravel.New sets")
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("sms: the message can't be queued: %w", err)
	}

	return t.app.queue(ctx, queued, encoded)
}

// Deliver decodes a queued [Message] payload and sends it through the
// configured sender named sender. Queue workers call Deliver when processing
// jobs created by [Texter.Queue].
//
// Deliver returns an error if encoded is invalid JSON, if no sender has that
// name, or if the sender fails to deliver the message.
func (t *Texter) Deliver(ctx context.Context, sender string, encoded []byte) error {
	var message Message
	if err := json.Unmarshal(encoded, &message); err != nil {
		return fmt.Errorf("sms: the queued message doesn't decode: %w", err)
	}
	s, ok := t.app.senders[sender]
	if !ok {
		return fmt.Errorf("sms: there's no sender named %q to send a queued message: use one of %s", sender, names(t.app.senders))
	}
	if fake, faked := t.app.fake.Get(); faked {
		s = fake
	}

	return t.deliver(ctx, sender, s, message)
}

// message checks the text for t's number, from the message's own sender
// ID, else the sender's, else SMS_FROM. An empty id means a new one.
func (t *Texter) message(id, text string) (Message, error) {
	senderFrom := t.app.config.Senders[t.name].From
	if t.name == "telnyx" {
		senderFrom = cmp.Or(senderFrom, t.app.config.Telnyx.From)
	}
	from := cmp.Or(t.from, senderFrom, t.app.config.From)
	if id == "" {
		id = uuid.NewV7().String()
	}

	return check(Message{ID: id, From: from, To: t.to, Text: text})
}

func (t *Texter) deliver(ctx context.Context, name string, sender Sender, message Message) error {
	ctx, span := startSend(ctx, name, sender, message)
	err := sender.Send(ctx, message)
	if err == nil {
		t.app.logger.DebugContext(ctx, "SMS sent", "sender", name, "id", message.ID)
	}
	if span != nil {
		telemetry.End(span, err)
	}

	return err
}
