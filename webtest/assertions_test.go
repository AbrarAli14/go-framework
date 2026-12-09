package webtest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// failures runs check with a recorder and returns the failures it
// reported.
func failures(t *testing.T, check func(t testing.TB)) []string {
	t.Helper()

	failing := &recorder{TB: t}
	check(failing)

	return failing.failures
}

// wantFailures checks that check reported one failure for each of want, in
// order, each containing its text.
func wantFailures(t *testing.T, check func(t testing.TB), want ...string) {
	t.Helper()

	got := failures(t, check)
	if len(got) != len(want) {
		t.Fatalf("the failures are %q, want %d", got, len(want))
	}
	for i, text := range want {
		if !strings.Contains(got[i], text) {
			t.Errorf("failure %d is %q, want it to contain %q", i, got[i], text)
		}
	}
}

// body answers every request with a JSON body.
func body(json string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, json)
	})
}

const users = `{"data":[{"id":1,"name":"Taylor","team":{"id":7,"name":"Laravel"}},{"id":2,"name":"Abigail","team":null}],"meta":{"total":2}}`

func TestAssertJSONContainsTheExpectedJSON(t *testing.T) {
	webtest.New(t, body(users)).Get("/").
		AssertJSON(map[string]any{"data": []any{map[string]any{"name": "Taylor"}}}).
		AssertExactJSON(map[string]any{
			"meta": map[string]any{"total": 2.0},
			"data": []any{
				map[string]any{"id": 1, "name": "Taylor", "team": map[string]any{"name": "Laravel", "id": 7}},
				map[string]any{"id": 2, "name": "Abigail", "team": nil},
			},
		})

	wantFailures(t, func(t testing.TB) {
		res := webtest.New(t, body(users)).Get("/")
		res.AssertJSON(map[string]any{"data": []any{map[string]any{"name": "Abigail"}}})
		res.AssertJSON(map[string]any{"meta": map[string]any{"count": 2}})
		res.AssertExactJSON(map[string]any{"meta": map[string]any{"total": 2}})
		res.AssertExactJSON(map[string]any{"data": []any{map[string]any{"id": 1, "name": "Taylor", "team": map[string]any{"id": 7, "name": "Laravel"}}}, "meta": map[string]any{"total": 2}})
	},
		`"data.0.name" is "Taylor"`,
		`"meta.count" is missing`,
		`it has "data" too`,
		`"data" has 2 items, not 1`,
	)
}

func TestAssertSimilarJSONComparesListsInAnyOrder(t *testing.T) {
	res := webtest.New(t, body(`{"tags":["php","go",{"name":"rust"}]}`)).Get("/")

	res.AssertSimilarJSON(map[string]any{"tags": []any{map[string]any{"name": "rust"}, "go", "php"}})

	wantFailures(t, func(t testing.TB) {
		res := webtest.New(t, body(`{"tags":["php","go",{"name":"rust"}]}`)).Get("/")
		res.AssertSimilarJSON(map[string]any{"tags": []any{"go", "php"}})
		res.AssertSimilarJSON(map[string]any{"tags": []any{"go", "php", "rust"}})
	}, `has 3 items, not 2`, `"tags.2" is {"name":"rust"}`)
}

func TestAssertJSONFragmentSearchesTheWholeBody(t *testing.T) {
	res := webtest.New(t, body(users)).Get("/")

	res.AssertJSONFragment(map[string]any{"id": 7, "name": "Laravel"}).
		AssertJSONFragment(map[string]any{"name": "Abigail"}).
		AssertJSONMissing(map[string]any{"name": "Abigail", "id": 1})

	wantFailures(t, func(t testing.TB) {
		res := webtest.New(t, body(users)).Get("/")
		res.AssertJSONFragment(map[string]any{"name": "Abigail", "id": 1})
		res.AssertJSONMissing(map[string]any{"name": "Laravel"})
	}, `doesn't contain the fragment {"id":1,"name":"Abigail"}`, `"data.0.team" contains the fragment`)
}

func TestAssertJSONStructureChecksKeysAtEveryLevel(t *testing.T) {
	structure := map[string]any{"data": map[string]any{"*": []any{"id", "name", "team"}}, "meta": []any{"total"}}

	webtest.New(t, body(users)).Get("/").
		AssertJSONStructure(map[string]any{"data": map[string]any{"*": []any{"id"}}}).
		AssertExactJSONStructure(structure)

	wantFailures(t, func(t testing.TB) {
		res := webtest.New(t, body(users)).Get("/")
		res.AssertJSONStructure(map[string]any{"data": map[string]any{"*": []any{"email"}}})
		res.AssertExactJSONStructure(map[string]any{"data": map[string]any{"*": []any{"id", "name"}}, "meta": []any{"total"}})
		res.AssertJSONStructure(map[string]any{"meta": map[string]any{"total": []any{"value"}}})
	},
		`"data.0.email" is missing`,
		`it has "data.0.team" too`,
		`"meta.total" is 2, not an object with "value"`,
	)
}

func TestTheJSONPathAssertionsReadTheValueAtThePath(t *testing.T) {
	webtest.New(t, body(users)).Get("/").
		AssertJSONCount("data", 2).
		AssertJSONCount("", 2).
		AssertJSONCount("data.0.team", 2).
		AssertJSONPathWhere("meta.total", func(total int) bool { return total > 1 }).
		AssertJSONMissingPath("data.0.email").
		AssertJSONMissingPath("data.2")

	wantFailures(t, func(t testing.TB) {
		res := webtest.New(t, body(users)).Get("/")
		res.AssertJSONCount("data", 3)
		res.AssertJSONCount("meta.total", 1)
		res.AssertJSONPathWhere("data.0.name", func(n int) bool { return true })
		res.AssertJSONPathWhere("meta.total", func(total int) bool { return total > 2 })
		res.AssertJSONMissingPath("data.1.team")
	},
		`"data" has 2 items, want 3`,
		`"meta.total" is 2, not a list or object`,
		`doesn't decode into int`,
		`"meta.total" is 2, which fails the check`,
		`has null at "data.1.team"`,
	)
}

func TestAssertJSONMatchesNeedsEveryKeyChecked(t *testing.T) {
	webtest.New(t, body(users)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
		j.Count("data", 2).
			CountBetween("data", 1, 3).
			Contains("data.0.team", "Laravel").
			First("data", func(user *webtest.JSON) {
				user.Equals("name", "Taylor").Where("id", func(id int64) bool { return id == 1 }).Has("team")
			}).
			Each("data", func(user *webtest.JSON) { user.Has("id").Missing("password").Etc() }).
			Scope("meta", func(meta *webtest.JSON) { meta.Equals("total", 2) })
	})

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, body(users)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
			j.Has("data").
				Each("data", func(user *webtest.JSON) { user.Equals("name", "Taylor").Etc() }).
				First("data", func(user *webtest.JSON) { user.Has("name") }).
				HasAny("links", "pagination").
				Equals("missing.path", 1)
		})
	},
		`want "data.1.name" in the JSON body to be "Taylor", but "data.1.name" is "Abigail"`,
		`"data.0" in the JSON body has keys that no assertion checks: ["data.0.id" "data.0.team"]`,
		`want the JSON body to have one of ["links" "pagination"]`,
		`want "missing.path" in the JSON body to have a value`,
		`the JSON body has keys that no assertion checks: ["meta"]`,
	)
}

func TestAssertJSONMatchesMarksCheckedKeysOnEmptyPath(t *testing.T) {
	list := `[{"id":1,"name":"Taylor"},{"id":2,"name":"Abigail"}]`
	webtest.New(t, body(list)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
		j.Count("", 2).Each("", func(user *webtest.JSON) {
			user.Has("id").Has("name")
		})
	})

	webtest.New(t, body(`[{"id":1}]`)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
		j.First("", func(user *webtest.JSON) { user.Equals("id", 1) })
	})

	webtest.New(t, body(users)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
		j.Scope("data", func(data *webtest.JSON) {
			data.Each("", func(user *webtest.JSON) { user.Has("id").Has("name").Has("team") })
		}).Scope("meta", func(meta *webtest.JSON) {
			meta.Equals("", map[string]any{"total": 2})
		})
	})

	webtest.New(t, body(`{"total":2}`)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
		j.Where("", func(m map[string]int) bool { return m["total"] == 2 })
	})

	// First("") on a multi-item list still reports remaining unchecked items.
	wantFailures(t, func(t testing.TB) {
		webtest.New(t, body(list)).Get("/").AssertJSONMatches(func(j *webtest.JSON) {
			j.First("", func(user *webtest.JSON) { user.Has("id").Has("name") })
		})
	}, `the JSON body has keys that no assertion checks: ["1"]`)
}

func TestAssertInertiaMatchesLeavesTopLevelPropsOpen(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<script type="application/json" data-page="app">{"component":"Users/Index","props":{"errors":{},"users":[{"id":1,"name":"Taylor","password":"secret"}]}}</script>`)
	})

	webtest.New(t, page).Get("/users").AssertInertiaMatches(func(props *webtest.JSON) {
		props.Count("users", 1).First("users", func(user *webtest.JSON) { user.Equals("name", "Taylor").Etc() })
	})

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, page).Get("/users").AssertInertiaMatches(func(props *webtest.JSON) {
			props.First("users", func(user *webtest.JSON) { user.Has("id").Has("name") })
		})
	}, `"users.0" in the Inertia page's props has keys that no assertion checks: ["users.0.password"]`)
}

func TestTheStatusAssertionsCheckTheStatus(t *testing.T) {
	status := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
	}

	webtest.New(t, status(http.StatusTooManyRequests)).Get("/").AssertTooManyRequests().AssertClientError()
	webtest.New(t, status(http.StatusServiceUnavailable)).Get("/").AssertServiceUnavailable().AssertServerError()
	webtest.New(t, status(http.StatusAccepted)).Get("/").AssertAccepted().AssertSuccessful()
	webtest.New(t, redirectTo("/new")).WithoutRedirects().Get("/old").AssertFound()

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, status(http.StatusUnprocessableEntity)).Get("/").AssertConflict().AssertServerError().AssertSuccessful()
		webtest.New(t, redirectTo("/new")).Get("/old").AssertFound()
	},
		"want status 409 Conflict",
		"want a server error, 5xx",
		"want a successful status, 2xx",
		"the client followed the redirect",
	)
}

func TestAssertSeeInOrderFindsTextsAsWrittenOrEscaped(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<ol><li>O&#39;Brien</li><li><b>Otwell</b></li><li>Abigail</li></ol>`)
	})

	webtest.New(t, page).Get("/").
		AssertSeeInOrder("O'Brien", "Otwell", "Abigail").
		AssertSeeHTML("<b>Otwell</b>").
		AssertDontSeeHTML("O'Brien")

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, page).Get("/").AssertSeeInOrder("Abigail", "Otwell").AssertSeeHTML("O'Brien")
	}, `"Otwell" isn't after those before it`, `body doesn't contain "O'Brien"`)
}

func TestTheHeaderAssertionsReadTheHeaders(t *testing.T) {
	download := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="R_sum_.csv"; filename*=UTF-8''R%C3%A9sum%C3%A9.csv`)
		http.SetCookie(w, &http.Cookie{Name: "theme", Value: "dark"})
		http.SetCookie(w, &http.Cookie{Name: "draft", MaxAge: -1})
	})

	webtest.New(t, download).Get("/").
		AssertDownload("Résumé.csv").
		AssertHeaderPresent("Content-Type").
		AssertHeaderContains("Content-Type", "charset=utf-8").
		AssertCookiePresent("theme")

	wantFailures(t, func(t testing.TB) {
		webtest.New(t, download).Get("/").AssertDownload("report.csv").AssertHeaderPresent("ETag").AssertCookiePresent("draft")
		webtest.New(t, body("{}")).Get("/").AssertDownload("report.csv")
	},
		`want a download of "report.csv", but it downloads "Résumé.csv"`,
		"want the header ETag",
		`removes the cookie "draft"`,
		"has no Content-Disposition header",
	)
}

func TestCookieReturnsTheLastMatchingSetCookieInOneResponse(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "theme", Value: "light"})
		http.SetCookie(w, &http.Cookie{Name: "theme", Value: "dark"})
		http.SetCookie(w, &http.Cookie{Name: "draft", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "draft", MaxAge: -1})
	})

	webtest.New(t, handler).Get("/").
		AssertCookie("theme", "dark").
		AssertCookieExpired("draft")
}

func TestWithIPSendsRequestsFromTheAddress(t *testing.T) {
	ip := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.RemoteAddr) })

	webtest.New(t, ip).WithIP("10.0.0.1").Get("/").AssertSee("10.0.0.1:")
	webtest.New(t, ip).WithIP("2001:db8::1").Get("/").AssertSee("[2001:db8::1]:")
}

func TestFakeFilesHaveTheirSizes(t *testing.T) {
	if file := webtest.FakeFile("document", "report.pdf", 3); len(file.Content) != 3*1024 || file.Field != "document" {
		t.Errorf("the fake file is %d bytes in %q", len(file.Content), file.Field)
	}

	file := webtest.FakeImage("avatar", "taylor.png", 64, 48)
	image, err := png.Decode(bytes.NewReader(file.Content))
	if err != nil {
		t.Fatal(err)
	}
	if size := image.Bounds().Size(); size.X != 64 || size.Y != 48 {
		t.Errorf("the fake image is %v", size)
	}
}

// member is a user who logs in.
type member struct {
	ID            int64
	Email         string
	Password      string
	RememberToken string
}

func (m member) AuthIdentifier() string { return fmt.Sprint(m.ID) }

func (m member) AuthPassword() string { return m.Password }

func (m member) AuthRememberToken() string { return m.RememberToken }

// members finds the one member, Taylor.
type members struct{}

var taylor = member{ID: 7, Email: "taylor@laravel.com", Password: "$2y$04$hash"}

func (members) Find(_ context.Context, id string) (*member, error) {
	if id != "7" {
		return nil, nil
	}
	found := taylor

	return &found, nil
}

func (m members) FindForLogin(ctx context.Context, _ string) (*member, error) {
	return m.Find(ctx, "7")
}
func (m members) FindByEmail(ctx context.Context, _ string) (*member, error) {
	return m.Find(ctx, "7")
}
func (members) UpdatePassword(context.Context, *member, string) error      { return nil }
func (members) UpdateRememberToken(context.Context, *member, string) error { return nil }

// DeclinedError is an error with a reason, for AssertErrorWhere.
type DeclinedError struct{ Reason string }

func (e *DeclinedError) Error() string   { return "the card was declined: " + e.Reason }
func (e *DeclinedError) StatusCode() int { return http.StatusPaymentRequired }

var errRateLimited = errors.New("the provider limited the rate")

// ProviderError is an error a payment provider returned, for
// AssertReportedWhere.
type ProviderError struct {
	Code string
	Err  error
}

func (e *ProviderError) Error() string { return "the provider answered " + e.Code }
func (e *ProviderError) Unwrap() error { return e.Err }

// shop returns a client for an application with a form, logins, views, and
// signed links.
func shop(t testing.TB) *laraveltest.Client {
	return laraveltest.New(t, laravel.Options{
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Users:     []laravel.UserProvider{laravel.Users[member](members{})},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[member]{})
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/profile/edit", func(*web.Request) *web.Response { return web.Text("edit") })
			route.Post("/profile", func(r *web.Request) *web.Response {
				if _, err := r.Validate[post](); err != nil {
					return web.Fail(err)
				}
				return web.Back()
			})
			route.Post("/sign-up", func(r *web.Request) *web.Response {
				r.Session().FlashInput(map[string]any{"email": r.FormValue("email"), "password": r.FormValue("password")})
				r.Session().Put("cart.items", []int{3, 7})
				return web.Back()
			})
			route.Post("/login", func(r *web.Request) *web.Response {
				user := taylor
				if err := auth.Login(r, &user, false); err != nil {
					return web.Fail(err)
				}
				return web.RedirectRoute("orders.show", "order", 42)
			})
			route.Post("/logout", func(r *web.Request) *web.Response {
				if err := auth.Logout(r); err != nil {
					return web.Fail(err)
				}
				return web.Redirect("/")
			})
			route.Get("/orders/{order}", func(r *web.Request) *web.Response { return web.Text("order") }).Name("orders.show")
			route.Get("/invoices/{invoice}", func(r *web.Request) *web.Response { return web.Text("invoice") }).Name("invoices.show")
			route.Post("/invoices", func(r *web.Request) *web.Response {
				link, err := urls.TemporarySignedRoute(r, "invoices.show", time.Hour, "invoice", 5, "format", "pdf")
				if err != nil {
					return web.Fail(err)
				}
				return web.Redirect(link)
			})
			route.Get("/", func(*web.Request) *web.Response { return web.Text("home") })
			route.Get("/greeting", func(*web.Request) *web.Response {
				return web.View("greeting", struct {
					Name  string
					Posts []string
				}{"Taylor", []string{"Hello", "Again"}})
			})
			route.Post("/checkout", func(r *web.Request) *web.Response {
				r.Report(fmt.Errorf("charging the card: %w", &ProviderError{Code: "rate_limited", Err: errRateLimited}))
				return web.Fail(fmt.Errorf("checking out: %w", &DeclinedError{Reason: "insufficient funds"}))
			})
		}},
	})
}

func TestAssertRedirectBackComparesWithThePageTheRequestCameFrom(t *testing.T) {
	client := shop(t).WithoutRedirects()

	client.From("/profile/edit").Post("/profile", url.Values{"title": {"Hi"}}).AssertRedirectBack().AssertRedirectBackWithoutErrors()
	client.From("http://example.com/profile/edit").Post("/profile", nil).AssertRedirectBackWithErrors("title")

	wantFailures(t, func(t testing.TB) {
		client := shop(t).WithoutRedirects()
		client.Post("/profile", nil).AssertRedirectBack()
		client.From("/profile/edit").Post("/login", nil).AssertRedirectBack()
		client.From("/profile/edit").Post("/profile", nil).AssertRedirectBackWithoutErrors()
	},
		"the request didn't say which page it came from",
		"want a redirect back to /profile/edit",
		"want validation to pass",
	)
}

func TestAssertRedirectToRouteBuildsTheRoutesURL(t *testing.T) {
	shop(t).Post("/login", nil).AssertRedirectToRoute("orders.show", "order", 42).AssertRedirectContains("/orders/4")

	wantFailures(t, func(t testing.TB) {
		res := shop(t).Post("/login", nil)
		res.AssertRedirectToRoute("orders.show", "order", 43)
		res.AssertRedirectToRoute("orders.missing")
		res.AssertRedirectContains("/carts")
		res.AssertRedirect("")
	},
		`want a redirect to http://example.com/orders/43, the route "orders.show"`,
		`the URL of the route "orders.missing" can't be built`,
		`want a redirect to a location that contains "/carts"`,
		"AssertRedirect needs the location to expect: for a location you can't predict, such as one with a generated ID, use AssertRedirectContains",
	)
}

func TestAssertRedirectToSignedRouteChecksTheSignature(t *testing.T) {
	client := shop(t)

	client.Post("/invoices", nil).AssertRedirectToSignedRoute("invoices.show", "invoice", 5, "format", "pdf")

	wantFailures(t, func(t testing.TB) {
		client := shop(t)
		client.Post("/invoices", nil).AssertRedirectToSignedRoute("invoices.show", "invoice", 6, "format", "pdf")
		client.Post("/login", nil).AssertRedirectToSignedRoute("orders.show", "order", 42)
	},
		`want a redirect to a signed URL of http://example.com/invoices/6?format=pdf`,
		"its signature fails: urls: invalid signature",
	)
}

func TestTheSessionAssertionsReadOldInputAndValues(t *testing.T) {
	shop(t).Post("/sign-up", url.Values{"email": {"taylor@laravel.com"}, "password": {"secret"}}).
		AssertSessionHasInput("email", "taylor@laravel.com").
		AssertSessionMissingInput("password").
		AssertSessionPresent("cart.items").
		AssertSessionWhere("cart.items", func(items []int64) bool { return len(items) == 2 && items[1] == 7 })

	wantFailures(t, func(t testing.TB) {
		shop(t).Post("/sign-up", url.Values{"email": {"taylor@laravel.com"}}).
			AssertSessionHasInput("email", "abigail@laravel.com").
			AssertSessionMissingInput("email").
			AssertSessionPresent("coupon").
			AssertSessionWhere("cart.items", func(items []int) bool { return len(items) == 3 })
	},
		`old input at "email" differs`,
		`flashed taylor@laravel.com as old input at "email"`,
		`the session has nothing at "coupon"`,
		`the session value at "cart.items" is [3,7], which fails the check`,
	)
}

func TestTheAuthAssertionsReadTheSessionsUser(t *testing.T) {
	client := shop(t)
	client.Get("/").AssertGuest()
	client.Post("/login", nil).AssertAuthenticated().AssertAuthenticatedAs(&member{ID: 7})
	client.Post("/logout", nil).AssertGuest()
	client.ActingAs(&taylor).Get("/").AssertGuest()

	wantFailures(t, func(t testing.TB) {
		client := shop(t)
		client.Get("/").AssertAuthenticated()
		client.Post("/login", nil).AssertGuest().AssertAuthenticatedAs(&member{ID: 8})
	},
		"want a user logged in to the session, but none is",
		"want no user logged in to the session, but the user with ID 7 is",
		"want the user with ID 8 logged in to the session, but the user with ID 7 is",
	)
}

func TestTheViewAssertionsReadTheViewsData(t *testing.T) {
	shop(t).Get("/greeting").
		AssertViewIs("greeting").
		AssertViewHas("Name", "Taylor").
		AssertViewHas("Posts.1", "Again").
		AssertViewWhere("Posts", func(posts []string) bool { return len(posts) == 2 }).
		AssertViewPresent("Posts.0").
		AssertViewMissing("Email").
		AssertViewMissing("Posts.2")

	wantFailures(t, func(t testing.TB) {
		client := shop(t)
		client.Get("/greeting").
			AssertViewIs("welcome").
			AssertViewHas("Name", "Abigail").
			AssertViewWhere("Name", func(n int) bool { return true }).
			AssertViewPresent("Email").
			AssertViewMissing("Posts")
		client.Get("/").AssertViewIs("greeting")
	},
		`rendered the view "greeting", want "welcome"`,
		`the view's data at "Name" differs`,
		`the view's data at "Name" is a string, not a int`,
		`the view's data has nothing at "Email"`,
		`the view's data has [Hello Again] at "Posts"`,
		"the response rendered no view",
	)
}

type viewItem struct {
	Title string
}

func (i viewItem) Label() string { return "item:" + i.Title }

func (i viewItem) Checked() (string, error) { return i.Title, nil }

func (i viewItem) Failing() (string, error) { return "", errors.New("boom") }

func (i viewItem) WithArg(prefix string) string { return prefix + i.Title }

func TestTheViewAssertionsFollowZeroArgMethods(t *testing.T) {
	page := pagination.New([]viewItem{{Title: "Laracon"}, {Title: "GopherCon"}}, 2, pagination.Page{Number: 1, Size: 10})
	client := laraveltest.New(t, laravel.Options{
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Routes: laravel.Routes{Web: func(r *routing.Router, _ *config.Config) {
			r.Get("/conferences", func(r *web.Request) *web.Response {
				return web.View("greeting", struct {
					Name        string
					Conferences *pagination.Paginator[viewItem]
					Empty       *pagination.Paginator[viewItem]
				}{Name: "Conferences", Conferences: page})
			})
		}},
	})

	client.Get("/conferences").
		AssertViewIs("greeting").
		AssertViewHas("Conferences.Total", 2).
		AssertViewHas("Conferences.Items.0.Title", "Laracon").
		AssertViewHas("Conferences.Items.1.Label", "item:GopherCon").
		AssertViewHas("Conferences.Items.0.Checked", "Laracon").
		AssertViewWhere("Conferences.Items", func(items []viewItem) bool { return len(items) == 2 }).
		AssertViewMissing("Conferences.Items.0.Failing").
		AssertViewMissing("Conferences.Items.0.WithArg").
		AssertViewMissing("Empty.Items")
}

func TestTheErrorAssertionsMatchTheErrorsType(t *testing.T) {
	shop(t).Post("/checkout", nil).
		AssertPaymentRequired().
		AssertErrorWhere(func(err *DeclinedError) bool { return err.Reason == "insufficient funds" }).
		AssertReported(errRateLimited).
		AssertReportedWhere(func(err *ProviderError) bool { return err.Code == "rate_limited" }).
		AssertNotReported(http.ErrHandlerTimeout)

	wantFailures(t, func(t testing.TB) {
		shop(t).Post("/checkout", nil).
			AssertErrorWhere(func(err *DeclinedError) bool { return err.Reason == "expired" }).
			AssertErrorWhere(func(err *url.Error) bool { return true }).
			AssertNotReported(errRateLimited).
			AssertReportedWhere(func(err *ProviderError) bool { return err.Code == "card_declined" }).
			AssertReportedWhere(func(err *DeclinedError) bool { return true })
	},
		"which fails the check",
		"want a *url.Error",
		"want no the provider limited the rate",
		"the request reported *webtest_test.ProviderError \"the provider answered rate_limited\", which fails the check",
		"want a reported *webtest_test.DeclinedError",
	)
}
