package notification

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"go.laravel.com/mail"
)

// QueuedMessage carries a serialized package-channel notification and its
// queue placement.
type QueuedMessage struct {
	// Channel names the registered [Channel] that delivers the message.
	Channel string
	// Data holds the JSON-encoded route and message passed back to
	// [Notifier.Deliver].
	Data []byte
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

// QueueFunc pushes a package-channel delivery onto the queue. Pass one in
// [Options.Queue].
type QueueFunc func(ctx context.Context, message QueuedMessage) error

// OnConnection returns a copy of n whose [Notifier.Queue] pushes jobs to the
// queue connection named name.
func (n *Notifier) OnConnection(name string) *Notifier {
	c := *n
	c.placement.connection = name

	return &c
}

// OnQueue returns a copy of n whose [Notifier.Queue] pushes jobs to the queue
// named name.
func (n *Notifier) OnQueue(name string) *Notifier {
	c := *n
	c.placement.queue = name

	return &c
}

// Delay returns a copy of n whose [Notifier.Queue] delays delivery by d. It
// has no effect on [Notifier.Send].
func (n *Notifier) Delay(d time.Duration) *Notifier {
	c := *n
	c.placement.delay = d

	return &c
}

// Deliver decodes data and sends a queued package-channel notification through
// the registered [Channel] named channel. Queue workers call Deliver when
// processing jobs created by [Notifier.Queue].
//
// Deliver returns an error if no channel matches channel, if data cannot be
// decoded, or if the channel fails to deliver the message.
func (n *Notifier) Deliver(ctx context.Context, channel string, data []byte) error {
	c, ok := n.app.channels[channel]
	if !ok {
		return fmt.Errorf("notification: there's no channel named %q to send a queued message", channel)
	}

	return c.deliver(ctx, data)
}

func (n *Notifier) queueDelivery(ctx context.Context, d delivery) error {
	p := n.placement
	if email, ok := d.message.(*mail.Email); ok {
		return n.app.mailer.OnConnection(p.connection).OnQueue(p.queue).Delay(p.delay).QueueEmail(ctx, email)
	}
	if n.app.queue == nil {
		return errors.New("notification: Queue needs Options.Queue, which laravel.New sets")
	}

	return n.app.queue(ctx, QueuedMessage{
		Channel:    d.channel.name,
		Data:       d.queued,
		Connection: cmp.Or(p.connection, d.channel.connection),
		Queue:      cmp.Or(p.queue, d.channel.queue),
		Delay:      p.delay,
	})
}
