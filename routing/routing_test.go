package routing_test

import (
	"bytes"
	"context"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// say returns a handler that answers with text and the given path values.
func say(text string, params ...string) web.Handler {
	return func(r *web.Request) *web.Response {
		said := text
		for _, name := range params {
			said += " " + name + "=" + r.PathValue(name)
		}

		return web.Text(said)
	}
}

func tag(name string) web.Middleware {
	return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		res := next(r)
		res.Header.Add("X-Ran", name)

		return res
	})
}

// serve returns a client for the routes that register adds.
func serve(t *testing.T, register func(route *routing.Router)) *webtest.Client {
	t.Helper()

	router := routing.New()
	register(router)
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}

	return webtest.New(t, kernel(handler, router))
}

type routeScope struct {
	cfg    *config.Config
	logger *slog.Logger
	urls   *urls.Generator
}

func (s routeScope) Config() *config.Config { return s.cfg }
func (s routeScope) Logger() *slog.Logger   { return s.logger }
func (s routeScope) URLs() *urls.Generator  { return s.urls }

func kernel(handler web.Handler, router *routing.Router) *web.Kernel {
	cfg := config.Default()
	logger := slog.New(slog.DiscardHandler)
	generator := &urls.Generator{Root: cfg.App.URL, Lookup: router.Lookup}

	return &web.Kernel{
		Config:  cfg,
		Handler: handler,
		Logger:  logger,
		Scope: func(r *web.Request) context.Context {
			return scope.With(r.Context(), routeScope{
				cfg:    cfg,
				logger: logger,
				urls:   generator.WithRoot(r.Root()),
			})
		},
	}
}

func TestRoutesMatchByMethodAndPath(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Get("/", say("home"))
		route.Get("/users/{user}", say("show", "user"))
		route.Get("/users/create", say("create"))
		route.Post("/users", say("store"))
		route.Match([]string{http.MethodPut, http.MethodPatch}, "/users/{user}", say("update", "user"))
		route.Match([]string{"get", "post"}, "/search", say("search"))
		route.Any("/anything", say("any"))
		route.Get("/files/{path...}", say("file", "path"))
	})

	client.Get("/").AssertOK().AssertSee("home")
	client.Get("/users/7").AssertSee("show user=7")
	client.Get("/users/7/").AssertSee("show user=7")
	client.Get("/users/a%2Fb").AssertSee("show user=a/b")
	client.Get("/users/a%2F").AssertSee("show user=a/")
	client.Get("/users/create").AssertSee("create")
	client.Post("/users", nil).AssertSee("store")
	client.Put("/users/7", nil).AssertSee("update user=7")
	client.Patch("/users/7", nil).AssertSee("update user=7")
	client.Get("/search").AssertSee("search")
	client.Post("/search", nil).AssertSee("search")
	client.Delete("/anything").AssertSee("any")
	client.Get("/files/reports/2026/q1.pdf").AssertSee("file path=reports/2026/q1.pdf")
	client.Get("/files").AssertNotFound()
	client.Get("/missing").AssertNotFound()
	client.Get("/users//7").AssertNotFound()

	head := client.Head("/users/7").AssertOK()
	if len(head.Body) != 0 {
		t.Errorf("HEAD body = %q, want none", head.Body)
	}
}

func TestAPathWithoutARouteForTheMethodIsA405(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Get("/users", say("index"))
		route.Post("/users", say("store"))
	})

	client.Delete("/users").AssertStatus(http.StatusMethodNotAllowed).AssertHeader("Allow", "GET, HEAD, POST")

	request, _ := http.NewRequest(http.MethodOptions, "/users", nil)
	client.Do(request).AssertOK().AssertHeader("Allow", "GET, HEAD, POST")
}

func TestA405OnAJSONRouteIsJSON(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Prefix("/api").JSON().Get("/users", say("index"))
		route.Get("/users", say("index"))
		route.Get("/orders", say("index"))
		route.JSON().Post("/orders", say("store"))
	})

	client.Post("/api/users", nil).AssertStatus(http.StatusMethodNotAllowed).
		AssertHeader("Allow", "GET, HEAD").AssertJSON(map[string]any{"message": "Method Not Allowed"})
	client.Post("/users", nil).AssertStatus(http.StatusMethodNotAllowed).AssertSee("<!DOCTYPE html>")
	client.Delete("/orders").AssertStatus(http.StatusMethodNotAllowed).
		AssertHeader("Allow", "GET, HEAD, POST").AssertJSON(map[string]any{"message": "Method Not Allowed"})
}

func TestOptionalParametersMayBeLeftOut(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Get("/posts/{year?}/{month?}", say("posts", "year", "month"))
		route.Get("/{page?}", say("page", "page"))
		route.Domain("{account}.example.com").Prefix("/docs").Get("/{page?}", say("docs", "account", "page"))
	})

	client.Get("/posts").AssertSee("posts year= month=")
	client.Get("/posts/2026").AssertSee("posts year=2026 month=")
	client.Get("/posts/2026/11").AssertSee("posts year=2026 month=11")
	client.Get("/posts/2026/11/10").AssertNotFound()
	client.Get("/").AssertSee("page page=")
	client.Get("/about").AssertSee("page page=about")

	for path, want := range map[string]string{"/docs": "docs account=acme page=", "/docs/install": "docs account=acme page=install"} {
		request, _ := http.NewRequest(http.MethodGet, "http://acme.example.com"+path, nil)
		client.Do(request).AssertSee(want)
	}
}

func TestRoutersScopeRoutes(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		admin := route.Prefix("/admin").Middleware(tag("auth"))
		admin.Get("/", say("dashboard"))
		admin.Prefix("users").Middleware(tag("audit")).Group(func(route *routing.Router) {
			route.Get("/{user}", say("admin user", "user")).Middleware(tag("route"))
			route.Without(tag("auth")).Get("/", say("admin users"))
		})
		route.Get("/open", say("open"))
	})

	client.Get("/admin").AssertSee("dashboard").AssertHeader("X-Ran", "auth")

	res := client.Get("/admin/users/7").AssertSee("admin user user=7")
	if diff := cmp.Diff([]string{"route", "audit", "auth"}, res.Header.Values("X-Ran")); diff != "" {
		t.Errorf("middleware ran in the wrong order (-want +got):\n%s", diff)
	}

	client.Get("/open").AssertHeaderMissing("X-Ran")
}

type audit struct{ header string }

func (a audit) Handle(r *web.Request, next web.Next) *web.Response {
	return next(r).WithHeader(a.header, "1")
}

func TestWithoutSkipsMiddlewareByType(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		audited := route.Middleware(audit{header: "X-Audit"})
		audited.Get("/audited", say("audited"))
		audited.Get("/skipped", say("skipped")).Without(audit{})
		audited.Without(audit{}).Get("/skipped-by-router", say("skipped")).Middleware(audit{header: "X-Late"})
	})

	client.Get("/audited").AssertHeader("X-Audit", "1")
	client.Get("/skipped").AssertHeaderMissing("X-Audit")
	client.Get("/skipped-by-router").AssertHeaderMissing("X-Audit").AssertHeaderMissing("X-Late")
}

func poweredBy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Powered-By", "Laravel")
		next.ServeHTTP(w, r)
	})
}

func noSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func TestWithoutSkipsAStandardMiddlewareByItsFunction(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		wrapped := route.Middleware(web.WrapMiddleware(poweredBy), web.WrapMiddleware(noSniff))
		wrapped.Get("/both", say("both"))
		wrapped.Get("/sniffable", say("sniffable")).Without(web.WrapMiddleware(noSniff))
	})

	client.Get("/both").AssertHeader("X-Powered-By", "Laravel").AssertHeader("X-Content-Type-Options", "nosniff")
	client.Get("/sniffable").AssertHeader("X-Powered-By", "Laravel").AssertHeaderMissing("X-Content-Type-Options")
}

func TestDomainsRouteByHost(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Domain("{account}.example.com").Group(func(route *routing.Router) {
			route.Get("/", say("account", "account"))
			route.Get("/users/{user}", say("account user", "account", "user")).Name("accounts.users.show")
		})
		route.Domain("admin.example.com").Get("/", say("admin"))
		route.Get("/", say("home"))
		route.Get("/about", say("about"))
	})

	on := func(host, path string) *webtest.Response {
		request, _ := http.NewRequest(http.MethodGet, "http://"+host+path, nil)

		return client.Do(request)
	}

	on("admin.example.com", "/").AssertSee("admin").AssertDontSee("account")
	on("Acme.Example.com:8080", "/").AssertSee("account account=acme")
	on("acme.example.com", "/users/7").AssertSee("account user account=acme user=7")
	on("example.com", "/").AssertSee("home")
	on("acme.example.com", "/about").AssertSee("about")
	on("a.b.example.com", "/users/7").AssertNotFound()
}

func TestRedirectsReuseTheRoutesParameters(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Redirect("/here", "/there")
		route.PermanentRedirect("/blog/{slug...}", "https://blog.example.com/{slug...}")
		route.Redirect("/u/{user}", "/users/{user}/profile")
		route.Redirect("/old/{page?}", "/posts/{page?}?from=old")
		route.Redirect("/start/{step?}", "/{step?}")
	})
	client = client.WithoutRedirects()

	client.Get("/here").AssertStatus(http.StatusFound).AssertHeader("Location", "/there")
	client.Post("/here", nil).AssertStatus(http.StatusFound)
	client.Get("/blog/2026/a%20b").AssertStatus(http.StatusMovedPermanently).AssertHeader("Location", "https://blog.example.com/2026/a%20b")
	client.Get("/u/7").AssertHeader("Location", "/users/7/profile")
	client.Get("/old").AssertHeader("Location", "/posts?from=old")
	client.Get("/old/2").AssertHeader("Location", "/posts/2?from=old")
	client.Get("/start").AssertHeader("Location", "/")
}

func TestWildcardRedirectsCannotEscapeToAnotherHost(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Redirect("/old/{slug...}", "/{slug...}")
		route.PermanentRedirect("/blog/{slug...}", "https://blog.example.com/{slug...}")
	})
	client = client.WithoutRedirects()

	client.Get("/old/%2Fevil.com").AssertStatus(http.StatusFound).AssertHeader("Location", "/%2Fevil.com")
	client.Get("/old/%2F%2Fevil.com/phish").AssertStatus(http.StatusFound).AssertHeader("Location", "/%2F%2Fevil.com/phish")
	client.Get("/old/%2F").AssertStatus(http.StatusFound).AssertHeader("Location", "/%2F")
	client.Get("/old/2026/a%20b").AssertStatus(http.StatusFound).AssertHeader("Location", "/2026/a%20b")
	client.Get("/blog/%2Fevil.com").AssertStatus(http.StatusMovedPermanently).AssertHeader("Location", "https://blog.example.com/%2Fevil.com")
}

func TestResourcesRegisterTheConventionalRoutes(t *testing.T) {
	router := routing.New()
	router.Resource("blog-posts", routing.Resource{
		Index:   say("index"),
		Create:  say("create"),
		Store:   say("store"),
		Show:    say("show", "blog_post"),
		Edit:    say("edit", "blog_post"),
		Update:  say("update", "blog_post"),
		Destroy: say("destroy", "blog_post"),
	})
	router.Resource("people", routing.Resource{Show: say("show", "person")})
	router.Resource("news", routing.Resource{Show: say("show", "news")})
	router.Resource("statuses", routing.Resource{Show: say("show", "status")})
	router.Resource("categories", routing.Resource{Show: say("show", "slug"), Parameter: "slug"})
	admin := router.Prefix("/admin").Name("admin.")
	admin.Resource("people", routing.Resource{Index: say("admin people")})
	admin.Name("reports.").Get("/reports", say("reports")).Name("index")
	router.Singleton("/profile/", routing.Singleton{
		Create:  say("create profile"),
		Store:   say("store profile"),
		Show:    say("show profile"),
		Edit:    say("edit profile"),
		Update:  say("update profile"),
		Destroy: say("destroy profile"),
	})
	router.Prefix("/users/{user}").Name("users.").Singleton("avatar", routing.Singleton{Show: say("avatar", "user")})

	var got []string
	for _, route := range router.Routes() {
		got = append(got, strings.Join(route.Methods, "|")+" "+route.URI+" "+route.Name)
	}
	want := []string{
		"GET|HEAD /blog-posts blog-posts.index",
		"GET|HEAD /blog-posts/create blog-posts.create",
		"POST /blog-posts blog-posts.store",
		"GET|HEAD /blog-posts/{blog_post} blog-posts.show",
		"GET|HEAD /blog-posts/{blog_post}/edit blog-posts.edit",
		"PUT|PATCH /blog-posts/{blog_post} blog-posts.update",
		"DELETE /blog-posts/{blog_post} blog-posts.destroy",
		"GET|HEAD /people/{person} people.show",
		"GET|HEAD /news/{news} news.show",
		"GET|HEAD /statuses/{status} statuses.show",
		"GET|HEAD /categories/{slug} categories.show",
		"GET|HEAD /admin/people admin.people.index",
		"GET|HEAD /admin/reports admin.reports.index",
		"GET|HEAD /profile/create profile.create",
		"POST /profile profile.store",
		"GET|HEAD /profile profile.show",
		"GET|HEAD /profile/edit profile.edit",
		"PUT|PATCH /profile profile.update",
		"DELETE /profile profile.destroy",
		"GET|HEAD /users/{user}/avatar users.avatar.show",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("routes (-want +got):\n%s", diff)
	}

	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	client := webtest.New(t, kernel(handler, router))
	client.Get("/blog-posts/create").AssertSee("create")
	client.Patch("/blog-posts/7", nil).AssertSee("update blog_post=7")
	client.Delete("/blog-posts/7").AssertSee("destroy blog_post=7")
	client.Get("/admin/people").AssertSee("admin people")
	client.Put("/profile", nil).AssertSee("update profile")
	client.Get("/profile/edit").AssertSee("edit profile")
	client.Get("/users/7/avatar").AssertSee("avatar user=7")
}

func TestRoutesDescribeTheirHandlers(t *testing.T) {
	router := routing.New()
	router.Get("/users/{user}", showUser).Name("users.show")
	router.Domain("{account}.example.com").Post("/", say("closure"))
	router.Handle("/metrics", http.NotFoundHandler())
	router.Redirect("/here", "/there")
	router.View("/about", "about", nil)
	router.Inertia("/pricing", "Pricing")
	router.Fallback(say("fallback"))
	router.Prefix("/api").Fallback(showUser)
	audited := router.Middleware(&audit{}, web.WrapMiddleware(poweredBy), web.MiddlewareFunc(pass))
	audited.Get("/audited", showUser).Middleware(tag("route")).Without(web.MiddlewareFunc(pass))

	got := router.Routes()
	want := []web.Route{
		{Name: "users.show", URI: "/users/{user}", Methods: []string{"GET", "HEAD"}, Handler: "go.laravel.com/routing_test.showUser"},
		{URI: "/", Domain: "{account}.example.com", Methods: []string{"POST"}, Handler: "go.laravel.com/routing_test.say.func1"},
		{URI: "/metrics", Handler: "http.HandlerFunc", Standard: true},
		{URI: "/here", Handler: "redirect to /there"},
		{URI: "/about", Methods: []string{"GET", "HEAD"}, Handler: "view"},
		{URI: "/pricing", Methods: []string{"GET", "HEAD"}, Handler: "inertia Pricing"},
		{
			URI:        "/audited",
			Methods:    []string{"GET", "HEAD"},
			Handler:    "go.laravel.com/routing_test.showUser",
			Middleware: []string{"go.laravel.com/routing_test.audit", "go.laravel.com/routing_test.poweredBy", "go.laravel.com/routing_test.tag.func1"},
		},
		{URI: "/{fallback...}", Methods: []string{"GET", "HEAD"}, Handler: "go.laravel.com/routing_test.say.func1"},
		{URI: "/api/{fallback...}", Methods: []string{"GET", "HEAD"}, Handler: "go.laravel.com/routing_test.showUser"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("routes (-want +got):\n%s", diff)
	}
}

func showUser(*web.Request) *web.Response { return web.Text("user") }

func pass(r *web.Request, next web.Next) *web.Response { return next(r) }

func TestNamedRoutesGenerateURLs(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Get("/users/{user}", say("show")).Name("users.show")
		route.Domain("{account}.example.com").Get("/posts/{post?}", say("posts")).Name("posts")
		route.Get("/link", func(r *web.Request) *web.Response {
			user, err := urls.Route(r, "users.show", "user", 7, "tab", "posts")
			if err != nil {
				return web.Fail(err)
			}
			posts, err := urls.Route(r, "posts", "account", "acme")
			if err != nil {
				return web.Fail(err)
			}

			return web.Text(user + " " + posts + " " + r.Route().Name)
		}).Name("link")
		route.Get("/go", func(r *web.Request) *web.Response {
			return web.RedirectRoute("users.show", "user", 7)
		})
	})

	client.Get("/link").AssertSee("http://example.com/users/7?tab=posts http://acme.example.com/posts link")
	client.Get("/go").AssertRedirect("http://example.com/users/7")
}

func TestTheHandlerSeesItsRouteAndGlobalMiddlewareSeesNone(t *testing.T) {
	router := routing.New()
	router.Get("/users/{user}", func(r *web.Request) *web.Response {
		route := r.Route()

		return web.Text(route.Name + " " + route.URI + " " + r.Pattern)
	}).Name("users.show")
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}

	var before, after string
	global := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		before = r.Route().Name
		res := next(r)
		after = r.Route().Name

		return res
	})

	webtest.New(t, kernel(handler.Through(global), router)).Get("/users/7").
		AssertSee("users.show /users/{user} GET /users/{user}")
	if before != "" || after != "users.show" {
		t.Errorf("route name in global middleware = %q before and %q after, want none and users.show", before, after)
	}
}

func TestAMalformedBodyFailsBeforeTheHandler(t *testing.T) {
	called := false
	client := serve(t, func(route *routing.Router) {
		route.Post("/users", func(r *web.Request) *web.Response {
			called = true

			return web.NoContent()
		})
	})

	request, _ := http.NewRequest(http.MethodPost, "/users", strings.NewReader(`{"name":`))
	request.Header.Set("Content-Type", "application/json")
	client.Do(request).AssertStatus(http.StatusBadRequest)
	if called {
		t.Error("the handler ran with a body that couldn't be read")
	}
}

func TestJSONRoutersAnswerErrorsAsJSON(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		fail := func(r *web.Request) *web.Response { return web.Abort(http.StatusForbidden) }
		route.Prefix("/api").JSON().Get("/secret", fail)
		route.Get("/secret", fail)
	})

	client.Get("/api/secret").AssertForbidden().AssertJSON(map[string]any{"message": "Forbidden"})
	client.Get("/secret").AssertForbidden().AssertSee("<!DOCTYPE html>")
}

func TestFallbacksAnswerUnmatchedRequestsUnderTheirPrefix(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Get("/users", say("users"))
		route.Fallback(say("site fallback", "fallback"))
		route.Prefix("/api").Middleware(tag("api")).Fallback(say("api fallback", "fallback"))
		route.Domain("{account}.example.com").Fallback(say("account fallback", "account"))
		route.Prefix("/teams/{team}").Fallback(say("team fallback", "team"))
		route.Prefix("/docs/{version?}").Fallback(say("docs fallback", "version"))
	})

	client.Get("/docs").AssertSee("docs fallback version=")
	client.Get("/docs/12/missing").AssertSee("docs fallback version=12")

	client.Get("/nope/again").AssertSee("site fallback fallback=nope/again")
	client.Get("/api/users/7").AssertSee("api fallback fallback=users/7").AssertHeader("X-Ran", "api")
	client.Get("/api").AssertSee("api fallback fallback=")
	client.Get("/apinope").AssertSee("site fallback fallback=apinope")
	client.Delete("/users").AssertStatus(http.StatusMethodNotAllowed)

	client.Get("/teams/7/nope").AssertSee("team fallback team=7")
	client.Get("/teams/7").AssertSee("team fallback team=7")
	client.Get("/api/../users/7").AssertSee("site fallback")

	request, _ := http.NewRequest(http.MethodGet, "http://acme.example.com/nope", nil)
	client.Do(request).AssertSee("account fallback account=acme")
}

func TestFallbacksOnlyHandleGetAndHead(t *testing.T) {
	t.Run("single host", func(t *testing.T) {
		client := serve(t, func(route *routing.Router) {
			route.Get("/users", say("users"))
			route.Middleware(tag("site")).Fallback(say("site fallback", "fallback"))
			route.Prefix("/api").JSON().Middleware(tag("api")).Fallback(say("api fallback", "fallback"))
		})

		client.Get("/missing").AssertOK().AssertSee("site fallback fallback=missing").AssertHeader("X-Ran", "site")
		client.Head("/missing").AssertOK().AssertHeader("X-Ran", "site")
		client.Get("/api/missing").AssertOK().AssertSee("api fallback fallback=missing").AssertHeader("X-Ran", "api")
		client.Head("/api/missing").AssertOK().AssertHeader("X-Ran", "api")

		for _, method := range []string{http.MethodPost, http.MethodDelete, http.MethodOptions} {
			req, _ := http.NewRequest(method, "/missing", nil)
			client.Do(req).AssertNotFound().AssertHeaderMissing("X-Ran").AssertHeaderMissing("Allow").AssertSee("<!DOCTYPE html>")

			apiReq, _ := http.NewRequest(method, "/api/missing", nil)
			client.Do(apiReq).AssertNotFound().AssertHeaderMissing("X-Ran").AssertHeaderMissing("Allow").AssertJSON(map[string]any{"message": "Not Found"})
		}

		client.Post("/users", url.Values{}).AssertStatus(http.StatusMethodNotAllowed).AssertHeader("Allow", "GET, HEAD")
		opt, _ := http.NewRequest(http.MethodOptions, "/users", nil)
		client.Do(opt).AssertOK().AssertHeader("Allow", "GET, HEAD")
	})

	t.Run("multi host", func(t *testing.T) {
		client := serve(t, func(route *routing.Router) {
			route.Domain("admin.example.com").Get("/users", say("admin users"))
			route.Domain("{account}.example.com").JSON().Middleware(tag("account")).Fallback(say("account fallback", "account", "fallback"))
			route.Middleware(tag("site")).Fallback(say("site fallback", "fallback"))
		})

		getReq, _ := http.NewRequest(http.MethodGet, "http://acme.example.com/missing", nil)
		client.Do(getReq).AssertOK().AssertSee("account fallback account=acme fallback=missing").AssertHeader("X-Ran", "account")

		headReq, _ := http.NewRequest(http.MethodHead, "http://acme.example.com/missing", nil)
		client.Do(headReq).AssertOK().AssertHeader("X-Ran", "account")

		postReq, _ := http.NewRequest(http.MethodPost, "http://acme.example.com/missing", nil)
		client.Do(postReq).AssertNotFound().AssertHeaderMissing("X-Ran").AssertHeaderMissing("Allow").AssertJSON(map[string]any{"message": "Not Found"})

		otherHead, _ := http.NewRequest(http.MethodHead, "http://other.test/missing", nil)
		client.Do(otherHead).AssertOK().AssertHeader("X-Ran", "site")

		otherPost, _ := http.NewRequest(http.MethodPost, "http://other.test/missing", nil)
		client.Do(otherPost).AssertNotFound().AssertHeaderMissing("X-Ran").AssertHeaderMissing("Allow").AssertSee("<!DOCTYPE html>")
	})
}

func TestStaticFilesAreServedAfterRoutesAndBeforeTheFallback(t *testing.T) {
	public := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(public, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("robots.txt", "robots file")
	write("docs/index.html", "docs index")
	write("build/app.css", "body{}")
	write("release notes/index.html", "notes")
	write("../secret.txt", "secret")

	router := routing.New()
	router.Static(public)
	router.Get("/robots.txt", say("robots route"))
	router.Fallback(say("fallback"))
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	k := kernel(handler, router)
	k.Public = public
	client := webtest.New(t, k)
	client = client.WithoutRedirects()

	client.Get("/robots.txt").AssertSee("robots route")
	client.Get("/build/app.css").AssertOK().AssertSee("body{}").AssertHeader("Content-Type", "text/css; charset=utf-8")
	client.Get("/docs").AssertStatus(http.StatusMovedPermanently).AssertHeader("Location", "/docs/")
	client.Get("/docs?page=2").AssertHeader("Location", "/docs/?page=2")
	client.Get("/release%20notes").AssertHeader("Location", "/release%20notes/")
	client.Get("/docs/").AssertSee("docs index")
	client.Get("/build").AssertSee("fallback")
	client.Get("/build/").AssertSee("fallback")
	client.Post("/build/app.css", url.Values{}).AssertNotFound()

	request, _ := http.NewRequest(http.MethodGet, "/build/../../"+filepath.Base(filepath.Dir(public))+"/secret.txt", nil)
	request.URL.Path = "/../secret.txt"
	client.Do(request).AssertSee("fallback")
}

func TestStandardHandlersMountAsRoutes(t *testing.T) {
	client := serve(t, func(route *routing.Router) {
		route.Middleware(tag("outer")).Handle("/metrics", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := make([]byte, 5)
			n, _ := r.Body.Read(body)
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte("metrics " + string(body[:n])))
		}))
	})

	client.Post("/metrics", url.Values{"a": {"b"}}).
		AssertStatus(http.StatusAccepted).AssertSee("metrics a=b").AssertHeader("X-Ran", "outer")
}

func TestAStandardHandlerForOneMethodReadsTheBodyItself(t *testing.T) {
	router := routing.New()
	router.Handle("POST /webhooks/stripe", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("event " + r.FormValue("type")))
	}))
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	client := webtest.New(t, kernel(handler, router))

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("type", "charge.succeeded")
	form.Close()
	request := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())

	client.Do(request).AssertOK().AssertSee("event charge.succeeded")
	client.Get("/webhooks/stripe").AssertStatus(http.StatusMethodNotAllowed)
	if got := router.Routes()[0]; got.URI != "/webhooks/stripe" || !slices.Equal(got.Methods, []string{"POST"}) {
		t.Errorf("the route lists as %v %s, want [POST] /webhooks/stripe", got.Methods, got.URI)
	}
}

func TestEveryProblemIsReportedWhenTheHandlerIsBuilt(t *testing.T) {
	router := routing.New()
	router.Get("/users/{user}", say("a")).Name("users.show")
	router.Get("/users/{id}", say("b"))
	router.Get("/teams/{team}/new", say("c"))
	router.Get("/teams/all/{view}", say("d"))
	router.Get("/posts/{post?}/comments", say("e"))
	router.Get("/files/{path...}/raw", say("f"))
	router.Get("/users/post-{id}", say("g"))
	router.Get("/a/{id}/b/{id}", say("h"))
	router.Get("/files/{path:name...}", say("n"))
	router.Get("/account", say("i")).Name("users.show")
	router.Domain("{account}.example.com").Get("/{account}", say("j"))
	router.Domain("https://example.com").Get("/", say("k"))
	router.Redirect("/old/{slug}", "/new/{id}")
	router.Get("/nil", nil)
	router.Get("/fine", say("fine"))
	router.Prefix("/teams/{team}/{team}").Fallback(say("l"))
	router.Domain("{team}.example.com").Prefix("/teams/{team}").Fallback(say("m"))
	router.Prefix("/nil").Fallback(nil)
	router.Fallback(say("fine"))

	_, err := router.Handler()
	if err == nil {
		t.Fatal("Handler() succeeded, want an error")
	}

	for _, want := range []string{
		"routing: 15 of the routes can't be registered",
		`routing_test.go`,
		`GET /users/{id}: pattern "GET /users/{id}" conflicts with pattern "GET /users/{user}"`,
		`GET /teams/all/{view}: pattern "GET /teams/all/{view}" conflicts with pattern "GET /teams/{team}/new"`,
		`only the last parameters of a path may be optional, and "comments" follows one`,
		`"{path...}" matches the rest of the path, so it must come last`,
		`"post-{id}" mixes text and a parameter`,
		`the parameter "id" appears twice`,
		`"{path:name...}" isn't a parameter: write {name}, {name?}, {name...}, or {name:field}`,
		`GET /account: the name "users.show" already belongs to GET /users/{user}`,
		`the parameter "account" is in both the domain and the path`,
		`the domain "https://example.com" must be host labels or {parameters}`,
		`it redirects to "/new/{id}", but the route has no "id" parameter`,
		`GET /nil: the handler is nil`,
		`GET /teams/{team}/{team}/{fallback...}: the parameter "team" appears twice`,
		`GET {team}.example.com/teams/{team}/{fallback...}: the parameter "team" is in both the domain and the path`,
		`GET /nil/{fallback...}: the handler is nil`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error doesn't mention %q:\n%v", want, err)
		}
	}
}

func TestConstraintsAnswerValuesThatDontFitWithA404(t *testing.T) {
	ran := 0
	counted := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		ran++

		return next(r)
	})
	client := serve(t, func(route *routing.Router) {
		route.Middleware(counted).Get("/users/{user}", say("user", "user")).Where("user", routing.Number)
		route.Get("/categories/{category}", say("category", "category")).Where("category", routing.In("movies", "songs"))
		route.Get("/posts/{slug}", say("post", "slug")).Where("slug", routing.Matches(`[a-z0-9-]+`))
		route.Get("/archive/{year?}", say("archive", "year")).Where("year", routing.Number)
		route.Get("/orders/{order}", say("order", "order")).Where("order", routing.UUID)
		route.Get("/jobs/{job}", say("job", "job")).Where("job", routing.ULID)
		route.Get("/names/{name}", say("name", "name")).Where("name", routing.Alpha)
		route.Get("/codes/{code}", say("code", "code")).Where("code", routing.AlphaNumeric)

		ids := route.Where("id", routing.Number)
		ids.Get("/teams/{id}", say("team", "id"))
		ids.Get("/teams/{id}/members/{member}", say("member", "id", "member"))
		ids.Get("/tags/{id}", say("tag", "id")).Where("id", routing.Alpha)
		route.Domain("{account}.example.com").Where("account", routing.Alpha).Get("/", say("account", "account"))
	})

	client.Get("/users/42").AssertOK().AssertSee("user user=42")
	client.Get("/users/taylor").AssertNotFound()
	if ran != 1 {
		t.Errorf("the route's middleware ran %d times, want 1: a value that doesn't fit stops before it", ran)
	}

	client.Get("/categories/songs").AssertSee("category category=songs")
	client.Get("/categories/podcasts").AssertNotFound()
	client.Get("/posts/hello-world").AssertSee("post slug=hello-world")
	client.Get("/posts/Hello").AssertNotFound()
	client.Get("/posts/a-b%0A").AssertNotFound()
	client.Get("/archive").AssertSee("archive year=")
	client.Get("/archive/2026").AssertSee("archive year=2026")
	client.Get("/archive/last").AssertNotFound()
	client.Get("/orders/9B1DEB4D-3b7d-4bad-9bdd-2b0d7b3dcb6d").AssertOK()
	client.Get("/orders/9b1deb4d3b7d4bad9bdd2b0d7b3dcb6d").AssertNotFound()
	client.Get("/jobs/01ARZ3NDEKTSV4RRFFQ69G5FAV").AssertOK()
	client.Get("/jobs/81ARZ3NDEKTSV4RRFFQ69G5FAV").AssertNotFound()
	client.Get("/jobs/01ARZ3NDEKTSV4RRFFQ69G5FAU").AssertNotFound()
	client.Get("/names/taylor").AssertOK()
	client.Get("/names/taylor2").AssertNotFound()
	client.Get("/codes/abc123").AssertOK()
	client.Get("/codes/abc-123").AssertNotFound()

	client.Get("/teams/7").AssertSee("team id=7")
	client.Get("/teams/seven").AssertNotFound()
	client.Get("/teams/7/members/taylor").AssertSee("member id=7 member=taylor")
	client.Get("/tags/go").AssertSee("tag id=go")
	client.Get("/tags/7").AssertNotFound()

	on := func(host string) *webtest.Response {
		request, _ := http.NewRequest(http.MethodGet, "http://"+host+"/", nil)

		return client.Do(request)
	}
	on("acme.example.com").AssertSee("account account=acme")
	on("acme1.example.com").AssertNotFound()
}

func TestAConstraintOnAMissingParameterStopsTheApplication(t *testing.T) {
	router := routing.New()
	router.Get("/users/{user}", say("user")).Where("id", routing.Number)
	router.Where("team", routing.Number).Get("/fine", say("fine"))

	_, err := router.Handler()
	if err == nil || !strings.Contains(err.Error(), `GET /users/{user}: it restricts the parameter "id", but the route has no such parameter`) {
		t.Fatalf("Handler() = %v, want the missing parameter named", err)
	}
	if strings.Contains(err.Error(), "/fine") {
		t.Errorf("a router's constraint on a parameter a route lacks is an error: %v", err)
	}
}

func TestMatchesPanicsOnAnExpressionThatDoesntCompile(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Matches(`[`) didn't panic")
		}
	}()

	routing.Matches(`[`)
}

func TestAParameterMayNameTheFieldItFindsItsModelBy(t *testing.T) {
	var seen web.Route
	router := routing.New()
	router.Get("/posts/{post:slug}/comments/{comment}", func(r *web.Request) *web.Response {
		seen = r.Route()

		return web.Text("post=" + r.PathValue("post") + " comment=" + r.PathValue("comment"))
	}).Name("posts.comments.show").Where("post", routing.Matches(`[a-z-]+`))
	router.Redirect("/p/{post:slug}", "/posts/{post}/comments/1")
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}
	client := webtest.New(t, kernel(handler, router))

	client.Get("/posts/hello-world/comments/7").AssertSee("post=hello-world comment=7")
	if diff := cmp.Diff(map[string]string{"post": "slug"}, seen.Fields); diff != "" {
		t.Errorf("Route().Fields (-want +got):\n%s", diff)
	}
	if seen.URI != "/posts/{post:slug}/comments/{comment}" {
		t.Errorf("Route().URI = %q", seen.URI)
	}
	client.Get("/posts/Hello/comments/7").AssertNotFound()
	client.WithoutRedirects().Get("/p/hello").AssertHeader("Location", "/posts/hello/comments/1")

	generator := &urls.Generator{Root: "http://example.com", Lookup: router.Lookup}
	link, err := generator.Route("posts.comments.show", "post", "hello-world", "comment", 7, "sort", "new")
	if err != nil {
		t.Fatal(err)
	}
	if want := "http://example.com/posts/hello-world/comments/7?sort=new"; link != want {
		t.Errorf("Route = %q, want %q", link, want)
	}
}
