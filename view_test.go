package laravel_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/view"
	"go.laravel.com/vite"
	"go.laravel.com/web"
)

type titled struct {
	Title string `json:"title"`
}

func (f *titled) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Title, rule.Required, rule.Min(5)))
}

// book's fields fail in the order it declares them, which isn't the
// alphabetical order of their names.
type book struct {
	Title  string `json:"title"`
	Pages  int    `json:"pages"`
	Author string `json:"author"`
	Blurb  string `json:"blurb"`
}

func (f *book) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Title, rule.Required),
		rule.Field(&f.Pages, rule.Required),
		rule.Field(&f.Author, rule.Required),
		rule.Field(&f.Blurb, rule.Required),
	)
}

func contentSecurityPolicy(r *web.Request, next web.Next) *web.Response {
	res := next(r.WithContext(vite.WithCSPNonce(r.Context(), "r4nd0m")))

	return res.WithHeader("Content-Security-Policy", "script-src 'nonce-r4nd0m'")
}

func shareTeam(r *web.Request, next web.Next) *web.Response {
	return next(view.Share(view.Share(r, "team", "Acme"), "plan", "Free"))
}

func upgradePlan(r *web.Request, next web.Next) *web.Response {
	return next(view.Share(r, "plan", "Pro"))
}

func shareUser(r *web.Request, next web.Next) *web.Response {
	return next(r.WithContext(context.WithValue(r.Context(), testviews.UserKey{}, "Taylor")))
}

func viewApp(debug bool) laravel.Options {
	cfg := laraveltest.Config()
	cfg.App.Debug = debug
	cfg.App.Name = "Laravel"

	return laravel.Options{
		Config:    cfg,
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts/create", func(*web.Request) *web.Response {
				return web.View("posts.create", 7)
			})
			route.Get("/posts/create/form", func(*web.Request) *web.Response {
				return web.View("posts.create", 7).Fragment("form")
			})
			route.Post("/posts", func(r *web.Request) *web.Response {
				if _, err := r.Validate[titled](); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
			route.Post("/posts/form", func(r *web.Request) *web.Response {
				if _, err := r.Validate[titled](); err != nil {
					invalid, ok := errors.AsType[*web.InputError](err)
					if !ok {
						return web.Fail(err)
					}
					return web.View("posts.create", 7).Fragment("form").WithErrors(invalid).
						WithStatus(http.StatusUnprocessableEntity)
				}
				return web.NoContent()
			})
			route.Post("/books/form", func(r *web.Request) *web.Response {
				return web.View("books.errors", nil).
					WithError("title", "That title is taken.").
					WithError("pages", "Enter a positive page count.").
					WithStatus(http.StatusUnprocessableEntity)
			})
			route.Post("/books", func(r *web.Request) *web.Response {
				if _, err := r.Validate[book](); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
			route.View("/books/create", "books.errors", nil)
			notes := "Long"
			route.View("/books/edit", "books.form", testviews.Book{Pages: 412, Notes: &notes, Rating: 2, Published: true, Tags: []string{"go"}})
			route.View("/books/new", "books.form", testviews.Book{})
			route.Get("/posts/{post}", func(*web.Request) *web.Response { return web.Text("post") }).Name("posts.show")
			route.View("/about", "about", nil).Middleware(web.MiddlewareFunc(shareUser))
			route.View("/team", "team", nil).Middleware(web.MiddlewareFunc(shareTeam))
			route.View("/team/upgraded", "team", nil).Middleware(web.MiddlewareFunc(shareTeam), web.MiddlewareFunc(upgradePlan))
			route.View("/team/none", "team", nil)
			route.View("/greeting", "greeting", nil).Middleware(auth.Session[testviews.Member]{})
			route.View("/toolbar", "toolbar", int64(1)).Middleware(auth.Session[testviews.Member]{})
			route.Get("/pages", func(r *web.Request) *web.Response {
				var q struct {
					Total int `json:"total"`
				}
				if err := r.QueryInto(&q); err != nil {
					return web.Fail(err)
				}
				return web.View("posts.pages", pagination.New([]string{"Hello"}, q.Total, r.Page(10)))
			})
			route.Post("/status", func(r *web.Request) *web.Response {
				return web.Redirect("/about").With("status", "Saved!")
			})
			route.View("/broken", "broken", nil)
			route.View("/assets", "assets", nil)
			route.View("/secure", "secure", nil).Middleware(web.MiddlewareFunc(contentSecurityPolicy))
			route.Get("/forbidden", func(*web.Request) *web.Response { return web.Abort(http.StatusForbidden) })
			route.Get("/teapot", func(*web.Request) *web.Response { return web.Abort(http.StatusTeapot) })
			route.Get("/fails", func(*web.Request) *web.Response { return web.Fail(os.ErrPermission) })
		}},
	}
}

func TestAPageFillsItsLayout(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))
	client = client.WithoutRedirects()

	client.Get("/posts/create").AssertOK().
		AssertHeader("Content-Type", "text/html; charset=utf-8").
		AssertSee(`<title>New post</title>`).
		AssertSee(`<aside><nav>Posts</nav><p>Filter posts</p></aside>`).
		AssertSee(`<section><h2>Drafts</h2><p>2 drafts</p></section><section><h2>Published</h2><p>5 posts</p></section>`).
		AssertSee(`action="http://example.com/posts/7"`).
		AssertSee(`<input type="hidden" name="_token" value="`).
		AssertSee(`<input type="hidden" name="_method" value="PUT">`).
		AssertSee(`value="Untitled"`).
		AssertSee(`<button class="btn primary" type="submit">Save</button>`)

	client.Get("/about").AssertOK().
		AssertSee(`<title>Laravel</title><aside><nav>Posts</nav></aside>`).
		AssertSee(`About us, at http://example.com/about`).
		AssertSee(`Signed in as Taylor`)
	client.Post("/status", nil).AssertRedirect("/about")
	client.Get("/about").AssertSee(`<div class="alert">Saved!</div>`)
}

func TestViewsGreetTheLoggedInUser(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	client.Get("/greeting").AssertOK().AssertSee(`<a href="/login">Log in</a>`).AssertDontSee("Signed in")
	client.ActingAs(&testviews.Member{ID: 1, Name: "Taylor"}).Get("/greeting").
		AssertOK().
		AssertSee(`<p>Signed in as Taylor</p>`).
		AssertDontSee("Log in")
}

func TestViewsShowWhatAMiddlewareShared(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	client.Get("/team").AssertOK().AssertSee("Acme on Free")
	client.Get("/team/upgraded").AssertOK().AssertSee("Acme on Pro")
	client.Get("/team/none").AssertOK().AssertSee("No team on").AssertDontSee("no value")
}

func TestViewsShowWhatTheUserMayDo(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	client.Get("/toolbar").AssertOK().
		AssertSee(`<a href="/login">Log in</a>`).
		AssertSee(`<span>Read only</span>`).
		AssertDontSee("Signed in").
		AssertDontSee("Edit")
	client.ActingAs(&testviews.Member{ID: 1, Name: "Taylor"}).Get("/toolbar").AssertOK().
		AssertSee(`<p>Signed in as Taylor</p><a href="/edit">Edit</a>`).
		AssertDontSee("Log in").
		AssertDontSee("Read only")
	client.ActingAs(&testviews.Member{ID: 2, Name: "Jess"}).Get("/toolbar").AssertOK().
		AssertSee(`<p>Signed in as Jess</p><span>Read only</span>`).
		AssertDontSee("Edit")
}

func TestViewsLinkToTheOtherPages(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	page := client.Get("/pages?total=30&page=2").AssertOK()
	for _, want := range []string{
		`<a href="http://example.com/pages?page=1" rel="prev"`,
		`<span aria-current="page" class="`,
		`>2</span>`,
		`<a href="http://example.com/pages?page=3" rel="next"`,
		`>Next »</a>`,
	} {
		page.AssertSee(want)
	}

	client.Get("/pages?total=30").AssertOK().
		AssertSee(`<span aria-disabled="true" class="rounded-md border border-gray-200 px-3 py-1.5 text-sm text-gray-400">« Previous</span>`)
	client.Get("/pages?total=5").AssertOK().AssertSee("<p>Hello</p>").AssertDontSee("<nav")
}

func TestAFormShowsItsErrorsAndOldInput(t *testing.T) {
	client := laraveltest.New(t, viewApp(false)).WithoutRedirects().From("/posts/create")

	client.Post("/posts", url.Values{"title": {"<b>"}}).AssertRedirect("/posts/create")

	client.Get("/posts/create").AssertOK().
		AssertSee(`value="&lt;b&gt;"`).
		AssertSee(`<p>The title field must be at least 5 characters.</p>`)

	// Flash data lasts one request.
	client.Get("/posts/create").AssertDontSee(`<p>The title`)

	// A field the user emptied stays empty, rather than showing its default.
	client.Post("/posts", url.Values{"title": {""}}).AssertRedirect("/posts/create")
	client.Get("/posts/create").AssertSee(`<input name="title" value="">`)
}

func TestAFormMayShowItsErrorsInPlace(t *testing.T) {
	client := laraveltest.New(t, viewApp(false)).WithoutRedirects().From("/posts/create")

	// The session flashes one error, and the response gives the view another.
	client.Post("/posts", url.Values{"title": {"<b>"}}).AssertRedirect("/posts/create")
	res := client.Post("/posts/form", url.Values{"title": {""}}).AssertStatus(http.StatusUnprocessableEntity).
		AssertSee(`<p>The title field is required.</p>`).
		AssertDontSee(`at least 5 characters`)
	if !strings.HasPrefix(res.Body, "<form") {
		t.Errorf("the response is %q, want the form alone", res.Body)
	}

	client.Post("/books/form", nil).AssertStatus(http.StatusUnprocessableEntity).
		AssertSee("<ul><li>That title is taken.</li><li>Enter a positive page count.</li></ul>")
}

func TestErrorsListInTheOrderTheFormDeclaresItsFields(t *testing.T) {
	client := laraveltest.New(t, viewApp(false)).WithoutRedirects().From("/books/create")

	client.Post("/books", nil).AssertRedirect("/books/create")

	client.Get("/books/create").AssertSee("<ul>" +
		"<li>The title field is required.</li>" +
		"<li>The pages field is required.</li>" +
		"<li>The author field is required.</li>" +
		"<li>The blurb field is required.</li>" +
		"</ul>")
}

func TestAFragmentRendersOnlyItself(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	res := client.Get("/posts/create/form").AssertOK()
	if !strings.HasPrefix(res.Body, "<form") || !strings.HasSuffix(res.Body, "</form>") {
		t.Errorf("the fragment rendered %q", res.Body)
	}
}

func TestAViewThatFailsIsAServerError(t *testing.T) {
	client := laraveltest.New(t, viewApp(true))

	client.Get("/broken").AssertStatus(http.StatusInternalServerError).AssertSee(`no route is named &#34;nope&#34;`)
}

func TestTwoViewsWithOneNameStopTheApplication(t *testing.T) {
	views := fstest.MapFS{
		"invoices/v2.html": {Data: []byte("<h1>Flat</h1>")},
		"invoices.v2.html": {Data: []byte("<h1>Dotted</h1>")},
	}

	_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Env: config.NewEnv(nil), Views: views})
	if err == nil || !strings.Contains(err.Error(), "resources/views/invoices/v2.html and resources/views/invoices.v2.html are both named invoices.v2") {
		t.Errorf("New returned %v, want an error naming both files", err)
	}
}

func TestErrorViewsReplaceTheBuiltInPage(t *testing.T) {
	client := laraveltest.New(t, viewApp(false))

	client.Get("/nothing-here").AssertNotFound().AssertSee("<h1>404: we lost that page</h1>")
	// A page for every client error, as errors/4xx.html is in Laravel.
	client.Get("/forbidden").AssertForbidden().AssertSee("<h1>Client error 403: Forbidden</h1>")
	client.Get("/fails").AssertStatus(http.StatusInternalServerError).
		AssertSee("<h1>Something broke 500: Server Error</h1><p>Server Error</p>")
	// A status without a view of its own falls back to its class's.
	client.Post("/about", nil).AssertStatus(http.StatusMethodNotAllowed).AssertSee("<h1>Client error 405: Method Not Allowed</h1>")
	// The 418 view fails, so the built-in page shows instead.
	client.Get("/teapot").AssertStatus(http.StatusTeapot).AssertDontSee("broken")
	// JSON clients keep JSON.
	client.GetJSON("/nothing-here").AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})

	// Without error views, the built-in page shows.
	laraveltest.New(t, laravel.Options{Config: laraveltest.Config()}).Get("/nothing-here").AssertNotFound().AssertSee("<title>404 Not Found</title>")
}

func TestViewsLoadTheViteBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "public", "build", ".vite"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	options := viewApp(false)

	client := laraveltest.New(t, options)
	client.Get("/assets").AssertOK().AssertSee("<!-- Vite manifest not found -->")
	if html, err := view.Render(client.Context(), "asset", "resources/images/logo.png"); string(html) != `<img src="">` || err != nil {
		t.Errorf("without a build, viteAsset rendered %q, %v, want no URL and no error", html, err)
	}

	manifest := `{"resources/js/app.tsx": {"file": "assets/app-4f2a.js"}, "resources/images/logo.png": {"file": "assets/logo-9c1b.png"}}`
	if err := os.WriteFile(filepath.Join(dir, "public", "build", ".vite", "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	// A new application, since outside debug mode the first answer is kept.
	client = laraveltest.New(t, options)
	client.Get("/assets").AssertOK().
		AssertSee(`<script type="module" src="/build/assets/app-4f2a.js"></script>`).
		AssertDontSee("EventSource")
	if html, err := view.Render(client.Context(), "asset", "resources/images/logo.png"); string(html) != `<img src="/build/assets/logo-9c1b.png">` || err != nil {
		t.Errorf("viteAsset rendered %q, %v, want the build's copy", html, err)
	}
	if _, err := view.Render(client.Context(), "asset", "resources/images/missing.png"); err == nil {
		t.Error("for a file the build doesn't have, viteAsset returned no error")
	}
}

func TestViewsGiveTheirScriptsTheRequestsNonce(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "public", "build", "manifest.json")
	if err := os.MkdirAll(filepath.Dir(manifest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte(`{"resources/js/app.tsx": {"file": "assets/app.js"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	client := laraveltest.New(t, viewApp(false))
	client.Get("/secure").AssertOK().
		AssertHeader("Content-Security-Policy", "script-src 'nonce-r4nd0m'").
		AssertSee(`<script type="module" src="/build/assets/app.js" nonce="r4nd0m"></script><script nonce="r4nd0m">start()</script>`)
	client.Get("/assets").AssertOK().AssertDontSee("nonce")
}

func TestPagesReloadWhenTheApplicationOrAViewChanges(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "public", "hot"), []byte("http://localhost:5173"), 0o644); err != nil {
		t.Fatal(err)
	}
	views := filepath.Join(base, "resources", "views")
	if err := os.MkdirAll(views, 0o755); err != nil {
		t.Fatal(err)
	}
	assets := filepath.Join(views, "assets.html")
	if err := os.WriteFile(assets, []byte(`{{vite "resources/js/app.tsx"}}<p>First</p>`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)

	options := viewApp(true)
	options.Config.App.BasePath = base
	app, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	get := func(path string) string {
		res, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return string(body)
	}

	page := get("/assets")
	if !strings.Contains(page, `new EventSource("/_laravel/reload")`) || !strings.Contains(page, "<p>First</p>") {
		t.Fatalf("in debug mode, the page is %s", page)
	}
	_, rest, _ := strings.Cut(page, `let version = "`)
	rendered, _, _ := strings.Cut(rest, `"`)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/_laravel/reload", nil)
	res, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	events := bufio.NewReader(res.Body)
	next := func() string {
		for {
			line, err := events.ReadString('\n')
			if err != nil {
				t.Fatalf("reading the stream: %v", err)
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				return strings.TrimSpace(data)
			}
		}
	}

	if first := next(); first != rendered {
		t.Errorf("the stream's version is %q, want the page's %q", first, rendered)
	}
	later := time.Now().Add(time.Second)
	if err := os.WriteFile(assets, []byte(`{{vite "resources/js/app.tsx"}}<p>Second</p>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(assets, later, later); err != nil {
		t.Fatal(err)
	}
	if changed := next(); changed == rendered {
		t.Errorf("after a view changed, the stream sent the page's own version %q", changed)
	}
	// The running application reads the changed view.
	if page := get("/assets"); !strings.Contains(page, "<p>Second</p>") {
		t.Errorf("after the view changed, the page is %s", page)
	}

	// Outside debug mode there is no stream.
	laraveltest.New(t, viewApp(false)).Get("/_laravel/reload").AssertNotFound()
}

func TestAFormShowsAModelsValuesUntilItsSubmitted(t *testing.T) {
	client := laraveltest.New(t, viewApp(false)).WithoutRedirects().From("/books/edit")

	client.Get("/books/edit").AssertOK().
		AssertSee(`<input name="pages" value="412">`).
		AssertSee(`<input name="notes" value="Long">`).
		AssertSee(`<option value="1">1</option><option value="2" selected>2</option><option value="3">3</option>`).
		AssertSee(`<input type="checkbox" name="published" value="1" checked>`).
		AssertSee(`value="go" checked><input type="checkbox" name="tags[]" value="php"><input type="checkbox" name="tags[]" value="rust">`)
	client.Get("/books/new").AssertOK().
		AssertSee(`<input name="notes" value="">`).
		AssertSee(`<option value="0" selected>0</option>`).
		AssertSee(`<input type="checkbox" name="published" value="1">`)

	client.Post("/books", url.Values{
		"pages":     {"9"},
		"notes":     {""},
		"rating":    {"3"},
		"published": {"0"},
		"tags[]":    {"php", "rust"},
	}).AssertRedirect("/books/edit")

	client.Get("/books/edit").AssertOK().
		AssertSee(`<input name="pages" value="9">`).
		AssertSee(`<input name="notes" value="">`).
		AssertSee(`<option value="2">2</option><option value="3" selected>3</option>`).
		AssertSee(`<input type="checkbox" name="published" value="1">`).
		AssertSee(`value="go"><input type="checkbox" name="tags[]" value="php" checked><input type="checkbox" name="tags[]" value="rust" checked>`)
}

// failures is a testing.TB that keeps the failures reported to it, to test
// assertions that should fail.
type failures struct {
	testing.TB
	reported []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.reported = append(f.reported, fmt.Sprintf(format, args...))
}

func TestAssertRendersComparesTheViewAndItsData(t *testing.T) {
	client := laraveltest.New(t, viewApp(false)).WithoutRedirects().From("/posts/create")

	// The view reads a user that middleware put on the context.
	client.Get("/about").AssertRenders("about", nil)

	// The view reads the errors and input that the failed form flashed.
	client.Post("/posts", url.Values{"title": {"<b>"}})
	client.Get("/posts/create").AssertSee("at least 5 characters").AssertRenders("posts.create", 7)

	// A fragment is compared with the same fragment.
	client.Get("/posts/create/form").AssertRenders("posts.create", 7)

	failing := &failures{TB: t}
	other := laraveltest.New(failing, viewApp(false))
	other.Get("/posts/create").AssertRenders("posts.create", 8)
	other.Get("/about").AssertRenders("posts.create", 7)
	other.Get("/posts/7").AssertRenders("about", nil)
	want := []string{"they differ at byte", "they differ at byte", "the response rendered no view"}
	if len(failing.reported) != len(want) {
		t.Fatalf("%d assertions failed, want %d: %q", len(failing.reported), len(want), failing.reported)
	}
	for i, text := range want {
		if !strings.Contains(failing.reported[i], text) {
			t.Errorf("failure %d is %q, want it to contain %q", i, failing.reported[i], text)
		}
	}
	if !strings.Contains(failing.reported[0], `want: ...`) || !strings.Contains(failing.reported[0], `posts/8`) {
		t.Errorf("the failure doesn't show where the views differ: %s", failing.reported[0])
	}
}

func TestTheLiveReloadScriptGetsTheRequestsNonce(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "public", "hot"), []byte("http://localhost:5173"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)

	options := viewApp(true)
	options.Config.App.BasePath = base
	client := laraveltest.New(t, options)
	client.Get("/secure").AssertOK().AssertSee(`<script type="module" nonce="r4nd0m">`)
	client.Get("/assets").AssertOK().AssertSee(`<script type="module">`).AssertDontSee("nonce")
}
