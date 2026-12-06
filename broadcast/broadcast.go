// Package broadcast sends application events to browsers over WebSockets so
// pages update when an order ships or a teammate joins a room.
//
// An event broadcasts when it implements [Event] by defining a BroadcastOn
// method that returns its channels. Its JSON encoding is the payload that
// subscribers receive:
//
//	type OrderShipped struct {
//		OrderID        int64  `json:"order_id"`
//		TrackingNumber string `json:"tracking_number"`
//		InternalNote   string `json:"-"`
//	}
//
//	func (e OrderShipped) BroadcastOn() []broadcast.Channel {
//		return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID))}
//	}
//
// Dispatching the event with event.Dispatch broadcasts it through the
// application's [Broadcaster], which publishes through a [Reverb] server:
//
//	err := event.Dispatch(r, OrderShipped{OrderID: 42, TrackingNumber: "TRACK-123"})
//
// Use [Send] to broadcast a message that is not an event. By default,
// broadcasts run through the application's queue so a job publishes them and
// retries if the server is unavailable. An event whose BroadcastNow method
// returns true, or a call to [SendNow], publishes before returning and reports
// any server error directly. Use [ToOthers] to exclude the browser tab that
// sent the current request. Channel authorization for private and presence
// channels is configured through the routing package's Channels method.
package broadcast

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"go.laravel.com/db"
	"go.laravel.com/internal/fake"
)

// Channel identifies a WebSocket channel to broadcast on. Construct one with
// [Public], [Private], or [Presence] using the base name without the private-
// or presence- prefix, such as "orders.42".
//
// Channel names may contain ASCII letters, digits, and _ - = @ , . ;, and the
// full name including any prefix may be at most 200 bytes. Broadcasting to an
// invalid channel returns an error.
type Channel struct {
	kind Kind
	name string
}

// Kind identifies who may subscribe to a [Channel].
type Kind int

const (
	// PublicChannel allows anyone to subscribe.
	PublicChannel Kind = iota
	// PrivateChannel allows only subscribers authorized by the application.
	PrivateChannel
	// PresenceChannel authorizes subscribers like [PrivateChannel] and shares
	// the list of active subscribers with each member.
	PresenceChannel
)

// Public returns a public [Channel] that anyone may subscribe to.
func Public(name string) Channel {
	return Channel{PublicChannel, name}
}

// Private returns a private [Channel] whose subscribers the application
// authorizes. Pass the base name without the "private-" prefix, such as
// "orders.42".
func Private(name string) Channel {
	return Channel{PrivateChannel, name}
}

// Presence returns a presence [Channel] that authorizes subscribers and shares
// active member information with them. Pass the base name without the
// "presence-" prefix, such as "teams.7".
func Presence(name string) Channel {
	return Channel{PresenceChannel, name}
}

// Kind returns the channel's visibility [Kind].
func (c Channel) Kind() Kind {
	return c.kind
}

// Name returns the channel's base name without its "private-" or "presence-"
// prefix.
func (c Channel) Name() string {
	return c.name
}

// String returns the full channel name that subscribers use, including its
// "private-" or "presence-" prefix when present, such as "private-orders.42".
func (c Channel) String() string {
	switch c.kind {
	case PrivateChannel:
		return "private-" + c.name
	case PresenceChannel:
		return "presence-" + c.name
	}

	return c.name
}

// MarshalText returns the full channel name with its prefix, matching
// [Channel.String], so a channel encodes as a JSON string.
func (c Channel) MarshalText() ([]byte, error) {
	return []byte(c.String()), nil
}

// UnmarshalText parses a channel from its full name, including any "private-"
// or "presence-" prefix. It returns an error if [Channel.Validate] rejects the
// parsed channel.
func (c *Channel) UnmarshalText(text []byte) error {
	name := string(text)
	if private, ok := strings.CutPrefix(name, "private-"); ok {
		*c = Private(private)
	} else if presence, ok := strings.CutPrefix(name, "presence-"); ok {
		*c = Presence(presence)
	} else {
		*c = Public(name)
	}

	return c.Validate()
}

// Validate returns an error if the channel name is empty, exceeds 200 bytes
// with its prefix, or contains characters other than ASCII letters, digits,
// and _ - = @ , . ;.
func (c Channel) Validate() error {
	valid := c.name != "" && len(c.String()) <= 200 && !strings.ContainsFunc(c.name, func(r rune) bool {
		return !isAlphanumeric(r) && !strings.ContainsRune("_-=@,.;", r)
	})
	if !valid {
		return fmt.Errorf("broadcast: the channel %q must contain ASCII letters, digits, or _ - = @ , . ;, up to 200 bytes with its prefix", c.String())
	}

	return nil
}

func isAlphanumeric(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9'
}

// Event is an event that can be broadcast over WebSockets. BroadcastOn returns
// the channels to publish on; returning an empty slice skips the broadcast.
//
// By default, the event's JSON encoding is its payload, so struct json tags
// rename or omit fields. An event may also define any of these optional
// methods:
//
//	BroadcastAs() string                        // event name subscribers listen for instead of the type name
//	BroadcastWith() any                         // custom payload instead of the event itself
//	BroadcastWhen() bool                        // returns false to skip the broadcast
//	BroadcastVia() string                       // connection name instead of the default
//	BroadcastNow() bool                         // returns true to publish immediately without the queue
//	BroadcastQueue() (connection, queue string) // queue connection and queue name, or "" for defaults
//	BroadcastProps() any                        // updated values for Inertia live props, keyed by prop path
//
// The payload must encode as a JSON object. Every subscriber on the channel
// receives the payload, so include only data that all subscribers may see.
// Values returned by BroadcastProps are merged into the payload under the
// "__inertia" key as {"__inertia":{"props":{...}}}. Returning a payload that
// already contains an "__inertia" key causes broadcasting to return an error,
// while an empty props object adds nothing.
type Event interface {
	BroadcastOn() []Channel
}

// Message is a prepared broadcast ready for a [Connection] to publish. It
// encodes as JSON without its Event field so a connection or queue job can
// store and publish it later.
type Message struct {
	// Event is the original event, or nil for messages sent with
	// [Broadcaster.Send] or decoded from JSON.
	Event any `json:"-"`
	// Name is the event name that subscribers listen for.
	Name string `json:"name"`
	// Channels lists the channels to publish on.
	Channels []Channel `json:"channels"`
	// Data holds the encoded JSON object payload.
	Data jsontext.Value `json:"data"`
	// Socket is the socket ID to exclude from delivery, such as "123.456", or
	// empty to deliver to all subscribers.
	Socket string `json:"socket,omitzero"`
	// Connection names the broadcasting connection that publishes the message.
	Connection string `json:"connection"`
}

// Payload decodes and returns the message's JSON payload as a map. It returns
// nil if Data cannot be unmarshaled into a map.
func (m Message) Payload() map[string]any {
	var payload map[string]any
	_ = json.Unmarshal(m.Data, &payload)

	return payload
}

// JSON decodes the message's JSON payload into a value of type T:
//
//	payload, err := message.JSON[OrderShipped]()
func (m Message) JSON[T any]() (T, error) {
	var value T
	err := json.Unmarshal(m.Data, &value)

	return value, err
}

// QueuedMessage pairs a [Message] with the queue connection and queue name
// that should deliver it.
type QueuedMessage struct {
	Message
	// QueueConnection names the queue connection. An empty string uses the
	// default queue connection.
	QueueConnection string
	// Queue names the queue on that connection. An empty string uses the
	// connection's default queue.
	Queue string
}

// QueueFunc pushes a job onto the queue to publish a message with
// [Broadcaster.Publish]. Pass one in [Options.Enqueue].
type QueueFunc func(ctx context.Context, message QueuedMessage) error

// QueueRecorder is an optional interface implemented by fake connections that
// record queued messages instead of pushing them to a queue, such as the fake
// in package broadcasttest. Inside a database transaction, the broadcaster
// records the message after the transaction commits.
type QueueRecorder interface {
	RecordQueued(ctx context.Context, message QueuedMessage) error
}

// Connection publishes broadcast messages to a backend such as [Reverb],
// [Log], [Discard], or a test fake.
type Connection interface {
	Publish(ctx context.Context, message Message) error
}

// Broadcaster publishes events and messages through configured connections.
// The laravel package constructs the application's broadcaster from
// config.Broadcasting.
//
// Builder methods such as [Broadcaster.Via], [Broadcaster.OnConnection], and
// [Broadcaster.OnQueue] return a modified copy without changing the receiver,
// so a broadcaster can be shared safely across goroutines.
type Broadcaster struct {
	// app is nil in a broadcaster that [Via], [OnConnection], or [OnQueue]
	// started, until a ctx gives it the application's.
	app *app
	// via, queueConnection, and queue are this broadcaster's choices. Empty
	// means the application's.
	via, queueConnection, queue string
}

// app is what every broadcaster of an application shares, such as the fake
// that a test installs.
type app struct {
	options Options
	fake    fake.Slot[Connection]
}

// Options configures the [Broadcaster] returned by [New].
type Options struct {
	// Default names the connection used when neither an event's BroadcastVia
	// method nor [Broadcaster.Via] selects one.
	Default string
	// Connections maps connection names to their [Connection] implementations.
	Connections map[string]Connection
	// Enqueue pushes queued broadcasts onto the queue. Nil publishes every
	// broadcast immediately.
	Enqueue QueueFunc
	// QueueConnection names the default queue connection for queued broadcasts
	// (BROADCAST_QUEUE_CONNECTION). An empty string uses the queue's default.
	QueueConnection string
	// Queue names the default queue for queued broadcasts (BROADCAST_QUEUE).
	// An empty string uses the queue connection's default.
	Queue string
}

// New returns a [Broadcaster] configured with options.
func New(options Options) *Broadcaster {
	return &Broadcaster{app: &app{options: options}}
}

// Fake replaces the active connection with conn for all subsequent broadcasts.
// If conn implements [QueueRecorder], queued broadcasts are recorded instead
// of enqueued. Channel subscription authorization still uses the configured
// connection's credentials.
//
// Fake returns false without making changes if a fake is already installed.
func (b *Broadcaster) Fake(conn Connection) bool {
	return b.app.fake.Set(conn)
}

// Via returns a copy of b that publishes through the connection named name,
// overriding the default connection unless an event defines BroadcastVia.
func (b *Broadcaster) Via(name string) *Broadcaster {
	other := *b
	other.via = name

	return &other
}

// OnConnection returns a copy of b that queues broadcasts on the queue
// connection named name, unless an event's BroadcastQueue specifies another.
func (b *Broadcaster) OnConnection(name string) *Broadcaster {
	other := *b
	other.queueConnection = name

	return &other
}

// OnQueue returns a copy of b that queues broadcasts on the queue named name,
// unless an event's BroadcastQueue specifies another.
func (b *Broadcaster) OnQueue(name string) *Broadcaster {
	other := *b
	other.queue = name

	return &other
}

// bind returns b with the application that ctx carries, when b has none.
// function names the exported function that needed it, for the panic.
func (b *Broadcaster) bind(ctx context.Context, function string) *Broadcaster {
	if b.app != nil {
		return b
	}
	bound := *b
	bound.app = from(ctx, function).app

	return &bound
}

func (b *Broadcaster) connectionName() string {
	return cmp.Or(b.via, b.app.options.Default)
}

func (b *Broadcaster) queued(message Message) QueuedMessage {
	return QueuedMessage{
		Message:         message,
		QueueConnection: cmp.Or(b.queueConnection, b.app.options.QueueConnection),
		Queue:           cmp.Or(b.queue, b.app.options.Queue),
	}
}

// Event queues event for broadcasting, or publishes it immediately when its
// BroadcastNow method returns true. It does nothing when BroadcastWhen returns
// false or BroadcastOn returns no channels.
//
// Event returns an error if any channel, the event name, the payload, the
// excluded socket ID, or the connection name is invalid, or if queueing or
// publishing fails. If b was created with [Via], [OnConnection], or [OnQueue],
// Event panics when ctx does not carry an application scope.
func (b *Broadcaster) Event(ctx context.Context, event Event) error {
	b = b.bind(ctx, "broadcast.Broadcaster.Event")
	if conditional, ok := event.(interface{ BroadcastWhen() bool }); ok && !conditional.BroadcastWhen() {
		return nil
	}
	channels := event.BroadcastOn()
	if len(channels) == 0 {
		return nil
	}

	message := Message{Event: event, Name: EventName(event), Channels: channels, Connection: b.connectionName()}
	if via, ok := event.(interface{ BroadcastVia() string }); ok {
		message.Connection = via.BroadcastVia()
	}
	var payload any = event
	if shaped, ok := event.(interface{ BroadcastWith() any }); ok {
		payload = shaped.BroadcastWith()
	}
	var props any
	if live, ok := event.(interface{ BroadcastProps() any }); ok {
		props = live.BroadcastProps()
	}
	message, err := b.prepare(ctx, message, payload, props)
	if err != nil {
		return err
	}
	if immediate, ok := event.(interface{ BroadcastNow() bool }); ok && immediate.BroadcastNow() {
		return b.Publish(ctx, message)
	}
	queued := b.queued(message)
	if placed, ok := event.(interface{ BroadcastQueue() (string, string) }); ok {
		connection, queue := placed.BroadcastQueue()
		queued.QueueConnection = cmp.Or(connection, queued.QueueConnection)
		queued.Queue = cmp.Or(queue, queued.Queue)
	}

	return b.enqueue(ctx, queued)
}

// Send queues a standalone message on channel without defining an [Event] type.
// Subscribers listen for name and receive payload, which must encode as a JSON
// object:
//
//	err := broadcaster.Send(ctx, broadcast.Private("exports.42"), "export.progress", map[string]any{"percent": 75})
//
// Send returns an error if the channel, name, payload, excluded socket ID, or
// connection is invalid, or if queueing fails. If b was created with [Via],
// [OnConnection], or [OnQueue], Send panics when ctx does not carry an
// application scope.
func (b *Broadcaster) Send(ctx context.Context, channel Channel, name string, payload any) error {
	b = b.bind(ctx, "broadcast.Broadcaster.Send")
	message, err := b.prepare(ctx, Message{Name: name, Channels: []Channel{channel}, Connection: b.connectionName()}, payload, nil)
	if err != nil {
		return err
	}

	return b.enqueue(ctx, b.queued(message))
}

// SendNow publishes a standalone message on channel immediately without using
// the queue, returning any validation or connection error directly.
//
// If b was created with [Via], [OnConnection], or [OnQueue], SendNow panics
// when ctx does not carry an application scope.
func (b *Broadcaster) SendNow(ctx context.Context, channel Channel, name string, payload any) error {
	b = b.bind(ctx, "broadcast.Broadcaster.SendNow")
	message, err := b.prepare(ctx, Message{Name: name, Channels: []Channel{channel}, Connection: b.connectionName()}, payload, nil)
	if err != nil {
		return err
	}

	return b.Publish(ctx, message)
}

// Publish sends a prepared [Message] immediately through the connection named
// by message.Connection. Queued broadcast jobs call Publish to deliver
// messages prepared by [Broadcaster.Event] or [Broadcaster.Send].
//
// Publish returns an error if the connection does not exist or refuses the
// message. If b was created with [Via], [OnConnection], or [OnQueue], Publish
// panics when ctx does not carry an application scope.
func (b *Broadcaster) Publish(ctx context.Context, message Message) error {
	b = b.bind(ctx, "broadcast.Broadcaster.Publish")
	conn, err := b.connection(message.Connection)
	if err != nil {
		return err
	}
	if fake, ok := b.app.fake.Get(); ok {
		conn = fake
	}

	return conn.Publish(ctx, message)
}

func (b *Broadcaster) enqueue(ctx context.Context, queued QueuedMessage) error {
	if b.app.options.Enqueue == nil {
		return b.Publish(ctx, queued.Message)
	}
	fake, _ := b.app.fake.Get()
	if recorder, ok := fake.(QueueRecorder); ok {
		return db.AfterCommit(ctx, func(ctx context.Context) error { return recorder.RecordQueued(ctx, queued) })
	}

	return b.app.options.Enqueue(ctx, queued)
}

// prepare checks message and fills in its Data, the payload with any
// non-empty Inertia props joined in, and its Socket, the one ctx excludes.
func (b *Broadcaster) prepare(ctx context.Context, message Message, payload, props any) (Message, error) {
	for _, channel := range message.Channels {
		if err := channel.Validate(); err != nil {
			return Message{}, err
		}
	}
	if err := validateName(message.Name); err != nil {
		return Message{}, err
	}
	// Sorted keys keep a map payload the same on every run.
	data, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return Message{}, fmt.Errorf("broadcast: the payload of %s doesn't encode as JSON: %w", message.Name, err)
	}
	if len(data) == 0 || data[0] != '{' {
		return Message{}, fmt.Errorf("broadcast: the payload of %s must be a JSON object, not %s", message.Name, data)
	}
	if props != nil {
		if data, err = withProps(message.Name, data, props); err != nil {
			return Message{}, err
		}
	}
	if message.Socket, err = exceptedSocket(ctx); err != nil {
		return Message{}, err
	}
	if _, err := b.connection(message.Connection); err != nil {
		return Message{}, err
	}
	message.Data = data

	return message, nil
}

func (b *Broadcaster) connection(name string) (Connection, error) {
	conn, ok := b.app.options.Connections[name]
	if !ok {
		return nil, fmt.Errorf("broadcast: there's no connection named %q: add it to config.Broadcasting.Connections", name)
	}

	return conn, nil
}

// EventName returns the name that subscribers listen for when event is
// broadcast. If event defines a BroadcastAs() string method, EventName returns
// its result; otherwise it returns the event's unqualified Go type name, such
// as "OrderShipped".
func EventName(event Event) string {
	if named, ok := event.(interface{ BroadcastAs() string }); ok {
		return named.BroadcastAs()
	}

	t := reflect.TypeOf(event)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	return t.Name()
}

// inertiaKey is the payload key that holds the values of Inertia's live
// props, as {"props": {...}}, which Inertia's client reads.
const inertiaKey = "__inertia"

// withProps returns the payload with props, which must encode as a JSON
// object, under the key Inertia's client reads. An empty object leaves the
// payload as it was.
func withProps(name string, data jsontext.Value, props any) (jsontext.Value, error) {
	encoded, err := json.Marshal(props, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("broadcast: the Inertia props of %s don't encode as JSON: %w", name, err)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(encoded, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("broadcast: the Inertia props of %s must be a JSON object, not %s", name, encoded)
	}
	if len(fields) == 0 {
		return data, nil
	}
	var payload map[string]jsontext.Value
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("broadcast: the payload of %s: %w", name, err)
	}
	if _, ok := payload[inertiaKey]; ok {
		return nil, fmt.Errorf("broadcast: the payload of %s has a %s field, which Inertia's live props use: rename it", name, inertiaKey)
	}

	// Marshal's output is compact, so the payload ends with its closing brace.
	combined := data[:len(data)-1]
	if len(payload) > 0 {
		combined = append(combined, ',')
	}
	combined = append(combined, `"`+inertiaKey+`":{"props":`...)
	combined = append(combined, encoded...)

	return append(combined, "}}"...), nil
}

func validateName(name string) error {
	if name == "" || len(name) > 200 || strings.HasPrefix(name, "pusher:") || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("broadcast: the event name %q needs 1 to 200 bytes, no control characters, and no pusher: prefix", name)
	}

	return nil
}

// Member describes a subscriber on a presence channel. Populate both fields
// from the authenticated user rather than untrusted request input.
type Member struct {
	// ID uniquely identifies the subscriber on the channel.
	ID string
	// Info holds JSON-serializable metadata visible to other subscribers on
	// the channel.
	Info any
}

// Grant authorizes one WebSocket connection to subscribe to a private or
// presence channel. It encodes directly as the JSON response body for channel
// authorization requests.
type Grant struct {
	// Auth is the signed authorization token for the socket and channel.
	Auth string `json:"auth"`
	// ChannelData is the JSON-encoded member payload for presence channels.
	ChannelData string `json:"channel_data,omitzero"`
}

// Authorize signs a [Grant] allowing socket to subscribe to a private or
// presence channel. For a presence channel, member must be non-nil with a
// non-empty ID.
//
// Authorize returns an error if socket is invalid, the connection is missing,
// member data cannot encode as JSON, or the active connection is not a
// [Reverb] connection (in which case the error carries HTTP status 403).
func (b *Broadcaster) Authorize(socket string, channel Channel, member *Member) (Grant, error) {
	if err := ValidateSocket(socket); err != nil {
		return Grant{}, err
	}
	conn, err := b.connection(b.connectionName())
	if err != nil {
		return Grant{}, err
	}
	reverb, ok := conn.(*Reverb)
	if !ok {
		return Grant{}, statusError{http.StatusForbidden, fmt.Sprintf("broadcast: the connection %q can't authorize subscriptions: only a Reverb connection can", b.connectionName())}
	}

	var channelData string
	if channel.kind == PresenceChannel {
		if member == nil || member.ID == "" {
			return Grant{}, errors.New("broadcast: a presence channel's member needs an ID")
		}
		data, err := json.Marshal(struct {
			UserID   string `json:"user_id"`
			UserInfo any    `json:"user_info"`
		}{member.ID, member.Info}, json.Deterministic(true))
		if err != nil {
			return Grant{}, fmt.Errorf("broadcast: the member's information doesn't encode as JSON: %w", err)
		}
		channelData = string(data)
	}

	return reverb.grant(socket, channel.String(), channelData)
}

// A statusError is an error that responds with its status.
type statusError struct {
	status  int
	message string
}

func (e statusError) Error() string   { return e.message }
func (e statusError) StatusCode() int { return e.status }
