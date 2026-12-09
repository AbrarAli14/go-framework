package web_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/validation"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// kernel returns a kernel that runs handler and logs to the returned buffer.
func kernel(handler web.Handler) (*web.Kernel, *bytes.Buffer) {
	var logs bytes.Buffer

	return &web.Kernel{
		Handler: handler,
		Logger:  slog.New(web.LogHandler(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
	}, &logs
}

func client(t *testing.T, handler web.Handler) *webtest.Client {
	k, _ := kernel(handler)

	return webtest.New(t, k)
}

func TestMiddlewareRunsOutsideInAndSeesTheResponse(t *testing.T) {
	var order []string
	tag := func(name string) web.Middleware {
		return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			order = append(order, name+" before")
			res := next(r)
			order = append(order, name+" after")
			res.Header.Add("X-Seen-By", name)

			return res
		})
	}

	handler := web.Handler(func(r *web.Request) *web.Response {
		order = append(order, "handler")

		return web.Abort(http.StatusNotFound)
	}).Through(tag("outer"), tag("inner"))

	res := client(t, handler).Get("/")

	// The handler's error is already a response when middleware sees it.
	res.AssertNotFound()
	if diff := cmp.Diff([]string{"inner", "outer"}, res.Header.Values("X-Seen-By")); diff != "" {
		t.Errorf("headers differ (-want +got):\n%s", diff)
	}
	want := []string{"outer before", "inner before", "handler", "inner after", "outer after"}
	if diff := cmp.Diff(want, order); diff != "" {
		t.Errorf("order differs (-want +got):\n%s", diff)
	}
}

func TestStackRemovesAndReplacesByType(t *testing.T) {
	type first struct{ web.MiddlewareFunc }
	type second struct {
		web.MiddlewareFunc
		setting int
	}

	stack := web.Stack{first{}, second{setting: 1}}
	stack.Prepend(&second{setting: 2})
	if !stack.Replace(second{setting: 3}) {
		t.Fatal("Replace found no middleware of the type")
	}
	stack.Remove(first{})

	if len(stack) != 2 || stack[0].(second).setting != 3 || stack[1].(second).setting != 3 {
		t.Errorf("stack is %#v, want two second{setting: 3}", stack)
	}
}

func TestServerErrorsAreHiddenAndReported(t *testing.T) {
	failure := errors.New("the database password is hunter2")
	k, logs := kernel(func(*web.Request) *web.Response { return web.Fail(failure) })

	var reported error
	k.Errors.Report = func(_ context.Context, err error) { reported = err }

	webtest.New(t, k).GetJSON("/").
		AssertStatus(http.StatusInternalServerError).
		AssertJSON(map[string]any{"message": "Server Error"})

	if reported != failure {
		t.Errorf("reported %v, want %v", reported, failure)
	}
	if !strings.Contains(logs.String(), "hunter2") || !strings.Contains(logs.String(), "request_id=") {
		t.Errorf("the error wasn't logged with its request ID:\n%s", logs)
	}
}

func TestAnErrorfFromBelowTheHandlerRespondsWithItsStatusAndMessage(t *testing.T) {
	timeout := errors.New("i/o timeout")
	resolve := func(ticket int) error {
		if ticket == 7 {
			return web.Errorf(http.StatusConflict, "Ticket #%d is already resolved.", ticket)
		}

		return web.Errorf(http.StatusBadGateway, "The CRM is down: %w", timeout)
	}
	k, _ := kernel(func(r *web.Request) *web.Response {
		ticket, _ := strconv.Atoi(r.URL.Query().Get("ticket"))
		if err := resolve(ticket); err != nil {
			return web.Fail(fmt.Errorf("resolving ticket %d: %w", ticket, err))
		}

		return web.NoContent()
	})
	var reported []error
	k.Errors.Report = func(_ context.Context, err error) { reported = append(reported, err) }
	client := webtest.New(t, k)

	client.GetJSON("/?ticket=7").AssertStatus(http.StatusConflict).AssertJSONPath("message", "Ticket #7 is already resolved.")
	client.GetJSON("/?ticket=8").AssertStatus(http.StatusBadGateway).AssertJSONPath("message", "Server Error")

	if len(reported) != 1 || !errors.Is(reported[0], timeout) {
		t.Errorf("reported %v, want only the fault with a cause, which wraps the timeout", reported)
	}
}

func TestAReportedErrorsLogLineHasTheLineThatFailed(t *testing.T) {
	var failedAt, abortedAt string
	k, logs := kernel(func(r *web.Request) *web.Response {
		r.Report(errors.New("reported on the side"))
		if r.URL.Path == "/abort" {
			_, file, line, _ := runtime.Caller(0)
			abortedAt = fmt.Sprintf("%s:%d", file, line+2)
			return web.Abortf(http.StatusBadGateway, "the gateway failed: %w", errors.New("dial tcp"))
		}
		_, file, line, _ := runtime.Caller(0)
		failedAt = fmt.Sprintf("%s:%d", file, line+2)
		return web.Fail(errors.New("charge declined"))
	})
	client := webtest.New(t, k)

	client.Get("/").AssertStatus(http.StatusInternalServerError)
	client.Get("/abort").AssertStatus(http.StatusBadGateway)

	lines := strings.Split(logs.String(), "\n")
	for _, want := range []struct{ message, location string }{
		{"charge declined", failedAt},
		{"the gateway failed: dial tcp", abortedAt},
		{"reported on the side", ""},
	} {
		i := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, `msg="`+want.message) })
		switch {
		case i < 0:
			t.Errorf("%q wasn't logged:\n%s", want.message, logs)
		case want.location == "" && strings.Contains(lines[i], "location="):
			t.Errorf("%q, which no Fail returned, has a location: %s", want.message, lines[i])
		case want.location != "" && !strings.Contains(lines[i], "location="+want.location):
			t.Errorf("%q was logged as %s, want location=%s", want.message, lines[i], want.location)
		}
	}
}

func TestFailingWithANilErrorIsAReportedServerError(t *testing.T) {
	var err error
	k, _ := kernel(func(*web.Request) *web.Response { return web.Fail(err) })

	var reported error
	k.Errors.Report = func(_ context.Context, err error) { reported = err }

	webtest.New(t, k).GetJSON("/").AssertStatus(http.StatusInternalServerError)

	if reported == nil || !strings.Contains(reported.Error(), "Fail") {
		t.Errorf("reported %v, want an error that names Fail", reported)
	}
}

func TestReportingNilDoesNothing(t *testing.T) {
	k, logs := kernel(func(r *web.Request) *web.Response {
		r.Report(nil)

		return web.Text("ok")
	})

	var reported []error
	k.Errors.Report = func(_ context.Context, err error) { reported = append(reported, err) }

	webtest.New(t, k).Get("/").AssertOK().AssertNothingReported()

	if len(reported) != 0 {
		t.Errorf("reported %v, want none", reported)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("logged an error for nil:\n%s", logs)
	}
}

func TestAVisitorWhoLeavesIsNotAServerError(t *testing.T) {
	started := make(chan struct{})
	k, logs := kernel(func(r *web.Request) *web.Response {
		close(started)
		<-r.Context().Done()

		// A query given the request's context fails this way once the
		// visitor has gone.
		return web.Fail(fmt.Errorf("loading the report: %w", r.Context().Err()))
	})
	k.Errors.Report = func(_ context.Context, err error) { t.Errorf("reported %v", err) }

	server := httptest.NewServer(k)
	ctx, leave := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/report", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-started
		leave()
	}()
	if _, err := http.DefaultClient.Do(request); !errors.Is(err, context.Canceled) {
		t.Fatalf("the request ended with %v, want it canceled", err)
	}
	server.Close()

	if !strings.Contains(logs.String(), `msg="GET /report 499"`) || strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the request log doesn't show a 499 without an error:\n%s", logs)
	}
}

func TestAVisitorWhoLeavesDuringTheBodyIsLogged499(t *testing.T) {
	router := routing.New()
	router.Get("/stream", func(r *web.Request) *web.Response {
		return web.Stream(func(w io.Writer) error {
			for {
				if _, err := io.WriteString(w, "line\n"); err != nil {
					return err
				}
			}
		})
	})
	router.Get("/events", func(r *web.Request) *web.Response {
		return web.Events(func(yield func(web.Event) bool) {
			if yield(web.Event{Data: "ready"}) {
				<-r.Context().Done()
			}
		})
	})
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	k, logs := kernel(handler)
	server := httptest.NewServer(k)

	for _, path := range []string{"/stream", "/events"} {
		res, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := res.Body.Read(make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	server.Close()

	for _, path := range []string{"/stream", "/events"} {
		if want := `msg="GET ` + path + ` 499"`; !strings.Contains(logs.String(), want) {
			t.Errorf("the request log doesn't show %s:\n%s", want, logs)
		}
	}
}

func TestARequestCutOffAtShutdownIsUnavailableAndNotReported(t *testing.T) {
	started := make(chan struct{})
	k, _ := kernel(func(r *web.Request) *web.Response {
		close(started)
		<-r.Context().Done()

		return web.Fail(fmt.Errorf("exporting: %w", r.Context().Err()))
	})
	k.Errors.Report = func(_ context.Context, err error) { t.Errorf("reported %v", err) }

	// The server cuts requests off this way at its shutdown deadline.
	requests, cutOff := context.WithCancelCause(context.Background())
	server := httptest.NewUnstartedServer(k)
	server.Config.BaseContext = func(net.Listener) context.Context { return requests }
	server.Start()
	defer server.Close()
	go func() {
		<-started
		cutOff(web.ErrShutdown)
	}()

	res, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", res.StatusCode)
	}
}

func TestAHandlerThatOutlivesItsTimeoutIsReportedOnce(t *testing.T) {
	answeredLate := make(chan struct{})
	router := routing.New()
	router.Get("/slow", func(r *web.Request) *web.Response {
		<-r.Context().Done()

		return web.Fail(r.Context().Err())
	}).Timeout(10 * time.Millisecond).Middleware(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		defer close(answeredLate)

		return next(r)
	}))
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}

	k, _ := kernel(handler)
	reported := make(chan error, 2)
	k.Errors.Report = func(_ context.Context, err error) { reported <- err }

	webtest.New(t, k).Get("/slow").AssertStatus(http.StatusServiceUnavailable)
	<-answeredLate

	close(reported)
	var statuses []int
	for err := range reported {
		statuses = append(statuses, web.StatusOf(err))
	}
	if diff := cmp.Diff([]int{http.StatusServiceUnavailable}, statuses); diff != "" {
		t.Errorf("reported statuses differ (-want +got):\n%s", diff)
	}
}

func TestOnlyServerErrorsWithACauseAreReported(t *testing.T) {
	refused := errors.New("dial tcp 10.0.0.9:443: connection refused")
	k, logs := kernel(func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/importing":
			return web.Fail(&web.Error{
				Status:  http.StatusServiceUnavailable,
				Message: "We're importing your data. Check back in a minute.",
				Header:  http.Header{"Retry-After": {"60"}},
			})
		case "/abort":
			return web.Abort(http.StatusServiceUnavailable)
		case "/abortf":
			return web.Abortf(http.StatusServiceUnavailable, "Down for %d minutes.", 5)
		case "/abortf-cause":
			return web.Abortf(http.StatusBadGateway, "The mail service is down: %w", refused)
		}

		return web.Fail(&web.Error{Status: http.StatusBadGateway, Err: refused})
	})
	var reported []string
	k.Errors.Report = func(_ context.Context, err error) { reported = append(reported, err.Error()) }
	c := webtest.New(t, k)

	c.Get("/importing").AssertStatus(http.StatusServiceUnavailable).AssertHeader("Retry-After", "60")
	c.Get("/abort").AssertStatus(http.StatusServiceUnavailable)
	c.Get("/abortf").AssertStatus(http.StatusServiceUnavailable)
	c.Get("/abortf-cause").AssertStatus(http.StatusBadGateway)
	c.Get("/cause").AssertStatus(http.StatusBadGateway)

	want := []string{
		"The mail service is down: dial tcp 10.0.0.9:443: connection refused",
		"Bad Gateway: dial tcp 10.0.0.9:443: connection refused",
	}
	if diff := cmp.Diff(want, reported); diff != "" {
		t.Errorf("reported errors differ (-want +got):\n%s", diff)
	}
	if got := strings.Count(logs.String(), "level=ERROR"); got != 2 {
		t.Errorf("logged %d errors, want 2:\n%s", got, logs)
	}
}

func TestAHandlerPastItsDeadlineCantChangeTheRequestThatAnswers(t *testing.T) {
	wroteLate := make(chan struct{})
	slow := web.Handler(func(r *web.Request) *web.Response {
		if r.URL.Path == "/fast" {
			r.SetSession(session.New("", nil))
			if err := r.ParseInput(); err != nil {
				return web.Fail(err)
			}

			return web.Text("in time")
		}

		<-r.Context().Done()
		r.SetSession(session.New("", nil))
		close(wroteLate)

		return web.Text("late")
	}).Through(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		limits := r.Limits()
		limits.Body = 8
		r.SetLimits(limits)

		return next(r)
	})).Within(10*time.Millisecond, errors.New("too slow"))

	sees := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		res := next(r)
		if r.URL.Path == "/slow" {
			<-wroteLate
		}

		return res.WithHeader("X-Session", fmt.Sprint(r.HasSession()))
	})
	c := client(t, slow.Through(sees)).WithHeader("Accept", "application/json")

	c.Get("/slow").AssertStatus(http.StatusServiceUnavailable).AssertHeader("X-Session", "false")
	c.Get("/fast").AssertOK().AssertHeader("X-Session", "true")
	c.Post("/fast", url.Values{"name": {"Taylor Otwell"}}).AssertStatus(http.StatusRequestEntityTooLarge)
}

func TestWithinIsolatesSessionMutationsAcrossTimeout(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	exited := make(chan struct{})

	var slowSession *session.Session
	var slowOrigID, slowOrigToken string
	withSession := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		s := session.New("", nil)
		s.Put("user.role", "member")
		r.SetSession(s)
		if r.URL.Path == "/slow" {
			slowSession = s
			slowOrigID = s.ID()
			slowOrigToken = s.Token()
		}

		res := next(r)
		role, _ := r.Session().Get("user.role").(string)
		return res.
			WithHeader("X-Role", role).
			WithHeader("X-Leaked", strconv.FormatBool(r.Session().Exists("leaked"))).
			WithHeader("X-Committed", strconv.FormatBool(r.Session().Exists("committed")))
	})

	slow := web.Handler(func(r *web.Request) *web.Response {
		defer close(exited)
		close(started)
		<-release

		r.Session().Put("user.role", "admin")
		r.Session().Put("leaked", true)
		r.Session().Flash("notice", "late")
		r.Session().Regenerate()
		return web.Text("slow")
	}).Within(5*time.Millisecond, errors.New("timed out"))

	fast := web.Handler(func(r *web.Request) *web.Response {
		r.Session().Put("user.role", "editor")
		r.Session().Put("committed", true)
		return web.Text("fast")
	}).Within(time.Second, errors.New("timed out"))

	h := web.Handler(func(r *web.Request) *web.Response {
		if r.URL.Path == "/slow" {
			return slow(r)
		}
		return fast(r)
	}).Through(withSession)

	c := client(t, h).WithHeader("Accept", "application/json")

	// Fast handlers finishing within the deadline commit session mutations back.
	c.Get("/fast").
		AssertOK().
		AssertHeader("X-Role", "editor").
		AssertHeader("X-Leaked", "false").
		AssertHeader("X-Committed", "true")

	// Timed-out handlers cannot mutate the session seen by the 503 response,
	// even if they keep writing to r.Session() after the 503 is returned.
	c.Get("/slow").
		AssertStatus(http.StatusServiceUnavailable).
		AssertHeader("X-Role", "member").
		AssertHeader("X-Leaked", "false").
		AssertHeader("X-Committed", "false")

	<-started
	close(release)
	<-exited

	if got, _ := slowSession.Get("user.role").(string); got != "member" {
		t.Errorf("post-timeout user.role = %q, want member", got)
	}
	if slowSession.Exists("leaked") || slowSession.Exists("notice") {
		t.Errorf("timed-out handler leaked keys into outer session")
	}
	if slowSession.ID() != slowOrigID || slowSession.Token() != slowOrigToken || len(slowSession.Destroyed()) != 0 {
		t.Errorf("timed-out handler regenerated/destroyed outer session")
	}
}

func TestWithinEnforcesTimeoutAfterClientDisconnects(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	exited := make(chan struct{})
	defer func() {
		close(release)
		<-exited
	}()

	k, _ := kernel(web.Handler(func(r *web.Request) *web.Response {
		defer close(exited)
		close(started)
		<-release

		return web.Text("late")
	}).Within(20*time.Millisecond, errors.New("too slow")))

	ctx, leave := context.WithCancel(t.Context())
	req := httptest.NewRequest(http.MethodGet, "/slow", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.ServeHTTP(httptest.NewRecorder(), req)
	}()

	<-started
	leave()

	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ServeHTTP did not return after the route timeout once the client disconnected")
	}
}

func TestBackgroundErrorWhileWithinFinishesDoesNotRace(t *testing.T) {
	var wg sync.WaitGroup
	var reported atomic.Int64

	inner := web.Handler(func(r *web.Request) *web.Response {
		r.SetSession(session.New("", nil))
		r.Background(func(ctx context.Context) error {
			panic("background panic")
		})

		return web.Text("ok")
	}).Within(time.Second, errors.New("too slow"))

	outer := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		r.Background(func(ctx context.Context) error {
			return errors.New("background failure")
		})

		return next(r)
	})

	k := &web.Kernel{
		Handler: inner.Through(outer),
		Logger:  slog.New(slog.DiscardHandler),
		Background: func(ctx context.Context, work func(ctx context.Context)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				work(ctx)
			}()
		},
		Errors: web.Errors{
			Report: func(ctx context.Context, err error) {
				if r, ok := ctx.(*web.Request); ok {
					_ = r.ID()
					_ = r.Route()
				}
				reported.Add(1)
			},
		},
	}

	c := webtest.New(t, k)
	const iterations = 50
	for range iterations {
		c.Get("/").AssertOK()
	}
	wg.Wait()

	if got := reported.Load(); got != 2*iterations {
		t.Errorf("reported %d background errors, want %d", got, 2*iterations)
	}
}

func TestAnHTTPErrorsCauseIsLoggedAndNotShown(t *testing.T) {
	k, logs := kernel(func(r *web.Request) *web.Response {
		if r.URL.Path == "/missing" {
			return web.Fail(&web.Error{Status: http.StatusNotFound, Err: errors.New("sql: no rows in result set")})
		}

		return web.Fail(&web.Error{Status: http.StatusBadGateway, Err: errors.New("dial tcp 10.0.0.9:443: connection refused")})
	})
	c := webtest.New(t, k)

	c.GetJSON("/").AssertStatus(http.StatusBadGateway).AssertJSON(map[string]any{"message": "Server Error"})
	c.GetJSON("/missing").AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})

	if !strings.Contains(logs.String(), `msg="Bad Gateway: dial tcp 10.0.0.9:443: connection refused"`) {
		t.Errorf("the log doesn't show the cause:\n%s", logs)
	}
}

func TestAPanicIsLoggedWithItsStack(t *testing.T) {
	k, logs := kernel(func(*web.Request) *web.Response { panic("boom") })

	webtest.New(t, k).Get("/").AssertStatus(http.StatusInternalServerError).AssertDontSee("boom")

	if !strings.Contains(logs.String(), `msg="panic: boom"`) || !strings.Contains(logs.String(), "web_test.go") {
		t.Errorf("the log doesn't show where the panic happened:\n%s", logs)
	}
}

type diskFull struct{}

func (diskFull) Error() string { return "the disk is full" }

func TestDebugModeShowsServerErrors(t *testing.T) {
	router := routing.New()
	router.Get("/orders/{order}", func(r *web.Request) *web.Response {
		switch r.PathValue("order") {
		case "7":
			panic("boom")
		case "9":
			regexp.MustCompile(r.URL.Query().Get("pattern"))
		case "10":
			return web.View("orders.missing", nil)
		}

		return web.Fail(fmt.Errorf("shipping order %s: %w", r.PathValue("order"), diskFull{}))
	})
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	k, _ := kernel(handler)
	k.Config = config.Default()
	k.Config.App.Debug = true

	c := webtest.New(t, k).WithHeader("Authorization", "Bearer secret-token")
	res := c.GetJSON("/orders/7").AssertStatus(http.StatusInternalServerError)

	res.AssertJSONPath("message", "panic: boom").AssertJSONPath("error", "*web.PanicError")
	if !strings.Contains(res.Body, "web_test.go") {
		t.Errorf("the trace doesn't name this file:\n%s", res.Body)
	}

	c.Get("/orders/7").AssertStatus(http.StatusInternalServerError).
		AssertSee("*web.PanicError</h1>").
		AssertSee("panic: boom</p>").
		AssertSee("<h2 class=\"text-lg font-semibold\">Panic location</h2>").
		AssertSee("<span>web_test.go:").
		AssertSee(`panic("boom")`).
		AssertSee("/orders/{order}").
		AssertDontSee("secret-token")

	// The page names the error's type beneath its fmt.Errorf context,
	// and shows where the handler failed with it.
	c.GetJSON("/orders/8").AssertJSONPath("error", "web_test.diskFull")
	c.Get("/orders/8").AssertStatus(http.StatusInternalServerError).
		AssertSee("web_test.diskFull</h1>").
		AssertSee("shipping order 8: the disk is full</p>").
		AssertSee("<h2 class=\"text-lg font-semibold\">Caller location</h2>").
		AssertSee("return web.Fail(fmt.Errorf(").
		AssertSee("<li>the disk is full</li>")

	// A panic in a library also shows the application's call into it.
	c.Get("/orders/9?pattern=(").AssertStatus(http.StatusInternalServerError).
		AssertSeeInOrder("Panic location", "regexp.go:", "Application frame", "<span>web_test.go:", "regexp.MustCompile(r.URL.Query()")

	// A view that fails after the handler returns shows where the handler
	// returned it.
	c.Get("/orders/10").AssertStatus(http.StatusInternalServerError).
		AssertSeeInOrder("Caller location", "<span>web_test.go:", `return web.View("orders.missing", nil)`)
}

func TestClientErrorsAreShownAndNotReported(t *testing.T) {
	k, _ := kernel(func(*web.Request) *web.Response {
		return web.Fail(&web.Error{Status: http.StatusPaymentRequired, Message: "Upgrade <now>.", Header: http.Header{"X-Plan": {"free"}}})
	})
	k.Errors.Report = func(_ context.Context, err error) { t.Errorf("reported %v", err) }

	c := webtest.New(t, k)
	c.GetJSON("/").AssertStatus(http.StatusPaymentRequired).AssertJSON(map[string]any{"message": "Upgrade <now>."})
	// A page shows the status's reason phrase.
	c.Get("/").
		AssertStatus(http.StatusPaymentRequired).
		AssertHeader("Content-Type", "text/html; charset=utf-8").
		AssertHeader("X-Plan", "free").
		AssertSee("<title>402 Payment Required</title>").
		AssertDontSee("Upgrade")
}

type teapot struct{}

func (teapot) Error() string   { return "short and stout" }
func (teapot) StatusCode() int { return http.StatusTeapot }

func TestAnErrorChoosesItsStatusAndVisitorsSeeOnlyItsMessage(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		if r.URL.Path == "/forbidden" {
			return web.Fail(fmt.Errorf("deleting project 7 for tenant acme: %w", &web.Error{Status: http.StatusForbidden, Message: "Only the owner may delete it."}))
		}

		return web.Fail(fmt.Errorf("brewing order 7: %w", teapot{}))
	})

	c.GetJSON("/").AssertStatus(http.StatusTeapot).AssertJSON(map[string]any{"message": "short and stout"})
	c.Get("/").AssertStatus(http.StatusTeapot).AssertSee("I'm a teapot").AssertDontSee("short and stout")
	c.GetJSON("/forbidden").AssertForbidden().AssertJSON(map[string]any{"message": "Only the owner may delete it."})
	// A 403's page shows the message, which can explain why access was
	// refused.
	c.Get("/forbidden").AssertForbidden().AssertSee("Only the owner may delete it.").AssertDontSee("tenant acme")
}

func TestErrorHooksRenderAndWrapResponses(t *testing.T) {
	k, _ := kernel(func(r *web.Request) *web.Response {
		type params struct {
			Status int `json:"status"`
		}
		q, _ := r.Query[params]()

		return web.Abort(q.Status)
	})
	k.Errors.Render = func(_ *web.Request, err error) *web.Response {
		if web.StatusOf(err) == http.StatusGone {
			return web.Text("It left.").WithStatus(http.StatusGone)
		}

		return nil
	}
	k.Errors.Respond = func(_ *web.Request, res *web.Response, _ error) *web.Response {
		return res.WithHeader("X-Error", "yes")
	}
	c := webtest.New(t, k)

	c.Get("/?status=410").AssertStatus(http.StatusGone).AssertHeader("X-Error", "yes").AssertSee("It left.")
	c.Get("/?status=404").AssertNotFound().AssertHeader("X-Error", "yes").AssertSee("Not Found")
}

func TestRequestIDIsKeptOrMade(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		return web.Text(r.ID() + " " + web.RequestID(r.Context()))
	})

	c.WithHeader("X-Request-Id", "edge-1.a:b_c").Get("/").
		AssertHeader("X-Request-Id", "edge-1.a:b_c").
		AssertSee("edge-1.a:b_c edge-1.a:b_c")

	// An ID with a space could forge a log line, so it is replaced.
	res := c.WithHeader("X-Request-Id", "forged id").Get("/")
	if id := res.Header.Get("X-Request-Id"); len(id) != 32 || strings.Contains(id, " ") {
		t.Errorf("request ID is %q, want 32 hex digits", id)
	}
}

func TestTheRequestIDStaysAtTheTopOfAGroupedLogger(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(web.LogHandler(slog.NewJSONHandler(&logs, nil))).With("service", "shop").WithGroup("billing")
	r := web.NewRequest(httptest.NewRequest(http.MethodGet, "/", nil))

	logger.InfoContext(r.Context(), "Charged.", "amount", 5)

	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	delete(line, "time")
	want := map[string]any{"level": "INFO", "msg": "Charged.", "service": "shop", "request_id": r.ID(), "billing": map[string]any{"amount": float64(5)}}
	if diff := cmp.Diff(want, line); diff != "" {
		t.Errorf("log line differs (-want +got):\n%s", diff)
	}
}

func TestFlashWithoutASessionIsDroppedWithAWarning(t *testing.T) {
	saved := web.Handler(func(*web.Request) *web.Response {
		return web.Redirect("/cart").With("status", "Saved.")
	})
	passThrough := func(next http.Handler) http.Handler { return next }

	for name, handler := range map[string]web.Handler{
		"handler":             saved,
		"standard middleware": saved.Through(web.WrapMiddleware(passThrough)),
	} {
		k, logs := kernel(handler)
		webtest.New(t, k).WithoutRedirects().Get("/").AssertRedirect("/cart")

		if got := strings.Count(logs.String(), "level=WARN"); got != 1 || !strings.Contains(logs.String(), "StartSession") {
			t.Errorf("%s: want one warning that names StartSession:\n%s", name, logs)
		}
	}
}

func TestCookiesArriveUnescaped(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		theme, err := r.Cookie("theme")
		if err != nil {
			return web.Fail(err)
		}
		_, missing := r.Cookie("nope")

		return web.Text(fmt.Sprintf("%s %d %v", theme.Value, len(r.Cookies()), missing))
	})

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: "theme", Value: "dark%3B%20mode"})
	request.AddCookie(&http.Cookie{Name: "locale", Value: "fr"})
	c.Do(request).AssertSee("dark; mode 2 " + http.ErrNoCookie.Error())
}

func TestACookieTooLargeForBrowsersFailsUntilProduction(t *testing.T) {
	// Browsers keep a cookie whose name, =, and value fit in 4096 bytes.
	fits := strings.Repeat("x", 4096-len("preferences="))

	for _, test := range []struct {
		env      config.Environment
		value    string
		status   int
		reported bool
	}{
		{config.Testing, fits, http.StatusNoContent, false},
		{config.Testing, fits + "x", http.StatusInternalServerError, true},
		{config.Production, fits + "x", http.StatusNoContent, true},
	} {
		k, _ := kernel(func(*web.Request) *web.Response {
			return web.NoContent().WithCookie(&http.Cookie{Name: "preferences", Value: test.value})
		})
		k.Config = config.Default()
		k.Config.App.Env = test.env
		var reported error
		k.Errors.Report = func(_ context.Context, err error) { reported = err }

		res := webtest.New(t, k).Get("/")

		if res.Status != test.status {
			t.Errorf("%s with a %d-byte value: the status is %d, want %d", test.env, len(test.value), res.Status, test.status)
		}
		if sent := res.Header.Get("Set-Cookie") != ""; sent != (test.status == http.StatusNoContent) {
			t.Errorf("%s with a %d-byte value: the cookie was sent: %t", test.env, len(test.value), sent)
		}
		if got := reported != nil && strings.Contains(reported.Error(), "preferences cookie"); got != test.reported {
			t.Errorf("%s with a %d-byte value: reported %v, want a report that names the cookie: %t", test.env, len(test.value), reported, test.reported)
		}
	}
}

func TestHealthCheckSkipsTheHandler(t *testing.T) {
	k, logs := kernel(func(*web.Request) *web.Response { return web.Text("handled") })
	k.Config = config.Default()
	k.Config.App.Env = config.Local
	k.Health = "/up"
	c := webtest.New(t, k)

	c.Get("/up").AssertOK().AssertSee("Application up")
	c.Post("/up", nil).AssertSee("handled")

	if !strings.Contains(logs.String(), `level=DEBUG msg="GET /up 200"`) || !strings.Contains(logs.String(), `level=INFO msg="POST /up 200"`) {
		t.Errorf("unexpected request log:\n%s", logs)
	}
}

func TestRequestsAreLoggedQuietlyOutsideLocalDevelopment(t *testing.T) {
	for _, test := range []struct {
		env   config.Environment
		level string
	}{
		{config.Local, "INFO"},
		{config.Staging, "DEBUG"},
		{config.Production, "DEBUG"},
	} {
		k, logs := kernel(func(*web.Request) *web.Response { return web.Text("handled") })
		k.Config = config.Default()
		k.Config.App.Env = test.env

		webtest.New(t, k).Get("/users/7").AssertOK()

		if want := "level=" + test.level + ` msg="GET /users/7 200"`; !strings.Contains(logs.String(), want) {
			t.Errorf("%s: the request log doesn't contain %s:\n%s", test.env, want, logs)
		}
	}
}

func TestTrailingSlashesAreTrimmedExceptOnPublicDirectories(t *testing.T) {
	public := t.TempDir()
	if err := os.Mkdir(filepath.Join(public, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	k, _ := kernel(func(r *web.Request) *web.Response { return web.Text(r.URL.EscapedPath()) })
	k.Public = public
	c := webtest.New(t, k)

	for path, want := range map[string]string{"/users/": "/users", "/users//": "/users", "/": "/", "/docs/": "/docs/", "/users/a%2F/": "/users/a%2F"} {
		if got := c.Get(path).Body; got != want {
			t.Errorf("%s was routed as %s, want %s", path, got, want)
		}
	}
}

func TestForwardedHeadersCountOnlyFromTrustedProxies(t *testing.T) {
	describe := func(r *web.Request) *web.Response {
		return web.Text(fmt.Sprintf("%s %s %q", r.IP(), r.Root(), r.Header.Get("X-Forwarded-For")))
	}
	forwarded := func(c *webtest.Client) *webtest.Response {
		request := httptest.NewRequest(http.MethodGet, "http://internal.test/", nil)
		request.RemoteAddr = "10.0.0.5:4000"
		request.Header.Set("X-Forwarded-For", "203.0.113.9, 198.51.100.7, 10.0.0.2")
		request.Header.Set("X-Forwarded-Proto", "https, http")
		request.Header.Set("X-Forwarded-Host", "shop.example.com")

		return c.Do(request)
	}

	untrusting, _ := kernel(describe)
	forwarded(webtest.New(t, untrusting)).AssertSee(`10.0.0.5 http://internal.test ""`)

	// The visitor is the last address that isn't one of our proxies, since
	// anything to its left is the visitor's own claim.
	trusting, _ := kernel(describe)
	proxies, err := web.ParseProxies("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	trusting.Proxies = proxies
	forwarded(webtest.New(t, trusting)).AssertSee(`198.51.100.7 https://shop.example.com "203.0.113.9, 198.51.100.7, 10.0.0.2"`)

	// "*" trusts only the calling proxy, so the visitor can't pick its
	// address by sending X-Forwarded-For itself.
	anyProxy, _ := kernel(describe)
	anyProxy.Proxies, _ = web.ParseProxies("*")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.RemoteAddr = "10.0.0.5:4000"
	request.Header.Set("X-Forwarded-For", "198.51.100.9, 203.0.113.7, 10.0.0.5")
	webtest.New(t, anyProxy).Do(request).AssertSee(`203.0.113.7 `)

	if _, err := web.ParseProxies("10.0.0.0/8", "not-an-address"); err == nil {
		t.Error("ParseProxies accepted not-an-address")
	}
}

func TestAHostThatCouldMisleadURLGenerationIsReplaced(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response { return web.Text(r.Root()) })

	for host, want := range map[string]string{
		"example.com:8080":      "http://example.com:8080",
		"[::1]:8000":            "http://[::1]:8000",
		"example.com:@evil.com": "http://localhost",
		"example.com:123456":    "http://localhost",
		"exa mple.com":          "http://localhost",
	} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Host = host
		if got := c.Do(request).Body; got != want {
			t.Errorf("host %q gives the root %s, want %s", host, got, want)
		}
	}
}

func TestBindReadsOnlyTheBodyAndNestsFormFields(t *testing.T) {
	type payload struct {
		Page int    `json:"page"`
		Name string `json:"name"`
		User struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		} `json:"user"`
		Tags []string `json:"tags"`
	}
	c := client(t, func(r *web.Request) *web.Response {
		got, err := r.Bind[payload]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(got)
	})

	// Query parameters never bleed into body binding.
	c.PostJSON("/?page=2&name=query", map[string]any{"name": "body", "user": map[string]any{"age": 30}}).
		AssertJSON(map[string]any{"page": 0, "name": "body", "user": map[string]any{"name": "", "age": 30}, "tags": []string{}})

	c.Post("/?page=2", url.Values{"user[name]": {"Taylor"}, "tags[]": {"go", "php"}}).
		AssertJSON(map[string]any{"page": 0, "name": "", "user": map[string]any{"name": "Taylor", "age": 0}, "tags": []string{"go", "php"}})

	// A field without a name has nowhere to go.
	c.PostBody("/?=query&page=2", "application/x-www-form-urlencoded", []byte("=body&name=Taylor")).
		AssertOK().
		AssertJSON(map[string]any{"page": 0, "name": "Taylor"})

	// Rows 0 to n-1 are a list in index order, even past row 9 and at any
	// depth. Rows with a gap keep their keys, so errors name the rows sent.
	type nestedForm struct {
		Items []struct {
			Qty string `json:"qty"`
		} `json:"items"`
		Lines []struct {
			Tags []string `json:"tags"`
		} `json:"lines"`
		Gaps  map[string]string `json:"gaps"`
		Named map[string]string `json:"named"`
	}
	nestedClient := client(t, func(r *web.Request) *web.Response {
		got, err := r.Bind[nestedForm]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(got)
	})
	rows := url.Values{"lines[0][tags][0]": {"a"}, "lines[0][tags][1]": {"b"}, "gaps[0]": {"x"}, "gaps[2]": {"z"}, "named[a]": {"1"}}
	for i := range 11 {
		rows.Set(fmt.Sprintf("items[%d][qty]", i), strconv.Itoa(i))
	}
	items := make([]any, 11)
	for i := range items {
		items[i] = map[string]any{"qty": strconv.Itoa(i)}
	}
	nestedClient.Post("/", rows).AssertExactJSON(map[string]any{
		"items": items,
		"lines": []any{map[string]any{"tags": []string{"a", "b"}}},
		"gaps":  map[string]any{"0": "x", "2": "z"},
		"named": map[string]any{"a": "1"},
	})
}

func TestJSONIntegersPast2To53StayExact(t *testing.T) {
	type payload struct {
		ID    int64   `json:"id"`
		IDs   []int64 `json:"ids"`
		Price float64 `json:"price"`
		Big   float64 `json:"big"`
	}
	c := client(t, func(r *web.Request) *web.Response {
		got, err := r.Bind[payload]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(got)
	})

	body := `{"id": 9007199254740993, "ids": [-9007199254740993, 9007199254740992], "price": 9.5, "big": 1e30}`
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")

	got := c.Do(request).AssertOK().JSON[payload]()
	want := payload{ID: 9007199254740993, IDs: []int64{-9007199254740993, 9007199254740992}, Price: 9.5, Big: 1e30}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("input differs (-want +got):\n%s", diff)
	}
}

func TestRequestURLHelpers(t *testing.T) {
	var r *web.Request
	c := client(t, func(request *web.Request) *web.Response {
		r = request
		return nil
	})
	c.Get("/?q=shoes").AssertNoContent()

	checks := map[string]bool{
		`!IsSecure()`:              !r.IsSecure(),
		`Is("/")`:                  r.Is("/"),
		`FullURL()`:                r.FullURL() == "http://example.com/?q=shoes",
		`FullURLWithoutQuery("q")`: r.FullURLWithoutQuery("q") == "http://example.com/",
	}
	for check, ok := range checks {
		if !ok {
			t.Errorf("%s is wrong", check)
		}
	}
}

func TestLiteralDotFieldsDoNotMatchNestedStructFields(t *testing.T) {
	type payload struct {
		User struct {
			Role   string      `json:"role"`
			Name   string      `json:"name"`
			Avatar *web.Upload `json:"avatar"`
		} `json:"user"`
	}
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Bind[payload]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{
			"role":   form.User.Role,
			"name":   form.User.Name,
			"avatar": form.User.Avatar.Name,
		})
	})

	// Literal dotted field names like user.role or user.avatar never answer
	// for nested struct fields user[role] / user[avatar].
	c.Upload("/", url.Values{"user.role": {"admin"}, "user[role]": {"member"}, "user.name": {"Taylor"}},
		webtest.File{Field: "user.avatar", Name: "shell.php", Content: []byte("<?php")},
		webtest.File{Field: "user[avatar]", Name: "me.txt", Content: []byte("me")},
	).AssertOK().AssertExactJSON(map[string]any{
		"role":   "member",
		"name":   "",
		"avatar": "me.txt",
	})
}

func TestTransformCleansQueryAndBodySeparately(t *testing.T) {
	type queryParams struct {
		Q string `json:"q"`
	}
	type bodyParams struct {
		Names    []string `json:"names"`
		Password string   `json:"password"`
	}
	handler := web.Handler(func(r *web.Request) *web.Response {
		q, err := r.Query[queryParams]()
		if err != nil {
			return web.Fail(err)
		}
		b, err := r.Bind[bodyParams]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{"q": q.Q, "names": b.Names, "password": b.Password})
	}).Through(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		r.Transform(func(key string, value any) any {
			if text, ok := value.(string); ok && key != "password" {
				return strings.TrimSpace(text)
			}

			return value
		})

		return next(r)
	}))

	client(t, handler).PostJSON("/?q=+shoes+", map[string]any{"names": []string{" a ", "b "}, "password": " secret "}).
		AssertJSON(map[string]any{"q": "shoes", "names": []string{"a", "b"}, "password": " secret "})
}

func TestATransformAddedWithinATimeoutKeepsTheEarlierTransforms(t *testing.T) {
	type params struct {
		Email string `json:"email"`
	}
	lowercase := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		r.Transform(func(key string, value any) any {
			if text, ok := value.(string); ok && key == "email" {
				return strings.ToLower(text)
			}

			return value
		})

		return next(r)
	})
	route := web.Handler(func(r *web.Request) *web.Response {
		return web.Text("ok")
	}).Through(lowercase).Within(time.Second, errors.New("too slow"))
	readsTheQueryAfterwards := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		res := next(r)
		query, err := r.Query[params]()
		if err != nil {
			return web.Fail(err)
		}

		return res.WithHeader("X-Email", query.Email)
	})

	client(t, route.Through(middleware.TrimStrings{}, readsTheQueryAfterwards)).
		Get("/?email=+Taylor@Laravel.com+").
		AssertOK().
		AssertHeader("X-Email", "taylor@laravel.com")

	// Zero transforms before Within, one added inside, one added afterwards.
	addsSuffixAfterwards := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		res := next(r)
		r.Transform(func(key string, value any) any {
			if text, ok := value.(string); ok && key == "email" {
				return text + "!"
			}

			return value
		})
		query, err := r.Query[params]()
		if err != nil {
			return web.Fail(err)
		}

		return res.WithHeader("X-Email", query.Email)
	})
	client(t, route.Through(addsSuffixAfterwards)).
		Get("/?email=Taylor@Laravel.com").
		AssertOK().
		AssertHeader("X-Email", "taylor@laravel.com!")

	// A timed-out handler adding a transform (both within the inline slots
	// and past the overflow threshold) cannot race with or leak into the
	// outer request's transforms.
	for _, beforeCount := range []int{1, 3} {
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		slow := web.Handler(func(r *web.Request) *web.Response {
			defer close(done)
			close(started)
			<-release
			r.Transform(func(key string, value any) any {
				if text, ok := value.(string); ok && key == "email" {
					return "leaked:" + text
				}

				return value
			})

			return web.Text("late")
		}).Within(10*time.Millisecond, errors.New("too slow"))

		var before []web.Middleware
		for range beforeCount {
			before = append(before, middleware.TrimStrings{})
		}
		outer := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			res := next(r)
			<-started
			close(release)
			r.Transform(func(key string, value any) any {
				if text, ok := value.(string); ok && key == "email" {
					return strings.ToLower(text)
				}

				return value
			})
			query, err := r.Query[params]()
			if err != nil {
				return web.Fail(err)
			}

			return res.WithHeader("X-Email", query.Email)
		})

		client(t, slow.Through(append(before, outer)...)).
			Get("/?email=+Taylor@Laravel.com+").
			AssertStatus(http.StatusServiceUnavailable).
			AssertHeader("X-Email", "taylor@laravel.com")
		<-done
	}
}

func TestTheQueryStringIsCleanedAndIgnoresTheBody(t *testing.T) {
	type params struct {
		Q      string `json:"q"`
		Filter struct {
			Author string `json:"author"`
		} `json:"filter"`
	}
	handler := web.Handler(func(r *web.Request) *web.Response {
		q, err := r.Query[params]()
		if err != nil {
			return web.Fail(err)
		}

		return web.Text(fmt.Sprintf("q=%q author=%q", q.Q, q.Filter.Author))
	}).Through(middleware.TrimStrings{})

	// Query reads only the query string and ignores the body's q.
	client(t, handler).Post("/?q=+shoes+&filter[author]=+Taylor+", url.Values{"q": {"boots"}}).
		AssertSee(`q="shoes" author="Taylor"`)
}

func TestMalformedBodiesAreBadRequests(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return nil
	})

	malformed := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":`))
	malformed.Header.Set("Content-Type", "application/json")
	malformed.Header.Set("Accept", "application/json")
	c.Do(malformed).AssertStatus(http.StatusBadRequest).AssertJSON(map[string]any{"message": "The request body is not valid JSON."})
}

func TestBindDecodesInputAndNamesInvalidFields(t *testing.T) {
	type address struct {
		City string `json:"city"`
	}
	type form struct {
		Name    string   `json:"name"`
		Age     int      `json:"age"`
		Admin   bool     `json:"admin"`
		Score   float64  `json:"score"`
		Tags    []string `json:"tags"`
		Address address  `json:"address"`
		Nick    *string  `json:"nick"`
		Skipped string   `json:"-"`
	}
	handler := func(r *web.Request) *web.Response {
		input, err := r.Bind[form]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(input)
	}
	c := client(t, handler)

	// A form's values are all strings, and bind to the fields' types.
	c.WithHeader("Accept", "application/json").Post("/", url.Values{
		"name": {"Taylor"}, "age": {"38"}, "admin": {"1"}, "score": {"9.5"}, "tags[]": {"go", "php"}, "address[city]": {"Little Rock"},
	}).AssertOK().AssertJSON(form{Name: "Taylor", Age: 38, Admin: true, Score: 9.5, Tags: []string{"go", "php"}, Address: address{City: "Little Rock"}})

	res := c.PostJSON("/", map[string]any{"name": 7, "age": "old", "address": map[string]any{"city": []int{1}}})
	res.AssertInvalid("name", "age", "address.city")
	type errorBody struct {
		Errors map[string][]string `json:"errors"`
	}
	body := res.JSON[errorBody]()
	if got := body.Errors["age"]; len(got) != 1 || got[0] != "The age field must be an integer." {
		t.Errorf("age's errors are %q", got)
	}
}

// bindErrors binds a form to dst and returns the errors by field, or nil when
// it binds.
func bindErrors(t *testing.T, dst any, form url.Values, files ...webtest.File) map[string][]string {
	t.Helper()

	c := client(t, func(r *web.Request) *web.Response {
		if err := r.BindInto(dst); err != nil {
			return web.Fail(err)
		}

		return nil
	}).WithHeader("Accept", "application/json")

	type errorBody struct {
		Errors map[string][]string `json:"errors"`
	}
	var body errorBody
	if res := c.Upload("/", form, files...); res.Status != http.StatusNoContent {
		body = res.JSON[errorBody]()
	}

	return body.Errors
}

func TestBindNamesTheRowThatAFormSent(t *testing.T) {
	var form struct {
		Items []struct {
			Quantity int `json:"quantity"`
		} `json:"items"`
	}

	got := bindErrors(t, &form, url.Values{"items[0][quantity]": {"1"}, "items[2][quantity]": {"abc"}})
	want := map[string][]string{"items.2.quantity": {"The items.2.quantity field must be an integer."}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

func TestBindReportsATimeItCantReadAsAnInvalidDate(t *testing.T) {
	var form struct {
		StartsAt time.Time  `json:"starts_at"`
		EndsAt   *time.Time `json:"ends_at"`
		DueOn    date.Date  `json:"due_on"`
		IP       netip.Addr `json:"ip"`
	}

	got := bindErrors(t, &form, url.Values{"starts_at": {"next tuesday"}, "ends_at": {"2030-01-01T21:00"}, "due_on": {"2030-02-30"}, "ip": {"300.1.1.1"}})
	want := map[string][]string{
		"starts_at": {"The starts at field must be a valid date."},
		"ends_at":   {"The ends at field must be a valid date."},
		"due_on":    {"The due on field must be a valid date."},
		"ip":        {"The ip field must be a valid IP address."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

func TestBindRejectsTextForAFileAndAFileForText(t *testing.T) {
	var form struct {
		Name   string        `json:"name"`
		Avatar *web.Upload   `json:"avatar"`
		Photos []*web.Upload `json:"photos"`
	}

	got := bindErrors(t, &form, url.Values{"avatar": {"abc"}, "photos[]": {"a", "b"}}, webtest.File{Field: "name", Name: "name.txt"})
	want := map[string][]string{
		"name":   {"The name field must be a string."},
		"avatar": {"The avatar field must be a file."},
		"photos": {"The photos field must be a file."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}

	// A browser sends a file input left empty as a part without a file
	// name, which is no file and no value.
	if got := bindErrors(t, &form, nil, webtest.File{Field: "avatar"}, webtest.File{Field: "photos[]"}); got != nil {
		t.Errorf("empty file inputs gave the errors %v", got)
	}
}

func TestAFieldOfAnyTypeHoldsTheUploadsInsideIt(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		var form struct {
			Meta    any                       `json:"meta"`
			Details validation.Sometimes[any] `json:"details"`
		}
		if err := r.BindInto(&form); err != nil {
			return web.Fail(err)
		}
		meta := form.Meta.(map[string]any)
		details := form.Details.Value.(map[string]any)

		return web.JSON(map[string]any{
			"caption": meta["caption"],
			"cover":   meta["cover"].(*web.Upload).Name,
			"proof":   details["proof"].(*web.Upload).Name,
		})
	})

	// Validation sees the uploads in the input, so the field holds them too.
	c.Upload("/", url.Values{"meta[caption]": {"Lakeside"}},
		webtest.File{Field: "meta[cover]", Name: "cover.png", Content: []byte("cover")},
		webtest.File{Field: "details[proof]", Name: "proof.pdf", Content: []byte("proof")},
	).AssertOK().AssertExactJSON(map[string]any{"caption": "Lakeside", "cover": "cover.png", "proof": "proof.pdf"})
}

func TestBindRejectsNumbersThatArentFinite(t *testing.T) {
	var form struct {
		Price float64 `json:"price"`
		Rate  float64 `json:"rate"`
		Tax   float32 `json:"tax"`
	}

	got := bindErrors(t, &form, url.Values{"price": {"NaN"}, "rate": {"-Infinity"}, "tax": {"1e300"}})
	want := map[string][]string{
		"price": {"The price field must be a number."},
		"rate":  {"The rate field must be a number."},
		"tax":   {"The tax field must be a number."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

func TestBodyAndFieldLimits(t *testing.T) {
	handler := web.Handler(func(r *web.Request) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	}).Through(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		// Middleware sets the limit after the kernel has wrapped the body.
		limits := r.Limits()
		limits.Body, limits.Uploads, limits.Fields, limits.Files = 64, 1024, 2, 1
		r.SetLimits(limits)

		return next(r)
	}))
	c := client(t, handler).WithHeader("Accept", "application/json")

	c.Post("/", url.Values{"a": {"1"}, "b": {"2"}}).AssertOK()
	c.Post("/", url.Values{"a": {"1"}, "b": {"2"}, "c": {"3"}}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
	c.Post("/", url.Values{"a": {strings.Repeat("x", 64)}}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})

	// A multipart body is held to the larger upload limit.
	c.Upload("/", nil, webtest.File{Field: "a", Name: "a.txt", Content: bytes.Repeat([]byte("x"), 1024)}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
	c.Upload("/", nil, webtest.File{Field: "a", Name: "a.txt", Content: bytes.Repeat([]byte("x"), 512)}).AssertOK()
	// A form's text fields share the body limit, since they are held in
	// memory.
	c.Upload("/", url.Values{"bio": {strings.Repeat("x", 65)}}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
	c.Upload("/", nil, webtest.File{Field: "a", Name: "a.txt"}, webtest.File{Field: "b", Name: "b.txt"}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
}

func TestDeeplyNestedBracketKeysAreDropped(t *testing.T) {
	type payload struct {
		OK       any    `json:"ok"`
		Deep     any    `json:"deep"`
		Empty    any    `json:"empty"`
		Name     string `json:"name"`
		FileOK   any    `json:"file_ok"`
		FileDeep any    `json:"file_deep"`
	}
	c := client(t, web.Handler(func(r *web.Request) *web.Response {
		var got payload
		var err error
		if r.Method == http.MethodGet {
			got, err = r.Query[payload]()
		} else {
			got, err = r.Bind[payload]()
		}
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{
			"ok":         got.OK != nil,
			"deep":       got.Deep != nil,
			"empty_deep": got.Empty != nil,
			"name":       got.Name,
			"file_ok":    got.FileOK != nil,
			"file_deep":  got.FileDeep != nil,
		})
	}).Through(middleware.TrimStrings{}))

	allowedKey := "ok" + strings.Repeat("[a]", 64)
	deepKey := "deep" + strings.Repeat("[a]", 65)
	emptyDeepKey := "empty" + strings.Repeat("[]", 65)

	// Form body keeps keys up to 64 bracket levels and drops deeper ones.
	c.Post("/", url.Values{
		allowedKey:   {"1"},
		deepKey:      {"1"},
		emptyDeepKey: {"1"},
		"name":       {" Taylor "},
	}).AssertOK().AssertJSON(map[string]any{
		"ok":         true,
		"deep":       false,
		"empty_deep": false,
		"name":       "Taylor",
		"file_ok":    false,
		"file_deep":  false,
	})

	// Query string applies the same nesting cap.
	c.Get("/?" + url.Values{allowedKey: {"1"}, deepKey: {"1"}, "name": {" Taylor "}}.Encode()).
		AssertOK().AssertJSON(map[string]any{
		"ok":         true,
		"deep":       false,
		"empty_deep": false,
		"name":       "Taylor",
		"file_ok":    false,
		"file_deep":  false,
	})

	// Multipart text and file fields apply the same nesting cap.
	c.Upload("/", url.Values{allowedKey: {"1"}, deepKey: {"1"}, "name": {" Taylor "}},
		webtest.File{Field: "file_ok" + strings.Repeat("[a]", 64), Name: "ok.txt", Content: []byte("ok")},
		webtest.File{Field: "file_deep" + strings.Repeat("[a]", 65), Name: "deep.txt", Content: []byte("deep")},
	).AssertOK().AssertJSON(map[string]any{
		"ok":         true,
		"deep":       false,
		"empty_deep": false,
		"name":       "Taylor",
		"file_ok":    true,
		"file_deep":  false,
	})
}

func TestJSONAndQueryInputLimits(t *testing.T) {
	handler := web.Handler(func(r *web.Request) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	}).Through(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		limits := r.Limits()
		limits.Fields = 2
		r.SetLimits(limits)

		return next(r)
	}))
	c := client(t, handler).WithHeader("Accept", "application/json")

	// JSON bodies enforce Limits.Fields on object members and array elements.
	c.PostJSON("/", map[string]any{"a": 1, "b": 2}).AssertOK()
	c.PostJSON("/", map[string]any{"a": 1, "b": 2, "c": 3}).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
	c.PostBody("/", "application/json", []byte(`{"tags":[1,2]}`)).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})
	c.PostBody("/", "application/json", []byte(`{"a":[[],[]]}`)).
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})

	// Query strings enforce Limits.Fields too.
	c.Get("/?a=1&b=2").AssertOK()
	c.Get("/?a=1&b=2&c=3").
		AssertStatus(http.StatusRequestEntityTooLarge).
		AssertJSON(map[string]any{"message": "The POST data is too large."})

	// JSON bodies reject nesting deeper than 64 levels before decoding.
	deep := client(t, web.Handler(func(r *web.Request) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return web.Text("read")
	}).Through(web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		limits := r.Limits()
		limits.Fields = -1
		r.SetLimits(limits)

		return next(r)
	}))).WithHeader("Accept", "application/json")

	nestJSON := func(depth int) []byte {
		return []byte(strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth))
	}
	deep.PostBody("/", "application/json", nestJSON(64)).AssertOK()
	deep.PostBody("/", "application/json", nestJSON(65)).
		AssertStatus(http.StatusBadRequest)
}

func TestUploadsAreSniffedAndRemovedAfterTheResponse(t *testing.T) {
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	var kept string

	handler := func(r *web.Request) *web.Response {
		var form struct {
			Title  string        `json:"title"`
			Avatar *web.Upload   `json:"avatar"`
			Photos []*web.Upload `json:"photos"`
		}
		if err := r.BindInto(&form); err != nil {
			return web.Fail(err)
		}

		avatar := form.Avatar
		kept = avatar.Path()
		file, err := avatar.Open()
		if err != nil {
			return web.Fail(err)
		}
		defer file.Close()
		content, err := io.ReadAll(file)
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{
			"title": form.Title, "bound": avatar != nil, "photos": len(form.Photos),
			"name": avatar.Name, "size": avatar.Size, "type": avatar.ContentType(), "extension": avatar.Extension(),
			"intact": bytes.Equal(content, png),
		})
	}

	// The client claims a text file with a path for a name. Neither is
	// believed.
	client(t, handler).Upload("/", url.Values{"title": {"Me"}},
		webtest.File{Field: "avatar", Name: `C:\secret\me.txt`, Content: png},
		webtest.File{Field: "photos[]", Name: "1.png", Content: png},
		webtest.File{Field: "photos[]", Name: "2.png", Content: png},
	).AssertOK().AssertJSON(map[string]any{
		"title": "Me", "bound": true, "photos": 2,
		"name": "me.txt", "size": len(png), "type": "image/png", "extension": "png",
		"intact": true,
	})

	if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the upload at %s outlived its request: %v", kept, err)
	}
}

func TestContentNegotiation(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		return web.Text(fmt.Sprintf("expects=%t wants=%t prefers=%s accepts=%t", r.ExpectsJSON(), r.WantsJSON(), r.Prefers("text/html", "application/json"), r.Accepts("application/json")))
	})

	for accept, want := range map[string]string{
		"":                                    "expects=false wants=false prefers=text/html accepts=true",
		"text/html, application/json;q=0.9":   "expects=false wants=false prefers=text/html accepts=true",
		"application/json;q=0.9, text/html":   "expects=false wants=false prefers=text/html accepts=true",
		"application/vnd.api+json, text/html": "expects=true wants=true prefers=application/json accepts=false",
		"application/json":                    "expects=true wants=true prefers=application/json accepts=true",
		"image/png":                           "expects=false wants=false prefers= accepts=false",
	} {
		if got := c.WithHeader("Accept", accept).Get("/").Body; got != want {
			t.Errorf("Accept %q gives %q, want %q", accept, got, want)
		}
	}

	// A script that accepts anything gets JSON.
	c.WithHeader("X-Requested-With", "XMLHttpRequest").WithHeader("Accept", "*/*").Get("/").AssertSee("expects=true wants=false")
}

func TestPrefetchRequests(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response { return web.Text(strconv.FormatBool(r.IsPrefetch())) })

	for header, want := range map[string]string{
		"Purpose: prefetch":               "true",
		"Sec-Purpose: prefetch":           "true",
		"Sec-Purpose: prefetch;prerender": "true",
		"Sec-Purpose: prefetchable":       "false",
	} {
		name, value, _ := strings.Cut(header, ": ")
		if got := c.WithHeader(name, value).Get("/").Body; got != want {
			t.Errorf("%s gives %s, want %s", header, got, want)
		}
	}
}

func TestResponses(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/created":
			return web.Created(map[string]int{"id": 7}).WithHeader("X-Kind", "user")
		case "/nothing":
			return nil
		case "/redirect":
			return web.Redirect("/login").WithStatus(http.StatusSeeOther).WithFragment("#form")
		case "/back":
			return web.Back().WithCookie(&http.Cookie{Name: "seen", Value: "yes"})
		case "/split":
			return web.Redirect("/a\r\nSet-Cookie: x=y")
		case "/unencodable":
			return web.JSON(map[string]any{"channel": make(chan int)})
		}

		return web.HTML("<h1>Home</h1>")
	})
	c = c.WithoutRedirects()

	c.Get("/").AssertOK().AssertHeader("Content-Type", "text/html; charset=utf-8").AssertHeader("Content-Length", "13").AssertSee("<h1>Home</h1>")
	c.Head("/").AssertOK().AssertHeader("Content-Length", "13")
	c.Get("/created").AssertCreated().AssertHeader("Content-Type", "application/json").AssertHeader("X-Kind", "user").AssertJSON(map[string]int{"id": 7})
	c.Get("/nothing").AssertNoContent().AssertHeaderMissing("Content-Length")
	c.Get("/redirect").AssertStatus(http.StatusSeeOther).AssertRedirect("/login#form")
	c.Get("/back").AssertRedirect("/").AssertHeader("Location", "http://example.com/").AssertCookie("seen", "yes")
	c.WithHeader("Referer", "http://example.com/posts?page=2").Get("/back").AssertRedirect("/posts?page=2")
	c.Get("/split").AssertStatus(http.StatusInternalServerError).AssertHeaderMissing("Location").AssertHeaderMissing("Set-Cookie")
	c.Get("/unencodable").AssertStatus(http.StatusInternalServerError).AssertDontSee("channel")

	if head := c.Head("/"); head.Body != "" {
		t.Errorf("a HEAD response has the body %q", head.Body)
	}
}

func TestFilesAnswerRangeRequestsAndDownloadsAreNamed(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(report, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	removed := make(chan struct{})
	c := client(t, func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/download":
			return web.Download(report, "Résumé \"final\".txt")
		case "/missing":
			return web.File(filepath.Join(dir, "nope.txt"))
		case "/export":
			r.OnFinish(func() { close(removed) })

			return web.Attachment("export.csv", strings.NewReader("id,name\n1,Taylor\n"))
		}

		return web.File(report)
	})

	c.Get("/").AssertOK().AssertHeader("Content-Type", "text/plain; charset=utf-8").AssertHeaderMissing("Content-Disposition").AssertSee("0123456789")
	c.WithHeader("Range", "bytes=2-4").Get("/").AssertStatus(http.StatusPartialContent).AssertHeader("Content-Range", "bytes 2-4/10")

	// A range describes a GET. On a POST, the whole file is the answer.
	ranged := httptest.NewRequest(http.MethodPost, "/", nil)
	ranged.Header.Set("Range", "bytes=2-4")
	ranged.Header.Set("If-Match", `"other"`)
	c.Do(ranged).AssertOK().AssertSee("0123456789")

	c.Get("/download").AssertOK().
		AssertHeader("Content-Disposition", `attachment; filename="R_sum_ _final_.txt"; filename*=UTF-8''R%C3%A9sum%C3%A9%20%22final%22.txt`).
		AssertSee("0123456789")
	c.Get("/missing").AssertNotFound()
	c.Get("/export").AssertOK().
		AssertHeader("Content-Type", "text/csv; charset=utf-8").
		AssertHeader("Content-Disposition", `attachment; filename="export.csv"`).
		AssertSee("1,Taylor")

	select {
	case <-removed:
	default:
		t.Error("OnFinish didn't run once the response was sent")
	}
}

func TestAJSONStreamThatFailsIsReportedAndCutShort(t *testing.T) {
	failure := errors.New("the connection to the database was lost")
	k, _ := kernel(func(*web.Request) *web.Response {
		return web.StreamJSON(func(yield func(int, error) bool) {
			_ = yield(1, nil) && yield(0, failure)
		})
	})

	reported := make(chan error, 1)
	k.Errors.Report = func(_ context.Context, err error) { reported <- err }
	server := httptest.NewServer(k)
	defer server.Close()

	res, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)

	if err == nil || string(body) != "[1" {
		t.Errorf("read %q with error %v, want [1 cut short", body, err)
	}
	select {
	case err := <-reported:
		if err != failure {
			t.Errorf("reported %v, want %v", err, failure)
		}
	case <-time.After(time.Second):
		t.Error("the stream's error wasn't reported")
	}
}

func TestStreamsSendTheirBodyAsItIsMade(t *testing.T) {
	var reported []string
	k, _ := kernel(func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/json":
			return web.StreamJSON(func(yield func(map[string]int, error) bool) {
				for id := range 3 {
					if !yield(map[string]int{"id": id}, nil) {
						return
					}
				}
			})
		case "/empty":
			return web.StreamJSON(func(func(int, error) bool) {})
		case "/events":
			return web.Events(func(yield func(web.Event) bool) {
				_ = yield(web.Event{Data: "one\ntwo"}) &&
					yield(web.Event{Name: "bad\nname", ID: "bad\nid", Data: "skipped"}) &&
					yield(web.Event{Name: "task", ID: "bad\nid", Data: "skipped"}) &&
					yield(web.Event{Name: "task", Data: map[string]int{"id": 1}, ID: "7"})
			})
		case "/ended":
			return web.EventStream{Events: func(func(web.Event) bool) {}, End: &web.Event{Name: "done", Data: "bye"}}.Response()
		}

		return web.Stream(func(w io.Writer) error {
			_, err := io.WriteString(w, "step one\nstep two\n")

			return err
		})
	})
	k.Errors.Report = func(_ context.Context, err error) { reported = append(reported, err.Error()) }
	c := webtest.New(t, k)

	c.Get("/").AssertOK().AssertHeader("X-Accel-Buffering", "no").AssertSee("step one\nstep two\n")
	c.Get("/json").AssertHeader("Content-Type", "application/json").AssertJSON([]map[string]int{{"id": 0}, {"id": 1}, {"id": 2}})
	c.Get("/empty").AssertJSON([]int{})

	events := c.Get("/events").AssertOK().AssertHeader("Content-Type", "text/event-stream").AssertHeader("Cache-Control", "no-cache")
	want := "event: update\ndata: one\ndata: two\n\n" +
		"event: task\ndata: {\"id\":1}\nid: 7\n\n" +
		"event: update\ndata: </stream>\n\n"
	if diff := cmp.Diff(want, events.Body); diff != "" {
		t.Errorf("events differ (-want +got):\n%s", diff)
	}
	wantReported := []string{
		`web: an event's name can't contain line breaks: "bad\nname"`,
		`web: an event's ID can't contain line breaks: "bad\nid"`,
	}
	if diff := cmp.Diff(wantReported, reported); diff != "" {
		t.Errorf("reported event errors differ (-want +got):\n%s", diff)
	}

	if ended := c.Get("/ended"); ended.Body != "event: done\ndata: bye\n\n" {
		t.Errorf("a stream with its own End sent %q", ended.Body)
	}
}

func TestNewRequestWrapsAStandardRequestForAUnitTest(t *testing.T) {
	type params struct {
		Tab string `json:"tab"`
	}
	r := web.NewRequest(httptest.NewRequest(http.MethodGet, "https://example.com/users/7?tab=posts", nil))
	q, err := r.Query[params]()
	if err != nil || q.Tab != "posts" || r.Hostname() != "example.com" || len(r.ID()) != 32 || !r.Is("users/*") || r.Is("posts/*") {
		t.Errorf("unexpected request: err=%v tab=%q host=%q id=%q", err, q.Tab, r.Hostname(), r.ID())
	}
}

func TestChangingTheQueryReplacesAParametersBracketedFields(t *testing.T) {
	r := web.NewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/posts?page=2&tags[]=go&tags[]=php&tagline=new", nil))

	if got, want := r.FullURLWithQuery(url.Values{"tags": {"rust"}}), "http://example.com/posts?page=2&tagline=new&tags=rust"; got != want {
		t.Errorf("FullURLWithQuery gives %s, want %s", got, want)
	}
	if got, want := r.FullURLWithoutQuery("tags", "page"), "http://example.com/posts?tagline=new"; got != want {
		t.Errorf("FullURLWithoutQuery gives %s, want %s", got, want)
	}
}

func TestAFailedResponseHasItsErrorsStatusBeforeItIsRendered(t *testing.T) {
	show := func(r *web.Request) *web.Response {
		if _, err := r.PathInt("user"); err != nil {
			return web.Fail(err)
		}

		return web.Fail(errors.New("the database is down"))
	}

	request := httptest.NewRequest(http.MethodGet, "/users/abc", nil)
	if res := show(web.NewRequest(request)); res.Status != http.StatusNotFound {
		t.Errorf("a missing user's status is %d, want 404", res.Status)
	}

	request.SetPathValue("user", "7")
	if res := show(web.NewRequest(request)); res.Status != http.StatusInternalServerError {
		t.Errorf("a failure's status is %d, want 500", res.Status)
	}
}

func TestPathPatterns(t *testing.T) {
	r := web.NewRequest(httptest.NewRequest(http.MethodGet, "/admin/users/7/edit", nil))

	for pattern, want := range map[string]bool{
		"admin/users/7/edit":       true,
		"/admin/*/":                true,
		"admin/*/edit":             true,
		"*/7/*":                    true,
		"admin*users*edit":         true,
		"*":                        true,
		"admin/*/show":             false,
		"public/*":                 false,
		"admin/users":              false,
		"*edit/edit":               false,
		"admin/users*users/7/edit": false,
		"*/7/*/7/*":                false,
	} {
		if got := r.Is(pattern); got != want {
			t.Errorf("Is(%q) = %t, want %t", pattern, got, want)
		}
	}
}

func TestAPathPatternTakesLinearTimeOnALongPath(t *testing.T) {
	// The visitor chooses the path, so a pattern's cost on a long one
	// mustn't grow faster than its length.
	path := "/api" + strings.Repeat("/users/", 16_000)
	r := web.NewRequest(httptest.NewRequest(http.MethodGet, path, nil))

	started := time.Now()
	if r.Is("api/*/users/*/posts") {
		t.Error("the pattern matched a path without posts")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("matching a %d byte path took %s", len(path), elapsed)
	}
}

func TestStandardMiddlewareWrapsTheResponse(t *testing.T) {
	shout := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/blocked" {
				http.Error(w, "blocked", http.StatusForbidden)
				return
			}

			w.Header().Set("X-Shout", "on")
			w.Header().Add("Vary", "Origin")
			next.ServeHTTP(upper{w}, r.WithContext(context.WithValue(r.Context(), shoutKey{}, "seen")))
		})
	}

	handler := web.Handler(func(r *web.Request) *web.Response {
		seen, _ := r.Context().Value(shoutKey{}).(string)
		if r.URL.Path == "/stream" {
			return web.Stream(func(w io.Writer) error {
				_, err := io.WriteString(w, "streamed")

				return err
			})
		}

		return web.Text("hello "+seen).
			WithStatus(http.StatusAccepted).
			WithHeader("Vary", "Accept").
			WithCookie(&http.Cookie{Name: "seen", Value: "1"})
	}).Through(web.WrapMiddleware(shout))

	c := client(t, handler)
	res := c.Get("/").AssertStatus(http.StatusAccepted).AssertSee("HELLO SEEN").AssertHeader("X-Shout", "on").AssertCookie("seen", "1")
	// A cache that ignored the middleware's Vary would give one origin's
	// CORS headers to another.
	if diff := cmp.Diff([]string{"Origin", "Accept"}, res.Header.Values("Vary")); diff != "" {
		t.Errorf("Vary differs (-want +got):\n%s", diff)
	}
	c.Get("/blocked").AssertForbidden().AssertSee("blocked")
	c.Get("/stream").AssertOK().AssertSee("streamed").AssertHeader("X-Shout", "on")

	standard := web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Context().Value(shoutKey{}))
	})).Through(web.WrapMiddleware(shout))
	client(t, standard).Get("/").AssertOK().AssertSee("seen")
}

type shoutKey struct{}

// upper is a response writer that upper-cases the body.
type upper struct{ http.ResponseWriter }

func (w upper) Write(p []byte) (int, error) {
	return w.ResponseWriter.Write(bytes.ToUpper(p))
}

func TestTheLogReportsTheStatusThatWasSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(path, []byte("report"), 0o644); err != nil {
		t.Fatal(err)
	}

	k, logs := kernel(func(r *web.Request) *web.Response {
		return web.File(path)
	})
	c := webtest.New(t, k)

	modified := c.Get("/").AssertOK().Header.Get("Last-Modified")
	c.WithHeader("If-Modified-Since", modified).Get("/").AssertStatus(http.StatusNotModified)

	if !strings.Contains(logs.String(), "GET / 304") {
		t.Errorf("the log doesn't report the 304:\n%s", logs)
	}
}

func TestCleanupDoesNotDelayTheResponse(t *testing.T) {
	received := make(chan struct{})
	k, _ := kernel(func(r *web.Request) *web.Response {
		r.OnFinish(func() {
			select {
			case <-received:
			case <-time.After(2 * time.Second):
				t.Error("the visitor waited for OnFinish before getting the response")
			}
		})

		return web.Text("done")
	})

	server := httptest.NewServer(k)
	defer server.Close()

	res, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if body, _ := io.ReadAll(res.Body); string(body) != "done" {
		t.Errorf("body = %q, want %q", body, "done")
	}
	close(received)
}

func TestRequestJSONDecodesAndPreservesBody(t *testing.T) {
	k := &web.Kernel{Handler: func(r *web.Request) *web.Response {
		items, err := r.JSON[[]string]()
		if err != nil {
			return web.Fail(err)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}
		return web.Text(fmt.Sprintf("%d:%s", len(items), string(raw)))
	}}
	c := webtest.New(t, k)
	c.PostBody("/", "application/json", []byte(`["a","b"]`)).AssertOK().AssertSee(`2:["a","b"]`)
	c.PostBody("/", "application/json", []byte(`{bad`)).AssertStatus(http.StatusBadRequest)
	c.Get("/").AssertStatus(http.StatusBadRequest)
}

type failingReader struct {
	data []byte
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if len(f.data) > 0 {
		n := copy(p, f.data)
		f.data = f.data[n:]
		if len(f.data) == 0 {
			return n, f.err
		}

		return n, nil
	}

	return 0, f.err
}

func (f *failingReader) Close() error { return nil }

func TestRequestPeekBody(t *testing.T) {
	t.Run("http.NoBody is left untouched", func(t *testing.T) {
		r := web.NewRequest(httptest.NewRequest(http.MethodPost, "/", http.NoBody))
		got, err := r.PeekBody(64)
		if err != nil || got != nil {
			t.Fatalf("PeekBody(64) = (%q, %v), want (nil, nil)", got, err)
		}
		if r.Body != http.NoBody {
			t.Errorf("r.Body was replaced on http.NoBody")
		}
	})

	t.Run("repeated peeks do not mutate or double count", func(t *testing.T) {
		r := web.NewRequest(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("abcdefghij")))
		first, err := r.PeekBody(4)
		if err != nil || string(first) != "abcd" {
			t.Fatalf("PeekBody(4) = (%q, %v), want (abcd, nil)", first, err)
		}
		first[0] = 'Z'

		second, err := r.PeekBody(8)
		if err != nil || string(second) != "abcdefgh" {
			t.Fatalf("PeekBody(8) = (%q, %v), want (abcdefgh, nil)", second, err)
		}
		third, err := r.PeekBody(2)
		if err != nil || string(third) != "ab" {
			t.Fatalf("PeekBody(2) = (%q, %v), want (ab, nil)", third, err)
		}

		r.SetLimits(web.Limits{Body: 10})
		raw, err := io.ReadAll(r.Body)
		if err != nil || string(raw) != "abcdefghij" {
			t.Fatalf("ReadAll = (%q, %v), want (abcdefghij, nil)", raw, err)
		}
	})

	t.Run("peek error replays when body is read", func(t *testing.T) {
		boom := errors.New("connection reset")
		r := web.NewRequest(httptest.NewRequest(http.MethodPost, "/", &failingReader{data: []byte("part"), err: boom}))

		got, err := r.PeekBody(16)
		if string(got) != "part" || !errors.Is(err, boom) {
			t.Fatalf("PeekBody(16) = (%q, %v), want (part, %v)", got, err, boom)
		}

		raw, err := io.ReadAll(r.Body)
		if string(raw) != "part" || !errors.Is(err, boom) {
			t.Fatalf("ReadAll = (%q, %v), want (part, %v)", raw, err, boom)
		}
	})
}

func TestWrapMiddlewareDropsUnappliedContentEncodingOnStream(t *testing.T) {
	fakeCompress := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			next.ServeHTTP(w, r)
		})
	}
	k := &web.Kernel{
		Handler: func(r *web.Request) *web.Response {
			return web.WrapMiddleware(fakeCompress).Handle(r, func(r *web.Request) *web.Response {
				return web.Stream(func(w io.Writer) error {
					_, err := io.WriteString(w, "hello stream")
					return err
				})
			})
		},
	}

	res := webtest.New(t, k).Get("/")
	res.AssertOK().AssertSee("hello stream")
	if got := res.Header.Get("Content-Encoding"); got != "" {
		t.Errorf("Content-Encoding = %q, want empty on uncompressed stream", got)
	}
}
