package laravel

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/queue"
)

// newBroadcaster returns the broadcaster config.Broadcasting describes. The
// default connection must work when the application starts. Another
// connection that can't fails each broadcast through it. Queued broadcasts
// go to the application's queue.
func newBroadcaster(cfg *config.Config, logger *slog.Logger, app *App) (*broadcast.Broadcaster, error) {
	settings := cfg.Broadcasting
	connections := map[string]broadcast.Connection{}
	for name, connection := range settings.Connections {
		switch connection.Driver {
		case "reverb":
			connections[name] = &broadcast.Reverb{
				AppID:   connection.AppID,
				Key:     connection.Key,
				Secret:  connection.Secret,
				URL:     connection.URL,
				Timeout: connection.Timeout,
			}
		case "log":
			connections[name] = broadcast.Log{Logger: logger}
		case "discard":
			connections[name] = broadcast.Discard{}
		default:
			return nil, fmt.Errorf("laravel: the broadcast connection %s has the driver %q, which isn't one: use reverb, log, or discard", name, connection.Driver)
		}
	}

	connectionName := cmp.Or(settings.Connection, "discard")
	def, ok := connections[connectionName]
	if !ok {
		return nil, fmt.Errorf("laravel: BROADCAST_CONNECTION is set to %q, which isn't a broadcast connection: use reverb, log, or discard, or add it to config.Broadcasting.Connections", connectionName)
	}
	if reverb, ok := def.(*broadcast.Reverb); ok {
		if err := reverb.Validate(); err != nil {
			return nil, fmt.Errorf("laravel: BROADCAST_CONNECTION is set to %s: %w", connectionName, err)
		}
	}

	return broadcast.New(broadcast.Options{
		Default:         connectionName,
		Connections:     connections,
		Enqueue:         app.queueBroadcast,
		QueueConnection: settings.QueueConnection,
		Queue:           settings.Queue,
	}), nil
}

func (a *App) queueBroadcast(ctx context.Context, message broadcast.QueuedMessage) error {
	return a.dispatchDelivery(ctx, message.QueueConnection, message.Queue, 0, deliverBroadcast{Message: message.Message})
}

// deliverBroadcast is the job that publishes a queued broadcast. It holds
// the channels, name, payload, and socket that the dispatch prepared, so
// every try publishes the same message, with the worker's credentials. A
// refusal that can't change, such as a 401 for a wrong secret, fails the
// job without another try.
type deliverBroadcast struct {
	Message broadcast.Message `json:"message"`
}

func (deliverBroadcast) JobName() string { return "laravel.broadcast.deliver" }

func (deliverBroadcast) JobOptions() queue.Options {
	return queue.Options{Tries: 3, Backoff: []time.Duration{time.Second, 5 * time.Second}}
}

func (j deliverBroadcast) Handle(ctx context.Context) error {
	return settle(broadcast.From(ctx).Publish(ctx, j.Message))
}
