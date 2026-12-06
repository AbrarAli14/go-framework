// Package notification sends short updates to users, such as a paid invoice or
// a team invite, over email and package-registered channels like SMS or Slack.
//
// Define a notification by implementing [Notification] with a Messages method
// that builds the channel payloads for one recipient:
//
//	type InvoicePaid struct {
//		Invoice models.Invoice
//	}
//
//	func (n InvoicePaid) Messages(user *models.User) (notification.Messages, error) {
//		return notification.Messages{
//			Mail: mail.Message{Subject: fmt.Sprintf("Invoice #%d is paid", n.Invoice.ID)},
//		}, nil
//	}
//
// Deliver the notification immediately with [Send] or enqueue it with [Queue]:
//
//	err := notification.Send(r, notifications.InvoicePaid{Invoice: invoice}, customer)
//	err := notification.Queue(r, notifications.InvoicePaid{Invoice: invoice}, customer)
//
// Use [SendAll] or [QueueAll] for slices of value models when the notification
// takes a pointer recipient, and use [Routes] to send on-demand notifications
// without a model.
package notification

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/fake"
	"go.laravel.com/mail"
)

// Notification builds the channel messages that a recipient of type N
// receives, such as a *models.User. To notify different recipient types, define
// separate notification types or use a shared interface for N.
type Notification[N any] interface {
	// Messages returns the channel messages for notifiable. Laravel calls
	// Messages for every recipient before sending anything, so returning an
	// error stops the entire send before any message is delivered.
	Messages(notifiable N) (Messages, error)
}

// Messages holds the per-channel payloads for one recipient. Leaving a field
// empty skips that channel for the recipient.
type Messages struct {
	// Mail is the email delivered to the recipient's [mail.Recipient] address.
	// Do not set a recipient on the mailable itself.
	Mail mail.Mailable
	// Channels holds messages for package-registered channels such as SMS or
	// Discord. Laravel matches each value to the [Channel] registered for its
	// Go type.
	Channels []any
}

// Routes is an on-demand recipient that maps channel names to their route
// values, such as an operations mailbox:
//
//	notification.Routes{"mail": mail.Address{Email: "ops@example.com"}}
//
// Each entry's value must match the route type registered for that channel,
// such as a phone number string for SMS or a webhook URL for Discord. Passing
// the wrong type panics during send.
type Routes map[string]any

// Notifier delivers notifications across configured channels. The application
// builds a default notifier used by [Send] and [Queue], or you can construct
// one directly with [New].
//
// Builder methods such as [Notifier.OnConnection], [Notifier.OnQueue], and
// [Notifier.Delay] return a modified copy without changing the receiver, so a
// notifier can be shared safely across goroutines.
type Notifier struct {
	// app is nil in a notifier that [OnConnection], [OnQueue], or [Delay]
	// started, until a ctx gives it the application's.
	app       *app
	placement placement
}

// app is what every notifier of an application shares.
type app struct {
	mailer   *mail.Mailer
	channels map[string]Channel
	byType   map[reflect.Type]Channel
	recorder fake.Slot[Recorder]
	queue    QueueFunc
}

type placement struct {
	connection, queue string
	delay             time.Duration
}

// Options configures the [Notifier] returned by [New].
type Options struct {
	// Mailer renders and sends email notifications.
	Mailer *mail.Mailer
	// Channels lists additional delivery channels registered by packages.
	Channels []Channel
	// Queue enqueues package-channel deliveries for [Notifier.Queue]. Nil
	// causes Queue to return an error for package channels.
	Queue QueueFunc
}

// New constructs a [Notifier] with the built-in mail channel and any channels
// in options.Channels. It returns an error if a channel has an empty name or
// if two channels share a name or message type.
func New(options Options) (*Notifier, error) {
	n := &app{
		mailer:   options.Mailer,
		channels: map[string]Channel{},
		byType:   map[reflect.Type]Channel{},
		queue:    options.Queue,
	}
	n.channels[mailChannel] = n.newMailChannel()

	var errs []error
	for _, channel := range options.Channels {
		switch {
		case channel.name == "":
			errs = append(errs, errors.New("notification: a channel has no name: build channels with notification.NewChannel"))
		case n.channels[channel.name].name != "":
			errs = append(errs, fmt.Errorf("notification: two channels are named %q", channel.name))
		case n.byType[channel.message].name != "":
			errs = append(errs, fmt.Errorf("notification: the channels %q and %q both send %s", n.byType[channel.message].name, channel.name, channel.message))
		default:
			n.channels[channel.name] = channel
			n.byType[channel.message] = channel
		}
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &Notifier{app: n}, nil
}

// Fake installs r to record all subsequent notifications instead of delivering
// them through their channels. Messages are still built, rendered, and
// validated before recording. Fake returns false without making changes if a
// fake is already installed.
func (n *Notifier) Fake(r Recorder) bool {
	return n.app.recorder.Set(r)
}

// Send builds and delivers notification immediately to each recipient:
//
//	err := notifier.Send(ctx, notifications.InvoicePaid{Invoice: invoice}, customer)
//
// Send builds, renders, and validates all messages for all recipients before
// delivering any of them, so a build or template error sends nothing. Messages
// are then delivered in order, with each recipient's email sent first. If a
// provider fails, Send stops and returns that error while earlier deliveries
// remain sent.
//
// Send panics if n is unbound and ctx lacks an application scope, if a
// recipient cannot receive a channel included in [Messages], or if no channel
// is registered for a message type.
func (n *Notifier) Send[N any](ctx context.Context, notification Notification[N], notifiables ...N) error {
	n = n.bind(ctx, "notification.Notifier.Send")
	outgoing, err := prepareAll(ctx, n.app, notification, notifiables)
	if err != nil {
		return err
	}

	if recorder, ok := n.app.recorder.Get(); ok {
		for _, sent := range outgoing {
			recorder.Record(sent)
		}

		return nil
	}

	for _, sent := range outgoing {
		for _, delivery := range sent.deliveries {
			if err := delivery.channel.send(ctx, delivery.route, delivery.message); err != nil {
				return fmt.Errorf("notification: %T on %s: %w", notification, delivery.channel.name, err)
			}
		}
	}

	return nil
}

// Queue builds, renders, and validates all messages for all recipients, then
// pushes one delivery job per recipient and channel onto the queue:
//
//	err := notifier.OnQueue("notifications").Queue(ctx, notifications.InvoicePaid{Invoice: invoice}, customer)
//
// Emails are queued through [mail.Mailer.QueueEmail] on MAIL_QUEUE_CONNECTION
// and MAIL_QUEUE unless overridden with [Notifier.OnConnection] or
// [Notifier.OnQueue]. Package-channel payloads are encoded as JSON, encrypted
// with the application key, and sent to the connection and queue configured on
// the [Channel] or the default queue unless overridden. Each job retries up to
// three times and stops retrying immediately if the channel returns an error
// whose Permanent() bool method returns true.
//
// If pushing a job fails, Queue returns that error while earlier jobs remain
// queued. Queue panics under the same conditions as [Notifier.Send].
func (n *Notifier) Queue[N any](ctx context.Context, notification Notification[N], notifiables ...N) error {
	n = n.bind(ctx, "notification.Notifier.Queue")
	outgoing, err := prepareAll(ctx, n.app, notification, notifiables)
	if err != nil {
		return err
	}
	// Every message is encoded before any is queued or recorded, so a
	// message that can't be queued fails with a fake as it does without one.
	for _, sent := range outgoing {
		for i := range sent.deliveries {
			if err := sent.deliveries[i].encode(); err != nil {
				return fmt.Errorf("notification: %T on %s: %w", notification, sent.deliveries[i].channel.name, err)
			}
		}
	}

	if recorder, ok := n.app.recorder.Get(); ok {
		return db.AfterCommit(ctx, func(context.Context) error {
			for _, sent := range outgoing {
				sent.Queued = true
				recorder.Record(sent)
			}

			return nil
		})
	}

	for _, sent := range outgoing {
		for _, delivery := range sent.deliveries {
			if err := n.queueDelivery(ctx, delivery); err != nil {
				return fmt.Errorf("notification: %T on %s: %w", notification, delivery.channel.name, err)
			}
		}
	}

	return nil
}

// SendAll delivers notification immediately to each element of notifiables when
// the notification takes pointer recipients, such as a slice of models
// returned by a database query.
func (n *Notifier) SendAll[N any](ctx context.Context, notification Notification[*N], notifiables []N) error {
	return n.Send(ctx, notification, pointers(notifiables)...)
}

// QueueAll enqueues notification for each element of notifiables when the
// notification takes pointer recipients, such as a slice of models returned by
// a database query.
func (n *Notifier) QueueAll[N any](ctx context.Context, notification Notification[*N], notifiables []N) error {
	return n.Queue(ctx, notification, pointers(notifiables)...)
}

func pointers[N any](items []N) []*N {
	ptrs := make([]*N, len(items))
	for i := range items {
		ptrs[i] = &items[i]
	}

	return ptrs
}

func prepareAll[N any](ctx context.Context, n *app, notification Notification[N], notifiables []N) ([]Sent, error) {
	var outgoing []Sent
	for _, notifiable := range notifiables {
		messages, err := notification.Messages(notifiable)
		if err != nil {
			return nil, fmt.Errorf("notification: %T for %T: %w", notification, notifiable, err)
		}

		sent, err := n.prepare(ctx, notification, notifiable, messages)
		if err != nil {
			return nil, fmt.Errorf("notification: %T for %T: %w", notification, notifiable, err)
		}
		if len(sent.deliveries) > 0 {
			outgoing = append(outgoing, sent)
		}
	}

	return outgoing, nil
}

// prepare builds and checks the messages one notifiable receives, and
// pairs each with the notifiable's route on its channel. Channels without
// a route for the notifiable are left out.
func (n *app) prepare(ctx context.Context, notification, notifiable any, messages Messages) (Sent, error) {
	sent := Sent{Notification: notification, Notifiable: notifiable}

	if messages.Mail != nil {
		channel := n.channels[mailChannel]
		if route := channel.routeOf(notifiable); route != nil {
			email, err := n.render(ctx, messages.Mail, route.(mail.Address))
			if err != nil {
				return Sent{}, err
			}
			sent.Mail = email
			sent.deliveries = append(sent.deliveries, delivery{channel: channel, route: route, message: email})
		}
	}

	for _, message := range messages.Channels {
		channel, ok := n.byType[reflect.TypeOf(message)]
		if !ok {
			panic(fmt.Sprintf("notification: no channel sends %T: register the channel's package, or add the channel to Options.NotificationChannels", message))
		}
		route := channel.routeOf(notifiable)
		if route == nil {
			continue
		}
		if v, ok := message.(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				return Sent{}, fmt.Errorf("the %s message: %w", channel.name, err)
			}
		}
		sent.Messages = append(sent.Messages, message)
		sent.deliveries = append(sent.deliveries, delivery{channel: channel, route: route, message: message})
	}

	return sent, nil
}

// A delivery is one built message on its way to one notifiable's route on
// one channel.
type delivery struct {
	channel Channel
	route   any
	message any
	// queued is the encoded route and message of a queued package-channel
	// delivery.
	queued []byte
}

// encode sets d.queued for a package-channel message, and checks that an
// email encodes, as [mail.Mailer.QueueEmail] encodes it again to queue it.
func (d *delivery) encode() error {
	if email, ok := d.message.(*mail.Email); ok {
		if _, err := json.Marshal(email); err != nil {
			return fmt.Errorf("mail: the email can't be queued: %w", err)
		}

		return nil
	}
	queued, err := d.channel.encode(d.route, d.message)
	if err != nil {
		return fmt.Errorf("the %s message can't be queued: %w", d.channel.name, err)
	}
	d.queued = queued

	return nil
}
