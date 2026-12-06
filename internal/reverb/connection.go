package reverb

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.laravel.com/config"
)

// outboxCapacity is how many messages may wait for a connection before the
// server closes it as too slow.
const outboxCapacity = 1024

// writeTimeout is about how long one write to a connection may take before
// the server closes it.
const writeTimeout = 10 * time.Second

// spareCapacity is the largest queue an outbox keeps for reuse once it's
// written, so a burst doesn't hold its memory for the connection's life.
const spareCapacity = 256

type outboxState uint8

const (
	// outboxOpen accepts messages.
	outboxOpen outboxState = iota
	// outboxClosing writes the messages already queued, then closes the
	// connection with a close frame.
	outboxClosing
	// outboxEnded writes only its final frame, if it has one, since the
	// connection stopped being read.
	outboxEnded
)

// An outbox queues the messages for one connection, and writes them in order
// only while there's something to write: on the server's pool when the
// connection takes writes without blocking, and on a writer goroutine of its
// own otherwise. An idle connection holds neither a goroutine nor a write
// buffer, and its queue grows only as messages wait.
type outbox struct {
	mu    sync.Mutex
	queue []frame
	// spare is the last queue written, kept to queue the next messages in.
	spare []frame
	state outboxState
	final frame
	// writing reports whether the outbox waits for the pool, a writer runs,
	// or the writer has closed the connection.
	writing bool
	// conn is the connection the writer writes to, and raw its socket, which
	// the pool writes to, or nil when the pool can't.
	conn net.Conn
	raw  syscall.RawConn
	pool *pool
	// write writes pending, if it isn't nil, then what's queued until the
	// queue is empty, on a goroutine of its own. It's nil for an outbox that
	// only queues, in tests.
	write func(pending []byte)
}

func newOutbox(conn net.Conn, pool *pool) *outbox {
	o := &outbox{conn: conn, pool: pool}
	if pool != nil {
		o.raw = rawConn(conn)
	}

	return o
}

// kick hands the outbox to the pool, or starts its writer when the pool
// can't write it or the connection is closing, unless either already has
// it. The caller holds o.mu.
func (o *outbox) kick() {
	switch {
	case o.writing || o.write == nil:
	case o.raw != nil && o.state == outboxOpen:
		o.writing = true
		o.pool.push(o)
	default:
		o.writing = true
		go o.write(nil)
	}
}

// send queues f. A connection whose queue is full isn't reading its
// messages, so the server drops it at once rather than buffer without limit
// or wait for it to read what's queued.
func (o *outbox) send(f frame) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case o.state != outboxOpen:
	case len(o.queue) >= outboxCapacity:
		o.state, o.queue = outboxEnded, nil
		// Cut short the write the writer is stuck in.
		if o.conn != nil {
			_ = o.conn.SetWriteDeadline(time.Now())
		}
	default:
		o.queue = append(o.queue, f)
		o.kick()
	}
}

// close asks the connection to close, after writing the messages already
// queued.
func (o *outbox) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state == outboxOpen {
		o.state = outboxClosing
	}
	o.kick()
}

// end tells the writer the connection stopped being read, so it writes final,
// if it isn't nil, and closes the connection. A connection already closing
// finishes writing its queue instead.
func (o *outbox) end(final frame) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state == outboxOpen {
		o.state, o.final = outboxEnded, final
	}
	o.kick()
}

// take returns the queued messages and the outbox's state. When there's
// nothing to write, it returns false, and the writer stops.
func (o *outbox) take() ([]frame, outboxState, frame, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queue) == 0 && o.state == outboxOpen {
		o.writing = false
		return nil, o.state, nil, false
	}
	frames := o.queue
	o.queue, o.spare = o.spare[:0], nil

	return frames, o.state, o.final, true
}

// recycle keeps frames, which the writer has written, to queue the next
// messages in, unless a burst made it too large to keep.
func (o *outbox) recycle(frames []frame) {
	clear(frames)
	if cap(frames) > spareCapacity {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.spare == nil {
		o.spare = frames
	}
}

// dropped reports whether the outbox overflowed, or the connection otherwise
// stopped being read.
func (o *outbox) dropped() bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.state == outboxEnded
}

// finished marks the connection closed, so no writer starts again.
func (o *outbox) finished() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state, o.queue, o.writing = outboxEnded, nil, true
}

// writers holds the write buffers that writers borrow while they write.
var writers = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, 4096) }}

// connect answers GET /app/{key} by upgrading the request to a WebSocket for
// the application with that key.
func (s *server) connect(w http.ResponseWriter, r *http.Request) {
	accept, ok := handshake(w, r)
	if !ok {
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	out := newOutbox(conn, s.writers)
	c := &connection{conn: conn, out: out, written: make(chan struct{})}
	out.write = c.write
	if !s.open.add(out) {
		_ = conn.Close()
		return
	}
	defer s.open.done(out)
	// The handshake's answer goes out with the first messages.
	out.send(frame(accept))

	a := s.byKey(r.PathValue("key"))
	failure := errUnknownApplication
	if a != nil {
		failure = errOriginNotAllowed
		if allows(a.settings.AllowedOrigins, r.Header.Get("Origin")) {
			c.session, failure = a.open(out)
		}
	}
	if failure != 0 {
		// Tell the browser why the server won't serve it, then close.
		out.send(failure.frame())
		out.close()
		<-c.written
		return
	}

	c.interval, c.active = a.settings.PingInterval, time.Now()
	c.frames = frameReader{r: rw.Reader, peer: c, limit: a.settings.MaxMessageSize}
	if limit := a.settings.RateLimit; limit != nil {
		c.rate = &window{limit: *limit}
	}
	c.read()
}

// A connection is a browser's WebSocket connection, from the upgrade until
// it closes. One goroutine reads it, and its outbox writes what it queues.
type connection struct {
	conn    net.Conn
	frames  frameReader
	out     *outbox
	session *session
	// written is closed once the writer has closed the connection.
	written chan struct{}
	// deadline is when the writer's current write times out.
	deadline time.Time

	// interval is how long the connection may stay silent before the server
	// pings it, and active when it last sent something.
	interval time.Duration
	active   time.Time
	pinged   bool
	// controlFrames reports whether the browser sends WebSocket pings, so
	// the server pings it the same way.
	controlFrames bool
	rate          *window
}

// read handles the browser's messages until the connection closes, then
// unsubscribes it from its channels.
func (c *connection) read() {
	_ = c.conn.SetReadDeadline(c.active.Add(c.interval))
	var final frame
	for {
		text, err := c.frames.next()
		if err != nil {
			if errors.Is(err, errPeerClosed) {
				final = closeFrame
			} else if protocol, ok := errors.AsType[protocolError](err); ok {
				final = closing(protocol.code)
			}
			break
		}
		if !c.receive(text) {
			break
		}
	}

	c.session.close()
	c.out.end(final)
	<-c.written
}

// write writes pending, then what the outbox queues, batching the messages
// that wait behind each other into one flush, until the queue is empty or
// the connection closes.
func (c *connection) write(pending []byte) {
	w := writers.Get().(*bufio.Writer)
	w.Reset(c.conn)
	defer func() {
		w.Reset(nil)
		writers.Put(w)
	}()

	if (pending == nil || c.flush(w, []frame{pending})) && c.drain(w) {
		return
	}
	c.out.finished()
	_ = c.conn.Close()
	close(c.written)
}

// drain writes what the outbox queues until the queue is empty, and reports
// true, or until the connection must close, and reports false.
func (c *connection) drain(w *bufio.Writer) bool {
	for {
		frames, state, final, ok := c.out.take()
		switch {
		case !ok:
			return true
		case state == outboxEnded:
			if final != nil {
				_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
				_, _ = w.Write(final)
				_ = w.Flush()
			}
			return false
		case !c.flush(w, frames):
			return false
		case state == outboxClosing:
			c.flush(w, []frame{closeFrame})
			return false
		}
		c.out.recycle(frames)
	}
}

func (c *connection) flush(w *bufio.Writer, frames []frame) bool {
	// Moving the deadline costs as much as a small write, so it moves at most
	// once a second, which leaves each write nine to ten seconds.
	if now := time.Now(); c.deadline.Sub(now) < writeTimeout-time.Second {
		c.deadline = now.Add(writeTimeout)
		_ = c.conn.SetWriteDeadline(c.deadline)
		// An outbox that overflowed since cut its deadline short, which the
		// line above may have undone.
		if c.out.dropped() {
			return false
		}
	}
	for _, f := range frames {
		if _, err := w.Write(f); err != nil {
			return false
		}
	}

	return w.Flush() == nil
}

// receive handles one message from the browser, and reports whether to keep
// reading.
func (c *connection) receive(text []byte) bool {
	now := time.Now()
	c.touch(now, false)
	if c.rate != nil && !c.rate.allows(now) {
		c.out.send(errRateLimited.frame())
		if c.rate.limit.Terminate {
			c.out.close()
			return false
		}

		return true
	}

	m, err := parse(text)
	if err == 0 {
		err = c.handle(&m)
	}
	if err != 0 {
		c.session.app.log.record(Activity{kind: failed, socket: c.session.id, err: err})
		c.out.send(err.frame())
	}

	return true
}

func (c *connection) handle(m *message) pusherError {
	switch m.kind {
	case msgPing:
		c.out.send(pongFrame)
	case msgEstablished:
		c.out.send(connectionEstablished(c.session.id, c.session.app.settings.ActivityTimeout))
	case msgSubscribe:
		return c.session.subscribe(m)
	case msgUnsubscribe:
		c.session.unsubscribe(m.channel)
	case msgClientEvent:
		return c.session.whisper(m)
	}

	return 0
}

func (c *connection) touch(now time.Time, controlFrame bool) {
	c.active, c.pinged = now, false
	c.controlFrames = c.controlFrames || controlFrame
}

func (c *connection) ping(payload []byte) {
	c.touch(time.Now(), true)
	c.out.send(control(opPong, payload))
}

func (c *connection) pong() { c.touch(time.Now(), true) }

// expired pings a connection that has been silent for the ping interval,
// and closes one that stays silent for as long again. The read deadline
// only moves when it passes, so a busy connection doesn't move it for each
// message.
func (c *connection) expired() bool {
	now := time.Now()
	if due := c.active.Add(c.interval); now.Before(due) {
		_ = c.conn.SetReadDeadline(due)
		return true
	}
	if c.pinged {
		c.out.send(errPongNotReceived.frame())
		c.out.close()
		return false
	}

	c.pinged, c.active = true, now
	if c.controlFrames {
		c.out.send(control(opPing, nil))
	} else {
		c.out.send(pingFrame)
	}
	_ = c.conn.SetReadDeadline(now.Add(c.interval))

	return true
}

// A window counts a connection's messages in the current rate limit window,
// which starts with its first message.
type window struct {
	limit    config.ReverbRateLimit
	started  time.Time
	attempts int
}

func (w *window) allows(now time.Time) bool {
	if !now.Before(w.started.Add(w.limit.Decay)) {
		w.started, w.attempts = now, 0
	}
	if w.attempts >= w.limit.MaxAttempts {
		return false
	}
	w.attempts++

	return true
}

// allows reports whether a connection from origin may connect. A * in an
// allowed origin matches any run of characters in the origin's host.
func allows(allowed []string, origin string) bool {
	if slices.Contains(allowed, "*") {
		return true
	}
	parsed, err := url.Parse(origin)
	if origin == "" || err != nil || parsed.Hostname() == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())

	return slices.ContainsFunc(allowed, func(pattern string) bool { return matches(strings.ToLower(pattern), host) })
}

func matches(pattern, value string) bool {
	prefix, rest, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == value
	}
	remaining, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return false
	}
	for start := range len(remaining) + 1 {
		if matches(rest, remaining[start:]) {
			return true
		}
	}

	return false
}
