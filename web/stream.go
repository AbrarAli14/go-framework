package web

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Stream returns a [*Response] whose body is written incrementally after the
// handler returns, flushing each write to the client immediately:
//
//	return web.Stream(func(w io.Writer) error {
//		for _, step := range steps {
//			if _, err := fmt.Fprintln(w, step); err != nil {
//				return err
//			}
//		}
//
//		return nil
//	})
//
// Writes fail once the client disconnects, so returning the write error stops
// the stream cleanly. Any other error returned by produce is reported and
// aborts the HTTP connection so the client knows the response was truncated.
//
// Stream defaults to "text/plain; charset=utf-8" unless you set Content-Type.
// Because the session is saved before streaming begins, make any session
// changes in the handler rather than inside produce.
func Stream(produce func(w io.Writer) error) *Response {
	return streamed("text/plain; charset=utf-8", func(w *flusher, _ *Request) error { return produce(w) })
}

// streamed returns a response whose body produce makes as it is sent. It
// tells proxies such as nginx to pass each chunk on as it comes.
func streamed(contentType string, produce func(w *flusher, r *Request) error) *Response {
	res := newResponse(contentType, nil)
	res.Header.Set("X-Accel-Buffering", "no")
	res.stream = func(w http.ResponseWriter, r *Request) {
		r.state.kernel.produce(w, r, res.status(), produce)
	}

	return res
}

// StreamJSON streams a JSON array one item at a time so large result sets (such
// as a query's LazyByID iterator) do not need to fit in memory:
//
//	return web.StreamJSON(model.Query[models.User]().LazyByID(r, 500))
//
// Any error yielded by items is reported and aborts the connection so the
// client detects the truncated stream. To wrap the array in an object key, use
// [JSONStream].
func StreamJSON[T any](items iter.Seq2[T, error]) *Response {
	return JSONStream[T]{Items: items}.Response()
}

// JSONStream configures a streamed JSON array response. Use [StreamJSON] when
// you do not need to wrap the array under a JSON object key.
type JSONStream[T any] struct {
	// Items yields the array elements after the handler returns.
	Items iter.Seq2[T, error]
	// Key wraps the streamed array in a JSON object under this key, such as
	// {"users":[...]}. When empty, the array is written at the top level.
	Key string
}

// Response builds a streamed JSON [*Response] for s.
func (s JSONStream[T]) Response() *Response {
	open, end := "[", "]"
	if s.Key != "" {
		key, err := json.Marshal(s.Key)
		if err != nil {
			return Fail(fmt.Errorf("web: encoding a JSON stream's key: %w", err))
		}
		open, end = "{"+string(key)+":[", "]}"
	}

	res := Stream(func(w io.Writer) error {
		if _, err := io.WriteString(w, open); err != nil {
			return err
		}
		separator := ""
		for item, err := range s.Items {
			if err != nil {
				return err
			}
			encoded, err := json.Marshal(item)
			if err != nil {
				return fmt.Errorf("web: encoding a JSON stream's item: %w", err)
			}
			if _, err := fmt.Fprintf(w, "%s%s", separator, encoded); err != nil {
				return err
			}
			separator = ","
		}
		_, err := io.WriteString(w, end)

		return err
	})
	res.Header.Set("Content-Type", "application/json")

	return res
}

// errClientGone marks a write that failed because the client left.
var errClientGone = errors.New("web: the client is no longer receiving the response")

// flusher sends each write to the client as it is made.
type flusher struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	control *http.ResponseController
	cancel  context.CancelFunc
	wrote   time.Time
}

func (f *flusher) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, err := f.w.Write(p)
	if err == nil {
		err = f.control.Flush()
	}
	if err != nil {
		if f.cancel != nil {
			f.cancel()
		}
		return n, fmt.Errorf("%w: %w", errClientGone, err)
	}
	f.wrote = time.Now()

	return n, nil
}

// produce sends a body that is made as it's sent. A failure part way can't
// become an error page, since the status has gone out, so it is reported
// and the connection is cut.
func (k *Kernel) produce(w http.ResponseWriter, r *Request, status int, produce func(w *flusher, r *Request) error) {
	defer func() {
		if value := recover(); value != nil {
			k.report(r, recovered(value), 0)
			panic(http.ErrAbortHandler)
		}
	}()

	w.WriteHeader(status)
	if !bodyAllowed(status) || r.Method == http.MethodHead {
		return
	}

	out := &flusher{w: w, control: http.NewResponseController(w), cancel: r.state.cancel}
	out.control.Flush()

	err := produce(out, r)
	if err == nil || errors.Is(err, errClientGone) || r.Context().Err() != nil {
		return
	}

	k.report(r, err, 0)
	panic(http.ErrAbortHandler)
}

// Event represents a single server-sent event (SSE) message.
type Event struct {
	// Name sets the SSE event type. When empty, defaults to "update".
	Name string
	// Data is the event payload. Strings and []byte are written verbatim,
	// [Partial] values render as HTML using the request's view helpers, and
	// all other values are marshaled as JSON.
	Data any
	// ID sets the SSE id field, which browsers send back in Last-Event-ID on
	// reconnect.
	ID string
}

// EventStream configures a server-sent events (SSE) response. Use [Events] or
// [StreamEvents] when the default keep-alive interval and end event are
// sufficient.
type EventStream struct {
	// Events yields the events to stream after the handler returns. Producers
	// should stop when the request context is canceled.
	Events iter.Seq[Event]
	// Stream produces events by calling send and may return an error. When set,
	// Stream is used instead of Events. Returning an error other than a client
	// disconnect reports the error and ends the stream without sending End.
	Stream func(send func(Event) error) error
	// KeepAlive sets how often an SSE comment is written during quiet periods
	// to keep proxy connections open. Zero defaults to 15 seconds.
	KeepAlive time.Duration
	// End overrides the final event sent when the stream finishes without
	// error. When nil, EventStream sends an "update" event with data
	// "</stream>" unless WithoutEndEvent is true.
	End *Event
	// WithoutEndEvent omits the final event when the stream finishes.
	WithoutEndEvent bool
}

// Events returns a server-sent events [*Response] for browsers consuming an
// EventSource stream:
//
//	return web.Events(func(yield func(web.Event) bool) {
//		for task := range tasks {
//			if !yield(web.Event{Name: "task-added", Data: task}) {
//				return
//			}
//		}
//	})
//
// The stream ends when events finishes, the client disconnects, or the server
// begins shutting down. When the producer can return an error, use
// [StreamEvents] instead.
func Events(events iter.Seq[Event]) *Response {
	return EventStream{Events: events}.Response()
}

// StreamEvents returns a server-sent events [*Response] produced by a function
// that calls send for each event and may return an error:
//
//	return web.StreamEvents(func(send func(web.Event) error) error {
//		for event, err := range httpclient.Events(res.Body) {
//			if err != nil {
//				return err
//			}
//			if err := send(web.Event{Data: event.Data}); err != nil {
//				return err
//			}
//		}
//
//		return nil
//	})
//
// send fails once the client disconnects, so returning its error stops the
// stream cleanly. Returning any other error reports it and ends the stream
// without sending the final "</stream>" event.
func StreamEvents(produce func(send func(Event) error) error) *Response {
	return EventStream{Stream: produce}.Response()
}

// Response builds the server-sent events [*Response] for s.
func (s EventStream) Response() *Response {
	res := streamed("text/event-stream", s.send)
	res.Header.Set("Cache-Control", "no-cache")

	return res
}

func (s EventStream) send(out *flusher, r *Request) error {
	// A producer that waits for its next event can't see the server stop,
	// so stopping cancels the request, which the producer can see.
	if stop := r.state.kernel.Stop; stop != nil {
		ctx, done := context.WithCancel(r.Context())
		defer done()
		go func() {
			select {
			case <-stop:
				r.state.cancel()
			case <-ctx.Done():
			}
		}()
	}

	defer s.keepAlive(out)()

	produce := s.Stream
	if produce == nil {
		produce = s.yielded
	}
	send := func(event Event) error {
		if r.Context().Err() != nil {
			return errClientGone
		}

		return writeEvent(out, r, event)
	}
	if err := produce(send); err != nil {
		return err
	}

	switch {
	case r.Context().Err() != nil || s.WithoutEndEvent:
		return nil
	case s.End != nil:
		return writeEvent(out, r, *s.End)
	}

	return writeEvent(out, r, Event{Data: "</stream>"})
}

// yielded sends each event that s.Events yields.
func (s EventStream) yielded(send func(Event) error) error {
	if s.Events == nil {
		return nil
	}
	for event := range s.Events {
		if err := send(event); err != nil {
			return err
		}
	}

	return nil
}

// keepAlive sends a comment whenever the stream has been quiet for the
// keep-alive interval. It returns a function that stops it.
func (s EventStream) keepAlive(out *flusher) (stop func()) {
	every := s.KeepAlive
	if every <= 0 {
		every = 15 * time.Second
	}

	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(every)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				out.mu.Lock()
				quiet := time.Since(out.wrote) >= every
				out.mu.Unlock()
				if quiet {
					if _, err := io.WriteString(out, ":\n\n"); err != nil {
						return
					}
				}
			}
		}
	}()

	return func() {
		close(done)
		<-finished
	}
}

// writeEvent sends one event. An event that can't be sent is reported and
// skipped, so one bad event doesn't end the stream.
func writeEvent(w io.Writer, r *Request, event Event) error {
	text, err := event.encode(r)
	if err != nil {
		r.Report(err)
		return nil
	}

	_, err = io.WriteString(w, text)

	return err
}

func (e Event) encode(r *Request) (string, error) {
	name := cmp.Or(e.Name, "update")
	if strings.ContainsAny(name, "\r\n\x00") {
		return "", fmt.Errorf("web: an event's name can't contain line breaks: %q", name)
	}
	if strings.ContainsAny(e.ID, "\r\n\x00") {
		return "", fmt.Errorf("web: an event's ID can't contain line breaks: %q", e.ID)
	}

	var data string
	switch value := e.Data.(type) {
	case string:
		data = value
	case []byte:
		data = string(value)
	case Partial:
		html, err := r.renderView(value.View, value.Data)
		if err != nil {
			return "", fmt.Errorf("web: rendering an event's view: %w", err)
		}
		data = string(html)
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", fmt.Errorf("web: encoding an event's data: %w", err)
		}
		data = string(encoded)
	}

	var text strings.Builder
	fmt.Fprintf(&text, "event: %s\n", name)
	// Browsers drop an event without data, so an empty one still gets a
	// data line.
	for line := range strings.SplitSeq(strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n"), "\n") {
		fmt.Fprintf(&text, "data: %s\n", line)
	}
	if e.ID != "" {
		fmt.Fprintf(&text, "id: %s\n", e.ID)
	}
	text.WriteByte('\n')

	return text.String(), nil
}
