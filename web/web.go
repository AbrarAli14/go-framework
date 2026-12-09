// Package web provides the core HTTP types shared across Laravel: [Request],
// [Response], [Handler], [Middleware], [Kernel], and [Error].
//
// A [Handler] receives a [*Request] and returns a [*Response]. Pass errors to
// [Fail] to render the appropriate HTTP error response:
//
//	func Show(r *web.Request) *web.Response {
//		user, err := find(r, r.PathValue("user"))
//		if err != nil {
//			return web.Fail(err)
//		}
//
//		return web.JSON(user)
//	}
//
// [Request] embeds [*http.Request] and implements [context.Context], so you
// can pass r directly to database queries, HTTP clients, and other
// context-aware calls. [Response] is a mutable value until the [Kernel] writes
// it, allowing middleware to inspect or modify its status, headers, and
// cookies after the handler returns.
package web

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"go.laravel.com/internal/symbol"
)

// Handler processes an HTTP request and returns a [*Response]. Return [Fail]
// or [Abort] to respond with an error; see [Error] for status code resolution.
type Handler func(r *Request) *Response

// Next invokes the next middleware or the route's [Handler]. It always returns
// a finished [*Response], because handler errors and panics are already
// rendered into error responses before Next returns.
type Next func(r *Request) *Response

// Middleware wraps a [Handler] to inspect or modify requests and responses, or
// short-circuit execution without calling next.
type Middleware interface {
	Handle(r *Request, next Next) *Response
}

// MiddlewareFunc adapts a plain function into a [Middleware].
type MiddlewareFunc func(r *Request, next Next) *Response

// Handle calls f(r, next).
func (f MiddlewareFunc) Handle(r *Request, next Next) *Response {
	return f(r, next)
}

// Through wraps h in middleware, with the first element running outermost.
func (h Handler) Through(middleware ...Middleware) Handler {
	for _, m := range slices.Backward(middleware) {
		next := h.Respond
		h = func(r *Request) *Response {
			return m.Handle(r, next)
		}
	}

	return h
}

// Respond executes h and returns its finished [*Response]. Any [Fail] response
// or panic is rendered as an error response and reported when it is a server
// error. A nil return value becomes a 204 No Content response.
func (h Handler) Respond(r *Request) (res *Response) {
	defer func() {
		if value := recover(); value != nil {
			res = r.state.kernel.renderError(r, recovered(value), 0)
		}
	}()

	res = h(r)
	if res == nil {
		res = NoContent()
	}
	if err := res.finish(r); err != nil {
		caller := res.caller
		if caller == 0 {
			caller = r.state.kernel.applicationCaller(res.origin[:])
		}
		rendered := r.state.kernel.renderError(r, err, caller)
		if res.err != nil {
			// The headers and cookies chained onto a Fail response, such
			// as a Retry-After, belong on the error's response.
			maps.Copy(rendered.Header, res.Header)
			for _, cookie := range res.cookies {
				rendered.WithCookie(cookie)
			}
		}

		return rendered
	}

	return res
}

type withinFrame struct {
	req   Request
	state state
}

var (
	withinAnswerPool = sync.Pool{
		New: func() any { return make(chan *Response, 1) },
	}
	withinTimerPool = sync.Pool{}
)

func runWithin(h Handler, run *Request, answered chan *Response) {
	answered <- h.Respond(run)
}

// Within returns a [Handler] that cancels the request context with cause and
// responds with 503 Service Unavailable if h exceeds timeout or is still
// running at the server's shutdown deadline.
//
// Within executes h against an isolated copy of the request state and commits
// that state back only if h finishes in time. A handler that outlives the
// deadline cannot mutate the session, input, or cookies of the 503 response.
func (h Handler) Within(timeout time.Duration, cause error) Handler {
	return func(r *Request) *Response {
		// The context stays live after an answer in time, since a streamed
		// body is sent after the handler returns.
		parent := r.Context()
		ctx, cancel := context.WithCancelCause(parent)

		var timer *time.Timer
		if pooled := withinTimerPool.Get(); pooled != nil {
			timer = pooled.(*time.Timer)
			timer.Reset(timeout)
		} else {
			timer = time.NewTimer(timeout)
		}
		defer func() {
			timer.Stop()
			withinTimerPool.Put(timer)
		}()

		frame := &withinFrame{state: *r.state}
		frame.req = Request{Request: r.Request.WithContext(ctx), state: &frame.state}

		answered := withinAnswerPool.Get().(chan *Response)
		go runWithin(h, &frame.req, answered)

		unavailable := func(cause error) *Response {
			cancel(cause)
			return Fail(&Error{Status: http.StatusServiceUnavailable, Err: cause})
		}

		var res *Response
		select {
		case res = <-answered:
		case <-timer.C:
			return unavailable(cause)
		case <-parent.Done():
			if stopped := context.Cause(parent); stopped == ErrShutdown {
				return unavailable(stopped)
			}

			// The visitor left, so wait for the handler's answer up to the
			// timeout.
			select {
			case res = <-answered:
			case <-timer.C:
				return unavailable(cause)
			}
		}
		withinAnswerPool.Put(answered)
		if res.stream == nil {
			cancel(nil)
		} else {
			// Cancel when the stream returns rather than in an OnFinish
			// cleanup: a registered cleanup makes the kernel flush before
			// net/http sees the handler finish, which drops the implicit
			// Content-Length of short responses (and of HEAD responses).
			stream := res.stream
			res.stream = func(w http.ResponseWriter, req *Request) {
				defer cancel(nil)
				stream(w, req)
			}
		}
		r.state.pipeline = frame.state.pipeline

		return res
	}
}

// Stack is an ordered list of [Middleware], executed from index 0 (outermost)
// toward the handler.
type Stack []Middleware

// Append adds middleware to the end of the stack, closest to the handler.
func (s *Stack) Append(middleware ...Middleware) {
	*s = append(*s, middleware...)
}

// Prepend adds middleware to the beginning of the stack, outermost from the
// handler.
func (s *Stack) Prepend(middleware ...Middleware) {
	*s = append(slices.Clone(middleware), *s...)
}

// Remove deletes every middleware from the stack matching the concrete type of
// any entry in middleware. Struct field values are ignored, so passing
// middleware.TrimStrings{} removes any TrimStrings regardless of its settings.
func (s *Stack) Remove(middleware ...Middleware) {
	*s = slices.DeleteFunc(*s, func(m Middleware) bool {
		return slices.ContainsFunc(middleware, func(other Middleware) bool { return sameType(m, other) })
	})
}

// Replace swaps every middleware in the stack matching m's concrete type with
// m in place, and reports whether any entry was replaced.
func (s *Stack) Replace(m Middleware) bool {
	replaced := false
	for i, current := range *s {
		if sameType(current, m) {
			(*s)[i] = m
			replaced = true
		}
	}

	return replaced
}

// Names returns the qualified type or function name of each middleware in s in
// execution order, such as "go.laravel.com/middleware.ValidateCSRFToken".
func (s Stack) Names() []string {
	var names []string
	for _, m := range s {
		names = append(names, name(m))
	}

	return names
}

func name(m Middleware) string {
	switch m := m.(type) {
	case MiddlewareFunc:
		return funcName(m)
	case wrapped:
		return funcName(m.standard)
	}

	t := indirect(reflect.TypeOf(m))
	if t == nil || t.Name() == "" {
		return fmt.Sprint(t)
	}

	return t.PkgPath() + "." + t.Name()
}

// funcName returns a function's name, such as app/routes.noIndex. A method
// value, such as headers.Handler, is named for its method.
func funcName(f any) string {
	return strings.TrimSuffix(symbol.Unescape(runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()), "-fm")
}

// sameType reports whether two middleware are the same kind: of the same
// type, or made from the same function with [MiddlewareFunc] or
// [WrapMiddleware].
func sameType(a, b Middleware) bool {
	return identity(a) == identity(b)
}

// code is a function's code, which is all that tells functions apart. A
// function literal has one between all its values, as a type does.
type code uintptr

func identity(m Middleware) any {
	switch m := m.(type) {
	case MiddlewareFunc:
		return code(reflect.ValueOf(m).Pointer())
	case wrapped:
		return code(reflect.ValueOf(m.standard).Pointer())
	}

	return indirect(reflect.TypeOf(m))
}

func indirect(t reflect.Type) reflect.Type {
	if t != nil && t.Kind() == reflect.Pointer {
		return t.Elem()
	}

	return t
}
