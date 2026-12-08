package web_test

import (
	"context"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/viewset"
	"go.laravel.com/session"
	"go.laravel.com/validation"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func TestHeadersAndCookiesChainedOntoAnErrorAreSent(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		return web.Abort(http.StatusServiceUnavailable).
			WithHeader("Retry-After", "60").
			WithoutCookie("import")
	})

	c.Get("/").AssertStatus(http.StatusServiceUnavailable).AssertHeader("Retry-After", "60").AssertCookieExpired("import")
	c.GetJSON("/").AssertStatus(http.StatusServiceUnavailable).AssertHeader("Retry-After", "60").AssertJSON(map[string]any{"message": "Service Unavailable"})
}

func TestStreamedDownloadsAndKeyedJSONStreams(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/keyed":
			return web.JSONStream[int]{Key: "ids", Items: func(yield func(int, error) bool) {
				_ = yield(1, nil) && yield(2, nil)
			}}.Response()
		case "/keyed-empty":
			return web.JSONStream[int]{Key: "ids", Items: func(func(int, error) bool) {}}.Response()
		}

		return web.StreamDownload("users.csv", func(w io.Writer) error {
			_, err := io.WriteString(w, "name\nTaylor\n")

			return err
		})
	})

	c.Get("/").AssertOK().
		AssertHeader("Content-Type", "text/csv; charset=utf-8").
		AssertHeader("Content-Disposition", `attachment; filename="users.csv"`).
		AssertSee("name\nTaylor\n")
	c.Get("/keyed").AssertHeader("Content-Type", "application/json").AssertJSON(map[string][]int{"ids": {1, 2}})
	c.Get("/keyed-empty").AssertJSON(map[string][]int{"ids": {}})
}

// closeRecorder is a body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed bool
}

func (b *closeRecorder) Close() error {
	b.closed = true

	return nil
}

func TestAProxiedResponsePassesOnItsStatusHeadersAndBody(t *testing.T) {
	body := &closeRecorder{Reader: strings.NewReader("%PDF-1.7 report")}
	c := client(t, func(r *web.Request) *web.Response {
		return web.Proxy(&http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type":  {"application/pdf"},
				"Content-Range": {"bytes 0-14/15"},
				"Connection":    {"X-Hop"},
				"X-Hop":         {"one connection"},
				"Keep-Alive":    {"timeout=5"},
				"Set-Cookie":    {"tracker=1"},
			},
			Body: body,
		}).WithHeader("Content-Disposition", `attachment; filename="report.pdf"`)
	})

	res := c.Get("/").AssertStatus(http.StatusPartialContent).
		AssertHeader("Content-Type", "application/pdf").
		AssertHeader("Content-Range", "bytes 0-14/15").
		AssertHeader("Content-Disposition", `attachment; filename="report.pdf"`).
		AssertSee("%PDF-1.7 report")

	for _, name := range []string{"Connection", "X-Hop", "Keep-Alive", "Set-Cookie"} {
		if value := res.Header.Get(name); value != "" {
			t.Errorf("the %s header was passed on as %q", name, value)
		}
	}
	if !body.closed {
		t.Error("the proxied body wasn't closed")
	}
}

func TestAnEventsViewRendersWithTheRequest(t *testing.T) {
	views, err := viewset.New(viewset.Options{App: fstest.MapFS{"tasks/row.html": {Data: []byte(`<li>{{.}}</li>`)}}})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := kernel(func(r *web.Request) *web.Response {
		return web.EventStream{
			Events: func(yield func(web.Event) bool) {
				yield(web.Event{Name: "task-added", Data: web.Partial{View: "tasks.row", Data: "Ship <it>"}})
			},
			End: &web.Event{Name: "done", Data: "bye"},
		}.Response()
	})
	k.Views = views

	if diff := cmp.Diff("event: task-added\ndata: <li>Ship &lt;it&gt;</li>\n\nevent: done\ndata: bye\n\n", webtest.New(t, k).Get("/").Body); diff != "" {
		t.Errorf("events differ (-want +got):\n%s", diff)
	}
}

func TestDontFlashHandlesSlicesWildcardsAndNestedPasswords(t *testing.T) {
	k, _ := kernel(func(r *web.Request) *web.Response {
		r.SetSession(session.New("", nil))
		if r.URL.Path == "/with-input" {
			return web.Back().WithInput()
		}

		return web.Fail(&web.InputError{Fields: validation.Errors{{Field: "email", Messages: []string{"Invalid."}}}})
	})
	k.Errors.DontFlash = []string{"cards.0.number", "cards.*.cvv", "tokens.*"}
	c := webtest.New(t, k).WithoutRedirects()

	for _, path := range []string{"/invalid", "/with-input"} {
		res := c.Post(path, url.Values{
			"password":                    {"secret"},
			"user[email]":                 {"taylor@laravel.com"},
			"user[password]":              {"secret-nested"},
			"user[password_confirmation]": {"secret-nested"},
			"user[current_password]":      {"old-secret"},
			"users[0][name]":              {"Alice"},
			"users[0][password]":          {"alice-pass"},
			"cards[0][number]":            {"4111"},
			"cards[0][cvv]":               {"123"},
			"cards[0][brand]":             {"visa"},
			"cards[1][number]":            {"5500"},
			"cards[1][cvv]":               {"456"},
			"cards[1][brand]":             {"mastercard"},
			"tokens[0]":                   {"tok-a"},
			"tokens[1]":                   {"tok-b"},
		})
		old := res.Request.Session()

		if got, _ := old.OldInput("user.email"); got != "taylor@laravel.com" {
			t.Errorf("%s: user.email = %v, want taylor@laravel.com", path, got)
		}
		if got, _ := old.OldInput("users.0.name"); got != "Alice" {
			t.Errorf("%s: users.0.name = %v, want Alice", path, got)
		}
		if got, _ := old.OldInput("cards.0.brand"); got != "visa" {
			t.Errorf("%s: cards.0.brand = %v, want visa", path, got)
		}
		if got, _ := old.OldInput("cards.1.number"); got != "5500" {
			t.Errorf("%s: cards.1.number = %v, want 5500 (only cards.0.number was excluded)", path, got)
		}
		if got, _ := old.OldInput("cards.1.brand"); got != "mastercard" {
			t.Errorf("%s: cards.1.brand = %v, want mastercard", path, got)
		}

		excluded := []string{
			"password",
			"user.password",
			"user.password_confirmation",
			"user.current_password",
			"users.0.password",
			"cards.0.number",
			"cards.0.cvv",
			"cards.1.cvv",
			"tokens.0",
			"tokens.1",
		}
		for _, field := range excluded {
			if value, ok := old.OldInput(field); ok {
				t.Errorf("%s: old input %s leaked as %v, want it excluded", path, field, value)
			}
		}
	}
}

var errDeclined = errors.New("the card was declined")

func TestTestsSeeTheErrorAResponseWasRenderedFromAndWhatWasReported(t *testing.T) {
	recommendations := errors.New("the recommendation service is down")
	c := client(t, func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/checkout":
			return web.Fail(&web.Error{Status: http.StatusPaymentRequired, Err: errDeclined})
		case "/missing":
			r.Report(&web.Error{Status: http.StatusNotFound})

			return web.Text("Reporting a 404 does nothing.")
		}

		r.Report(recommendations)

		return web.Text("Shown without recommendations.")
	})

	c.Post("/checkout", nil).AssertStatus(http.StatusPaymentRequired).AssertError(errDeclined).AssertNothingReported()
	c.Get("/").AssertOK().AssertReported(recommendations)
	c.Get("/missing").AssertOK().AssertNothingReported()
}

type customScope struct {
	cfg    *config.Config
	marker string
}

func (s customScope) Config() *config.Config { return s.cfg }
func (s customScope) Marker() string         { return s.marker }

func TestKernelScopeSuppliesTheRequestScope(t *testing.T) {
	cfg := config.Default()
	cfg.App.Name = "Injected"

	k, _ := kernel(func(r *web.Request) *web.Response {
		got := scope.Get[interface{ Marker() string }](r, "test").Marker()
		return web.Text(config.From(r).App.Name + ":" + got)
	})
	k.Config = cfg
	k.Scope = func(r *web.Request) context.Context {
		return scope.With(r.Context(), customScope{cfg: cfg, marker: r.Root()})
	}

	webtest.New(t, k).Get("/").AssertOK().AssertSee("Injected:http://example.com")
}

func TestStreamingResponsesKeepMiddlewareContext(t *testing.T) {
	type teamKey struct{}
	withTeam := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		return next(r.WithContext(context.WithValue(r.Context(), teamKey{}, "acme")))
	})
	stdHeader := web.WrapMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
		})
	})

	views, err := viewset.New(viewset.Options{
		App: fstest.MapFS{"tasks/row.html": {Data: []byte(`<li>{{team}}:{{.}}</li>`)}},
		Funcs: func(ctx context.Context) template.FuncMap {
			return template.FuncMap{"team": func() string {
				team, _ := ctx.Value(teamKey{}).(string)
				return team
			}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var reportedTeam string
	handler := web.Handler(func(r *web.Request) *web.Response {
		if r.URL.Path == "/stream-error" {
			return web.Stream(func(io.Writer) error {
				return errors.New("stream broke")
			})
		}

		return web.EventStream{
			Events: func(yield func(web.Event) bool) {
				yield(web.Event{Name: "task-added", Data: web.Partial{View: "tasks.row", Data: "Ship"}})
			},
			End: &web.Event{Name: "done", Data: "bye"},
		}.Response()
	}).Through(stdHeader, withTeam)

	k, _ := kernel(handler)
	k.Views = views
	k.Errors.Report = func(ctx context.Context, _ error) {
		reportedTeam, _ = ctx.Value(teamKey{}).(string)
	}

	c := webtest.New(t, k)
	if diff := cmp.Diff("event: task-added\ndata: <li>acme:Ship</li>\n\nevent: done\ndata: bye\n\n", c.Get("/events").Body); diff != "" {
		t.Errorf("events differ (-want +got):\n%s", diff)
	}

	func() {
		defer func() {
			if value := recover(); value != http.ErrAbortHandler {
				t.Errorf("stream error recovered %v, want http.ErrAbortHandler", value)
			}
		}()
		c.Get("/stream-error")
	}()
	if reportedTeam != "acme" {
		t.Errorf("Errors.Report saw team %q, want %q", reportedTeam, "acme")
	}
}

func TestStreamEventsStreamsAndStopsWithoutEndEventOnError(t *testing.T) {
	boom := errors.New("upstream failed")
	var reported error
	k, _ := kernel(func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/fail":
			return web.StreamEvents(func(send func(web.Event) error) error {
				if err := send(web.Event{Data: "first"}); err != nil {
					return err
				}

				return boom
			})
		case "/without-end":
			return web.EventStream{
				Stream: func(send func(web.Event) error) error {
					return send(web.Event{Data: "only"})
				},
				End:             &web.Event{Name: "done", Data: "ignored"},
				WithoutEndEvent: true,
			}.Response()
		}

		return web.StreamEvents(func(send func(web.Event) error) error {
			if err := send(web.Event{Data: "one"}); err != nil {
				return err
			}

			return send(web.Event{Name: "custom", Data: map[string]int{"n": 2}})
		})
	})
	k.Errors.Report = func(_ context.Context, err error) {
		reported = err
	}

	c := webtest.New(t, k)
	want := "event: update\ndata: one\n\nevent: custom\ndata: {\"n\":2}\n\nevent: update\ndata: </stream>\n\n"
	if diff := cmp.Diff(want, c.Get("/ok").Body); diff != "" {
		t.Errorf("StreamEvents body differs (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff("event: update\ndata: only\n\n", c.Get("/without-end").Body); diff != "" {
		t.Errorf("WithoutEndEvent body differs (-want +got):\n%s", diff)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/fail", nil)
	var aborted any
	func() {
		defer func() { aborted = recover() }()
		k.ServeHTTP(rec, req)
	}()
	if aborted != http.ErrAbortHandler {
		t.Errorf("StreamEvents failure recovered %v, want http.ErrAbortHandler", aborted)
	}
	if !errors.Is(reported, boom) {
		t.Errorf("Errors.Report got %v, want %v", reported, boom)
	}
	if diff := cmp.Diff("event: update\ndata: first\n\n", rec.Body.String()); diff != "" {
		t.Errorf("failed StreamEvents body differs (-want +got):\n%s", diff)
	}
}

func TestRedirectWithQueryAndFragment(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/query":
			return web.Redirect("/posts/42").WithQuery(url.Values{"tab": {"comments"}, "sort": {"newest"}})
		case "/existing":
			return web.Redirect("/posts/42?draft=1").WithQuery(url.Values{"tab": {"comments"}})
		case "/before-fragment":
			return web.Redirect("/posts/42").WithQuery(url.Values{"tab": {"comments"}}).WithFragment("reply")
		case "/after-fragment":
			return web.Redirect("/posts/42#reply").WithQuery(url.Values{"tab": {"comments"}})
		case "/empty":
			return web.Redirect("/posts/42").WithQuery(nil)
		}

		return web.Text("ok")
	}).WithoutRedirects()

	c.Get("/query").AssertRedirect("/posts/42?sort=newest&tab=comments")
	c.Get("/existing").AssertRedirect("/posts/42?draft=1&tab=comments")
	c.Get("/before-fragment").AssertRedirect("/posts/42?tab=comments#reply")
	c.Get("/after-fragment").AssertRedirect("/posts/42?tab=comments#reply")
	c.Get("/empty").AssertRedirect("/posts/42")
}

// failingFlushWriter buffers writes like net/http's bufio.Writer and fails on
// FlushError once armed, simulating a half-open TCP connection dying without
// canceling the request context first.
type failingFlushWriter struct {
	*httptest.ResponseRecorder
	flushes atomic.Int32
}

func (w *failingFlushWriter) FlushError() error {
	if w.flushes.Add(1) > 1 {
		return errors.New("broken pipe")
	}

	return nil
}

func TestEventStreamKeepAliveFailureCancelsWaitingProducer(t *testing.T) {
	var reported error
	k, _ := kernel(func(r *web.Request) *web.Response {
		return web.EventStream{
			KeepAlive: 10 * time.Millisecond,
			Stream: func(_ func(web.Event) error) error {
				<-r.Done()
				return nil
			},
		}.Response()
	})
	k.Errors.Report = func(_ context.Context, err error) {
		reported = err
	}

	writer := &failingFlushWriter{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.ServeHTTP(writer, req)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waiting producer did not stop after keep-alive flush failed")
	}
	if reported != nil {
		t.Errorf("Errors.Report got %v, want nil", reported)
	}
}

func TestStreamsSkipProducerOnHeadAndNoBodyStatuses(t *testing.T) {
	var called atomic.Bool
	k, _ := kernel(func(r *web.Request) *web.Response {
		switch r.URL.Path {
		case "/events":
			return web.StreamEvents(func(send func(web.Event) error) error {
				called.Store(true)
				return send(web.Event{Data: "never"})
			})
		case "/not-modified":
			return web.Stream(func(w io.Writer) error {
				called.Store(true)
				_, err := io.WriteString(w, "never")
				return err
			}).WithStatus(http.StatusNotModified)
		}

		return web.Stream(func(w io.Writer) error {
			called.Store(true)
			_, err := io.WriteString(w, "never")
			return err
		})
	})

	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{http.MethodHead, "/stream", http.StatusOK},
		{http.MethodHead, "/events", http.StatusOK},
		{http.MethodGet, "/not-modified", http.StatusNotModified},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		k.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, tc.status)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s %s body = %q, want empty", tc.method, tc.path, rec.Body.String())
		}
	}
	if called.Load() {
		t.Error("streaming producer ran for HEAD or 304 response")
	}
}

func TestBackOnlyFollowsReferersOnTheApplicationsOrigin(t *testing.T) {
	k, _ := kernel(func(r *web.Request) *web.Response {
		if previous := r.Header.Get("X-Test-Previous"); previous != "" {
			s := session.New("", nil)
			s.SetPreviousURL(previous)
			r.SetSession(s)
		}

		return web.Back()
	})
	proxies, err := web.ParseProxies("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	k.Proxies = proxies
	c := webtest.New(t, k).WithoutRedirects()

	for _, referer := range []string{"/", "/posts?page=2#top", "http://example.com/posts?page=2#top"} {
		c.WithHeader("Referer", referer).Get("/theme/dark").AssertHeader("Location", referer)
	}

	for _, referer := range []string{
		"http://evil.example/phish",
		"http://example.com.evil.example/phish",
		"http://example.com@evil.example/phish",
		`http://example.com\@evil.example/phish`,
		"https://example.com/posts",
		"http://example.com:8080/posts",
		"//evil.example/phish",
		`/\evil.example/phish`,
		"/\t/evil.example/phish",
		"posts/edit",
		"javascript:alert(1)",
	} {
		c.WithHeader("Referer", referer).Get("/theme/dark").AssertHeader("Location", "http://example.com/")
		c.WithHeader("Referer", referer).WithHeader("X-Test-Previous", "http://example.com/dashboard").Get("/theme/dark").
			AssertHeader("Location", "http://example.com/dashboard")
	}

	proxied := c.WithIP("127.0.0.1").WithHeader("X-Forwarded-Proto", "https").WithHeader("X-Forwarded-Host", "app.example.com")
	proxied.WithHeader("Referer", "https://app.example.com/settings").Get("/theme/dark").
		AssertHeader("Location", "https://app.example.com/settings")
	proxied.WithHeader("Referer", "http://example.com/settings").Get("/theme/dark").
		AssertHeader("Location", "https://app.example.com/")
}
