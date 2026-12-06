// Package reverb is a Reverb server, which speaks the Pusher protocol that
// Laravel Echo and pusher-js connect with.
//
// The server keeps its connections and channels in memory, in one process.
// Browsers connect to /app/{key}, and applications publish events through the
// signed HTTP API under /apps/{id}, as they do with any Reverb server.
package reverb

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/config"
)

// closeTimeout is how long connections may take to close once the server
// stops.
const closeTimeout = 5 * time.Second

// logCapacity is how many activities may wait to be printed before the
// server drops new ones.
const logCapacity = 1024

// Serve serves the applications in settings on listener, over TLS when
// tlsConfig isn't nil, until ctx is done. It then sends every connection a
// close frame and waits a few seconds for them to close.
func Serve(ctx context.Context, listener net.Listener, settings config.Reverb, tlsConfig *tls.Config, activity Log) error {
	s := newServer(settings, activity)
	var protocols http.Protocols
	// Browsers open WebSockets over HTTP/1.1, and only its connections can
	// be hijacked.
	protocols.SetHTTP1(true)
	server := &http.Server{
		Handler:           s.routes(settings),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		TLSConfig:         tlsConfig,
		Protocols:         &protocols,
		ErrorLog:          log.New(io.Discard, "", 0),
	}

	served := make(chan error, 1)
	go func() {
		if tlsConfig != nil {
			served <- server.ServeTLS(listener, "", "")
		} else {
			served <- server.Serve(listener)
		}
	}()

	select {
	case err := <-served:
		s.open.stop()
		return err
	case <-ctx.Done():
	}

	deadline, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	closed := s.open.stop()
	_ = server.Shutdown(deadline)
	select {
	case <-closed:
	case <-deadline.Done():
	}

	return nil
}

// A server holds the state that every request and connection shares.
type server struct {
	apps    []*app
	open    tracker
	writers *pool
}

func newServer(settings config.Reverb, activity Log) *server {
	s := &server{writers: newPool()}
	for _, settings := range settings.Apps {
		s.apps = append(s.apps, newApp(settings, activity))
	}

	return s
}

func (s *server) byKey(key string) *app {
	for _, a := range s.apps {
		if a.settings.Key == key {
			return a
		}
	}

	return nil
}

func (s *server) byID(id string) *app {
	for _, a := range s.apps {
		if a.settings.ID == id {
			return a
		}
	}

	return nil
}

func (s *server) routes(settings config.Reverb) http.Handler {
	prefix := strings.Trim(settings.Path, "/")
	if prefix != "" {
		prefix = "/" + prefix
	}
	signed := func(handle func(http.ResponseWriter, *signedRequest)) http.Handler {
		return s.signed(prefix, settings.MaxRequestSize, handle)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+prefix+"/app/{key}", s.connect)
	mux.Handle("POST "+prefix+"/apps/{app}/events", signed(events))
	mux.Handle("POST "+prefix+"/apps/{app}/batch_events", signed(batchEvents))
	mux.Handle("GET "+prefix+"/apps/{app}/connections", signed(connections))
	mux.Handle("GET "+prefix+"/apps/{app}/channels", signed(channels))
	mux.Handle("GET "+prefix+"/apps/{app}/channels/{channel}", signed(channelDetails))
	mux.Handle("GET "+prefix+"/apps/{app}/channels/{channel}/users", signed(channelUsers))
	mux.Handle("POST "+prefix+"/apps/{app}/users/{user}/terminate_connections", signed(terminateUser))
	mux.HandleFunc("GET "+prefix+"/up", health)

	return mux
}

// A tracker holds the open connections' outboxes, so the server can close
// them and wait for them when it stops.
type tracker struct {
	mu       sync.Mutex
	open     map[*outbox]struct{}
	stopping bool
	closed   chan struct{}
}

// add tracks a new connection's outbox. It's false once the server is
// stopping.
func (t *tracker) add(out *outbox) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopping {
		return false
	}
	if t.open == nil {
		t.open = map[*outbox]struct{}{}
	}
	t.open[out] = struct{}{}

	return true
}

func (t *tracker) done(out *outbox) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.open, out)
	if t.stopping && len(t.open) == 0 {
		close(t.closed)
	}
}

// stop asks every connection to close, and returns a channel that's closed
// once they all have.
func (t *tracker) stop() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.stopping {
		t.stopping = true
		t.closed = make(chan struct{})
		if len(t.open) == 0 {
			close(t.closed)
		}
		for out := range t.open {
			out.close()
		}
	}

	return t.closed
}

// A Log reports what happens on the server's connections, when the
// reverb:start command's --debug flag asks for it. The zero Log reports
// nothing.
type Log struct{ activities chan<- Activity }

// NewLog returns a Log and the channel it reports activities on. When the
// channel's reader falls behind, the Log drops new activities rather than
// slow the server down.
func NewLog() (Log, <-chan Activity) {
	activities := make(chan Activity, logCapacity)

	return Log{activities}, activities
}

func (l Log) record(a Activity) {
	if l.activities == nil {
		return
	}
	select {
	case l.activities <- a:
	default:
	}
}

type activityKind uint8

const (
	opened activityKind = iota
	closed
	subscribed
	unsubscribed
	whispered
	published
	failed
)

// An Activity is something that happened on the server.
type Activity struct {
	kind       activityKind
	socket     string
	channel    string
	event      string
	recipients int
	err        pusherError
}

// Failed reports whether the activity is an error the server sent a
// connection.
func (a Activity) Failed() bool { return a.kind == failed }

func (a Activity) String() string {
	connections := func(count int) string {
		if count == 1 {
			return "1 connection"
		}

		return strconv.Itoa(count) + " connections"
	}

	switch a.kind {
	case opened:
		return "Connection `" + a.socket + "` opened."
	case closed:
		return "Connection `" + a.socket + "` closed."
	case subscribed:
		return "Connection `" + a.socket + "` subscribed to `" + a.channel + "`."
	case unsubscribed:
		return "Connection `" + a.socket + "` unsubscribed from `" + a.channel + "`."
	case whispered:
		return "Connection `" + a.socket + "` sent `" + a.event + "` on `" + a.channel + "` to " + connections(a.recipients) + "."
	case published:
		return "Event `" + a.event + "` published on `" + a.channel + "` to " + connections(a.recipients) + "."
	}

	return "Connection `" + a.socket + "` received error " + strconv.Itoa(a.err.code()) + ": " + a.err.message()
}
