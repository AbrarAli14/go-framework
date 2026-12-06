package webtest_test

import (
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/inertia"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// recorder is a testing.TB that keeps the failures reported to it, to test
// assertions that should fail.
type recorder struct {
	testing.TB
	failures []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

// redirectTo redirects requests for /old to location, and answers the
// rest with their path.
func redirectTo(location string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, location, http.StatusFound)
			return
		}
		io.WriteString(w, "page "+r.URL.RequestURI())
	})
}

func TestAssertRedirectMatchesThePathOnAnyHost(t *testing.T) {
	webtest.New(t, redirectTo("http://example.com/dashboard?tab=posts")).Get("/old").AssertRedirect("/dashboard?tab=posts")
	webtest.New(t, redirectTo("http://example.com/dashboard")).Get("/old").AssertRedirect("http://example.com/dashboard")
	webtest.New(t, redirectTo("http://example.com")).Get("/old").AssertRedirect("/")
	webtest.New(t, redirectTo("http://example.com?page=2")).Get("/old").AssertRedirect("/?page=2")

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, redirectTo("http://example.com")).Get("/old").AssertRedirect("/dashboard")
		webtest.New(t, redirectTo("http://example.com/dashboard")).Get("/old").AssertRedirect("/")
	}, "want a redirect to /dashboard", "want a redirect to /")
}

func TestClientResolvesRelativeRedirectsAgainstTheRequestURL(t *testing.T) {
	client := webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/posts/new" {
			w.Header().Set("Location", "42?tab=comments#latest")
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		fmt.Fprintf(w, "%s %s %t", r.Host, r.URL.RequestURI(), r.TLS != nil)
	}))

	client.Get("https://team.example.org/posts/new").AssertOK().AssertSee("team.example.org /posts/42?tab=comments true")
}

func TestAssertSeeFindsTextATemplateEscaped(t *testing.T) {
	page := template.Must(template.New("page").Parse(`<h1>{{.}}</h1>`))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page.Execute(w, "O'Brien & Sons <taylor+orders@laravel.com>")
	})

	webtest.New(t, handler).Get("/").AssertSee("O'Brien & Sons <taylor+orders@laravel.com>").AssertSee("<h1>")

	failing := &recorder{TB: t}
	webtest.New(failing, handler).Get("/").AssertDontSee("O'Brien")

	if len(failing.failures) != 1 {
		t.Errorf("%d assertions failed, want 1", len(failing.failures))
	}
}

func TestAssertJSONPathReadsAListBody(t *testing.T) {
	client := webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"name": "Taylor", "roles": ["admin"]}, {"name": "Abigail"}]`)
	}))

	client.Get("/").AssertJSONPath("1.name", "Abigail").AssertJSONPath("0.roles.0", "admin")
}

func TestAClientWithACookieKeepsTheCookiesItsResponsesSet(t *testing.T) {
	client := webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("session"); err != nil {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc"})
		}
		for _, sent := range r.Cookies() {
			fmt.Fprintf(w, "%s=%s;", sent.Name, sent.Value)
		}
	}))

	client.WithCookie("theme", "dark").Get("/").AssertSee("theme=dark;")

	client.Get("/").AssertSee("session=abc;").AssertDontSee("theme")
}

func TestACookieSetToExpireInThePastIsRemoved(t *testing.T) {
	client := webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "remember", Value: "abc"})
		case "/logout":
			http.SetCookie(w, &http.Cookie{Name: "remember", Expires: time.Unix(0, 0)})
		}
		for _, sent := range r.Cookies() {
			fmt.Fprintf(w, "%s=%s;", sent.Name, sent.Value)
		}
	}))

	client.Get("/login")
	client.Get("/logout").AssertCookieExpired("remember")

	client.Get("/").AssertDontSee("remember")
}

// post is a form that needs a title.
type post struct {
	Title string `json:"title"`
}

func (f *post) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Title, rule.Required))
}

// blog returns a client for an application whose posts need a title and
// whose reports fail.
func blog(t testing.TB) *webtest.Client {
	return laraveltest.New(t, laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		route.Post("/posts", func(r *web.Request) *web.Response {
			if _, err := r.Validate[post](); err != nil {
				return web.Fail(err)
			}
			return web.Redirect("/posts")
		})
		route.Get("/reports", func(*web.Request) *web.Response {
			return web.Fail(errors.New("the reports database refused the connection"))
		})
	}}}).Client
}

func TestAFailedAssertionDescribesTheResponse(t *testing.T) {
	wantFailures(t, func(t testing.TB) {
		client := blog(t)
		client.Post("/posts", nil).AssertRedirect("/posts")
		client.Get("/reports").AssertOK()
		client.Get("/reports").AssertHeader("Content-Type", "application/json")
		client.Post("/post", nil).AssertSessionHas("status", "Published.")
		client.Post("/posts", nil).AssertInvalid("body", "slug")
	},
		"the client followed 302 Found to http://example.com/\nthe response is 404 Not Found",
		"the response is 500 Internal Server Error\nrendered from the error: *errors.errorString \"the reports database refused the connection\"",
		"the response is 500 Internal Server Error\nrendered from the error: *errors.errorString \"the reports database refused the connection\"",
		"the response is 404 Not Found",
		`["body" "slug"]`,
	)
}

func TestAssertInvalidMessageReadsFormsAndJSON(t *testing.T) {
	client := blog(t)

	client.Post("/posts", nil).AssertInvalidMessage("title", "is required")
	client.PostJSON("/posts", map[string]any{}).AssertInvalidMessage("title", "The title field is required.")

	failing := &recorder{TB: t}
	blog(failing).Post("/posts", nil).AssertInvalidMessage("title", "too long").AssertInvalidMessage("body", "is required")

	if len(failing.failures) != 2 {
		t.Errorf("%d assertions failed, want 2", len(failing.failures))
	}
}

func TestAssertValidFailsOnA422WithoutJSONErrors(t *testing.T) {
	failing := &recorder{TB: t}
	rejected := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "The title is missing.", http.StatusUnprocessableEntity)
	})

	webtest.New(failing, rejected).Get("/").AssertValid().AssertValid("title")

	if len(failing.failures) != 2 {
		t.Errorf("%d assertions failed, want 2", len(failing.failures))
	}
}

func TestAssertInertiaFindsThePageByItsDataPageAttribute(t *testing.T) {
	html := func(body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `<html><head><script type="module" src="/build/app.js"></script></head><body>`+body+`</body></html>`)
		})
	}
	page := `<script type="application/json" data-page="app">{"component":"Users/Show","props":{"user":{"name":"Taylor"}}}</script><div id="app"></div>`

	webtest.New(t, html(page)).Get("/users/1").AssertInertia("Users/Show").AssertProp("user.name", "Taylor")

	failing := &recorder{TB: t}
	webtest.New(failing, html(`<div id="app"></div>`)).Get("/users/1").AssertInertia("Users/Show")

	if len(failing.failures) != 1 || !strings.HasPrefix(failing.failures[0], "the response isn't an Inertia page") {
		t.Errorf("the failures are %q, want one that the response isn't an Inertia page", failing.failures)
	}
}

func TestAssertInertiaNeedsThePagesFile(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "resources", "js", "pages", "Users"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "resources", "js", "pages", "Users", "Show.vue"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := laraveltest.Config()
	cfg.App.BasePath = base
	pages := func(t testing.TB) *webtest.Client {
		return laraveltest.New(t, laravel.Options{
			Config:    cfg,
			Views:     testviews.Files,
			ViewFuncs: testviews.Funcs,
			Middleware: func(m *laravel.Middleware, _ *config.Config) {
				m.Web.Append(inertia.Middleware{})
			},
			Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Inertia("/users/1", "Users/Show")
				route.Inertia("/users/2", "Users/Shwo")
			}},
		}).Client
	}

	pages(t).Get("/users/1").AssertInertia("Users/Show")

	failing := &recorder{TB: t}
	pages(failing).Get("/users/2").AssertInertia("Users/Shwo")

	if len(failing.failures) != 1 || !strings.HasPrefix(failing.failures[0], `the Inertia page "Users/Shwo" has no file in`) {
		t.Errorf("the failures are %q, want one that Users/Shwo has no file", failing.failures)
	}
}

func TestAssertFlashChecksThePagesFlashData(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<script type="application/json" data-page="app">{"component":"Users/Index","props":{"toast":"Prop"},"flash":{"toast":"User created!"}}</script>`)
	})

	webtest.New(t, page).Get("/users").AssertFlash("toast", "User created!")

	failing := &recorder{TB: t}
	webtest.New(failing, page).Get("/users").AssertFlash("toast", "Prop").AssertFlash("status", "Saved")

	if len(failing.failures) != 2 {
		t.Errorf("the failures are %q, want 2", failing.failures)
	}
}

func TestFlashDecodesFlashDataForTheTestToUse(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<script type="application/json" data-page="app">{"component":"Profile","props":{"token":"prop"},"flash":{"token":"tok_123","counts":{"sent":2}}}</script>`)
	})
	res := webtest.New(t, page).Get("/profile")

	token := res.Flash[string]("token")
	sent := res.Flash[int]("counts.sent")
	if token != "tok_123" || sent != 2 {
		t.Errorf("Flash decoded %q and %d, want tok_123 and 2", token, sent)
	}
}

func TestPropDecodesAPropForTheTestToUse(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<script type="application/json" data-page="app">{"component":"Events/Show","props":{"inviteLink":"https://example.com/invitations/7?expires=1\u0026signature=ab","event":{"id":7,"tags":["go","php"]}}}</script>`)
	})
	res := webtest.New(t, page).Get("/events/7")

	link := res.Prop[string]("inviteLink")
	if link != "https://example.com/invitations/7?expires=1&signature=ab" {
		t.Errorf("the link is %q", link)
	}

	type eventProp struct {
		ID   int64    `json:"id"`
		Tags []string `json:"tags"`
	}
	event := res.Prop[eventProp]("event")
	if event.ID != 7 || len(event.Tags) != 2 || event.Tags[1] != "php" {
		t.Errorf("the event is %+v", event)
	}
}

func TestTheClientFollowsRedirectsToTheirPage(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		route.Post("/posts", func(r *web.Request) *web.Response {
			if _, err := r.Validate[post](); err != nil {
				return web.Fail(err)
			}
			return web.Redirect("/posts/1").With("status", "Published.")
		})
		route.Get("/posts/1", func(r *web.Request) *web.Response {
			return web.Text(fmt.Sprintf("post 1 %v %s", r.Session().Get("status"), r.Header.Get("X-Inertia")))
		})
		route.Get("/posts/create", func(*web.Request) *web.Response { return web.Text("create") })
		route.Get("/checkout", func(*web.Request) *web.Response { return web.Redirect("https://pay.example.org/session") })
		route.Post("/uploads", func(*web.Request) *web.Response {
			return web.Redirect("/posts/1").WithStatus(http.StatusTemporaryRedirect)
		})
	}}}).Client
	form := client.WithHeader("Referer", "http://example.com/posts/create")

	form.Post("/posts", url.Values{"title": {"Go"}}).
		AssertRedirect("/posts/1").
		AssertOK().
		AssertSee("post 1 Published.").
		AssertSessionHas("status", "Published.")
	form.Post("/posts", url.Values{}).AssertRedirect("/posts/create").AssertInvalid("title").AssertSee("create")
	client.WithHeader("X-Inertia", "true").Post("/posts", url.Values{"title": {"Go"}}).AssertSee("post 1 Published. true")

	client.Get("/checkout").AssertStatus(http.StatusFound).AssertHeader("Location", "https://pay.example.org/session")
	client.Post("/uploads", nil).AssertStatus(http.StatusTemporaryRedirect)
	client.WithoutRedirects().Post("/posts", url.Values{"title": {"Go"}}).
		AssertStatus(http.StatusFound).
		AssertHeader("Location", "/posts/1")

	failing := &recorder{TB: t}
	client = laraveltest.New(failing, laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		route.Post("/posts", func(*web.Request) *web.Response { return web.Redirect("/posts/1") })
	}}}).Client
	client.Post("/posts", nil).AssertStatus(http.StatusFound)
	if len(failing.failures) != 1 || !strings.Contains(failing.failures[0], "check it with AssertRedirect, or send the request with client.WithoutRedirects()") {
		t.Errorf("asserting a redirect's status after following it failed with %q", failing.failures)
	}
}

// stopping is a testing.TB that keeps the failures reported to it and
// stops the goroutine on FailNow.
type stopping struct {
	recorder
}

func (s *stopping) FailNow() { runtime.Goexit() }

func TestARedirectLoopStopsTheTest(t *testing.T) {
	loop := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop", http.StatusFound)
	})
	failing := &stopping{recorder{TB: t}}

	var wg sync.WaitGroup
	wg.Go(func() { webtest.New(failing, loop).Get("/loop") })
	wg.Wait()

	if len(failing.failures) != 1 || !strings.Contains(failing.failures[0], "followed 10 redirects without reaching a page") {
		t.Errorf("a redirect loop failed with %q", failing.failures)
	}
}

func TestNewBrowserKeepsCookiesOfItsOwn(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name := r.URL.Query().Get("name"); name != "" {
			http.SetCookie(w, &http.Cookie{Name: "visitor", Value: name})
		}
		visitor := "none"
		if cookie, err := r.Cookie("visitor"); err == nil {
			visitor = cookie.Value
		}
		fmt.Fprintf(w, "visitor=%s device=%s", visitor, r.Header.Get("X-Device"))
	})
	laptop := webtest.New(t, handler).WithHeader("X-Device", "laptop")
	laptop.Get("/?name=ada").AssertOK()

	phone := laptop.NewBrowser()
	if body := phone.Get("/").Body; body != "visitor=none device=" {
		t.Errorf("the new browser sent %q, want no cookie and no header", body)
	}
	phone.Get("/?name=bob").AssertOK()

	if laptopBody, phoneBody := laptop.Get("/").Body, phone.Get("/").Body; laptopBody != "visitor=ada device=laptop" || phoneBody != "visitor=bob device=" {
		t.Errorf("the laptop sent %q and the phone %q, want each its own cookie", laptopBody, phoneBody)
	}
}

func TestAssertFlashMissingAndAssertDeferredIn(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<script type="application/json" data-page="app">{"component":"Dashboard","props":{},"flash":{"toast":"Saved"},"deferredProps":{"default":["stats"],"sidebar":["teams","projects"]}}</script>`)
	})

	webtest.New(t, page).Get("/dashboard").
		AssertFlashMissing("status").
		AssertDeferredIn("sidebar", "teams", "projects").
		AssertDeferredIn("default", "stats")

	failing := &recorder{TB: t}
	webtest.New(failing, page).Get("/dashboard").
		AssertFlashMissing("toast").
		AssertDeferredIn("default", "teams").
		AssertDeferredIn("reports", "stats")

	if len(failing.failures) != 3 {
		t.Errorf("the failures are %q, want 3", failing.failures)
	}
}

func TestAssertSchemaAndAssertLinkMissingReadTheHead(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<html><head><title>Shoes</title>`+
			`<link rel="canonical" href="https://example.com/products/1">`+
			`<script type="application/ld+json">{"@context":"https://schema.org","@type":"Product","name":"Shoes"}</script>`+
			`</head><body><script type="application/ld+json">{"@type":"Event"}</script></body></html>`)
	})

	webtest.New(t, page).Get("/products/1").AssertSchema("Product").AssertLinkMissing("alternate")

	failing := &recorder{TB: t}
	webtest.New(failing, page).Get("/products/1").
		AssertSchema("Event").
		AssertSchema("Organization").
		AssertLinkMissing("canonical")

	if len(failing.failures) != 3 {
		t.Errorf("the failures are %q, want 3", failing.failures)
	}
}

func TestOneBrowserSendsRequestsAtOnce(t *testing.T) {
	var orders sync.Map
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "laravel_session", Value: "cart-7"})
		if cookie, err := r.Cookie("laravel_session"); err == nil {
			orders.Store(r.URL.Query().Get("attempt"), cookie.Value)
		}
	})
	client := webtest.New(t, handler)
	client.Get("/cart").AssertOK()

	var submits sync.WaitGroup
	for attempt := range 50 {
		submits.Go(func() { client.Post(fmt.Sprintf("/checkout?attempt=%d", attempt), nil).AssertOK() })
	}
	submits.Wait()

	for attempt := range 50 {
		if session, _ := orders.Load(fmt.Sprint(attempt)); session != "cart-7" {
			t.Errorf("checkout attempt %d carried the session %v, want cart-7", attempt, session)
		}
	}
}

func TestBodyMethodsSendRawPayloadAndContentType(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s|%s|%s", r.Method, r.Header.Get("Content-Type"), string(body))
	})
	client := webtest.New(t, handler)
	client.PostBody("/hook", "text/plain", []byte("ping")).AssertOK().AssertSee("POST|text/plain|ping")
	client.PutBody("/hook", "application/xml", []byte("<a/>")).AssertOK().AssertSee("PUT|application/xml|<a/>")
	client.PatchBody("/hook", "application/json", []byte("[1,2]")).AssertOK().AssertSee("PATCH|application/json|[1,2]")
}

func TestInertiaReloadPreservesHostAndScheme(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "acme.example.org" || r.TLS == nil {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Inertia") != "" {
			w.Header().Set("X-Inertia", "true")
			fmt.Fprintf(w, `{"component":"Dashboard","url":%q,"props":{"host":%q,"partial":%q}}`,
				r.URL.RequestURI(), r.Host, r.Header.Get("X-Inertia-Partial-Data"))
			return
		}
		fmt.Fprintf(w, `<script type="application/json" data-page="app">{"component":"Dashboard","url":%q,"props":{},"deferredProps":{"default":["stats"]}}</script>`,
			r.URL.RequestURI())
	})

	page := webtest.New(t, handler).Get("https://acme.example.org/dashboard?tab=1").AssertOK()
	page.Reload().AssertOK().AssertProp("host", "acme.example.org")
	page.LoadDeferredProps().AssertOK().AssertProp("host", "acme.example.org").AssertProp("partial", "stats")
}

func TestDeleteJSONSendsAcceptAndOptionalJSONBody(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = fmt.Fprintf(w, "%s|%s|%s|%s", r.Method, r.Header.Get("Accept"), r.Header.Get("Content-Type"), string(body))
	})
	client := webtest.New(t, handler)
	client.DeleteJSON("/items/1").AssertOK().AssertSee("DELETE|application/json||")
	client.DeleteJSON("/items/1", nil).AssertOK().AssertSee("DELETE|application/json||")
	client.DeleteJSON("/items/1", map[string]any{"reason": "duplicate"}).
		AssertOK().
		AssertSee(`DELETE|application/json|application/json|{"reason":"duplicate"}`)
}

func TestInertiaAssertionsRevivePreservedBigIntegers(t *testing.T) {
	type order struct {
		ID     int64 `json:"id"`
		Lowest int64 `json:"lowest"`
		Safe   int64 `json:"safe"`
	}

	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Inertia", "true")
		switch r.URL.Path {
		case "/orders":
			_, _ = w.Write([]byte(`{"component":"Orders/Show","preserveBigIntegers":true,"props":{"order":{"id":{"$bigint":"9007199254740993"},"lowest":{"$bigint":"-9007199254740992"},"safe":9007199254740991},"ids":[{"$bigint":"9007199254740993"},42]},"flash":{"created":{"$bigint":"18446744073709551615"}}}`))
		case "/plain":
			_, _ = w.Write([]byte(`{"component":"Plain","props":{"raw":{"$bigint":"9007199254740993"}}}`))
		}
	})

	res := webtest.New(t, page).Get("/orders").
		AssertProp("order.id", int64(9007199254740993)).
		AssertProp("order.lowest", int64(-9007199254740992)).
		AssertProp("order.safe", 9007199254740991).
		AssertProp("order", order{ID: 9007199254740993, Lowest: -9007199254740992, Safe: 9007199254740991}).
		AssertFlash("created", uint64(18446744073709551615)).
		AssertInertiaMatches(func(props *webtest.JSON) {
			props.Contains("ids", int64(9007199254740993)).
				Scope("order", func(o *webtest.JSON) {
					o.Equals("id", int64(9007199254740993)).
						Equals("lowest", int64(-9007199254740992)).
						Equals("safe", 9007199254740991).
						Where("id", func(id int64) bool { return id == 9007199254740993 })
				})
		})

	if got := res.Prop[int64]("order.id"); got != 9007199254740993 {
		t.Errorf("Prop[int64](order.id) = %d, want 9007199254740993", got)
	}
	if got := res.Prop[order]("order"); got.ID != 9007199254740993 || got.Lowest != -9007199254740992 || got.Safe != 9007199254740991 {
		t.Errorf("Prop[order](order) = %+v", got)
	}
	if got := res.Flash[uint64]("created"); got != 18446744073709551615 {
		t.Errorf("Flash[uint64](created) = %d, want 18446744073709551615", got)
	}

	// Neighboring 64-bit integers that round to the same float64 must still fail.
	failing := &recorder{TB: t}
	webtest.New(failing, page).Get("/orders").
		AssertProp("order.id", int64(9007199254740992)).
		AssertProp("order.id", map[string]any{"$bigint": "9007199254740993"}).
		AssertFlash("created", uint64(18446744073709551614)).
		AssertInertiaMatches(func(props *webtest.JSON) {
			props.Equals("order.id", int64(9007199254740992)).
				Contains("ids", int64(9007199254740992))
		})
	if len(failing.failures) != 5 {
		t.Errorf("the failures are %q, want 5", failing.failures)
	}

	// Without preserveBigIntegers, literal {"$bigint": ...} objects stay objects.
	webtest.New(t, page).Get("/plain").AssertProp("raw", map[string]any{"$bigint": "9007199254740993"})
}
