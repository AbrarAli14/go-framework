package view_test

import (
	"context"
	"fmt"
	"html/template"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/view"
	"go.laravel.com/web"
)

func TestAViewDoesntBorrowTheBlocksOfAViewItOnlyNames(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Views: fstest.MapFS{
			"layout.html":      {Data: []byte(`<title>{{block "title" .}}Ledger{{end}}</title>{{block "content" .}}{{end}}`)},
			"posts/index.html": {Data: []byte(`{{template "layout" .}}{{define "title"}}Posts{{end}}{{define "content"}}All posts{{end}}`)},
			"cards/post.html":  {Data: []byte(`<article>{{.}}</article>`)},
			"about.html": {Data: []byte(`{{template "layout" .}}{{define "content"}}` +
				`<a href="{{route "posts.index"}}">Posts</a>{{render "cards.post" "Hello"}}{{end}}`)},
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(*web.Request) *web.Response { return web.View("posts.index", nil) }).Name("posts.index")
		}},
	})

	html, err := view.Render(client.Context(), "about", nil)

	want := `<title>Ledger</title><a href="http://localhost/posts">Posts</a><article>Hello</article>`
	if err != nil || string(html) != want {
		t.Errorf("about rendered %q, %v, want %q", html, err, want)
	}
}

func TestNestedLayoutsOverrideTheirParentBlocks(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Views: fstest.MapFS{
			"layout.html":       {Data: []byte(`<title>{{block "title" .}}App{{end}}</title><main>{{block "content" .}}Default{{end}}</main>`)},
			"admin/layout.html": {Data: []byte(`{{template "layout" .}}{{define "title"}}Admin{{end}}{{define "content"}}<nav>Admin</nav>{{block "admin" .}}{{end}}{{end}}`)},
			"admin/users.html":  {Data: []byte(`{{template "admin.layout" .}}{{define "admin"}}<p>Users</p>{{end}}`)},
		},
	})

	html, err := view.Render(client.Context(), "admin.users", nil)

	want := `<title>Admin</title><main><nav>Admin</nav><p>Users</p></main>`
	if err != nil || string(html) != want {
		t.Errorf("admin.users rendered %q, %v, want %q", html, err, want)
	}
}

type viewUser struct {
	ID    int64
	Staff bool
}

func (v viewUser) AuthIdentifier() string { return fmt.Sprint(v.ID) }

func (v viewUser) AuthPassword() string { return "" }

func (v viewUser) AuthRememberToken() string { return "" }

func (u *viewUser) FeatureScope() string { return feature.KeyOf("User", u.ID) }

type viewTeam struct {
	ID   int64
	Paid bool
}

func (t *viewTeam) FeatureScope() string { return feature.KeyOf("Team", t.ID) }

func TestFeatureViewHelperEvaluatesGlobalUserGuestAndExplicitScopes(t *testing.T) {
	maintenance := feature.Define("maintenance_banner", func(context.Context, feature.Global) (bool, error) {
		return true, nil
	})
	newAPI := feature.Define("new_api", func(_ context.Context, u *viewUser) (bool, error) {
		return u.Staff, nil
	})
	guestBanner := feature.Define("holiday_banner", func(_ context.Context, u *viewUser) (bool, error) {
		return u == nil || !u.Staff, nil
	}).ForGuests()
	button := feature.Define("purchase-button", func(_ context.Context, u *viewUser) (string, error) {
		if u.Staff {
			return "tart-orange", nil
		}
		return "", nil
	})
	billing := feature.Define("billing_v2", func(_ context.Context, team *viewTeam) (bool, error) {
		return team.Paid, nil
	})

	client := laraveltest.New(t, laravel.Options{
		Features: []feature.Definition{maintenance, newAPI, guestBanner, button, billing},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[viewUser]{})
		},
		Views: fstest.MapFS{
			"home.html": {Data: []byte(
				`{{if feature "maintenance_banner"}}M{{end}}` +
					`{{if feature "new_api"}}A{{end}}` +
					`{{if feature "holiday_banner"}}H{{end}}` +
					`{{if eq (feature "purchase-button") "tart-orange"}}O{{end}}` +
					`{{if feature "purchase-button"}}B{{end}}` +
					`{{if feature "billing_v2" .Team}}T{{end}}`,
			)},
			"global.html":      {Data: []byte(`{{if feature "maintenance_banner"}}M{{end}}`)},
			"explicit.html":    {Data: []byte(`{{if feature "new_api" .User}}A{{end}}{{if feature "billing_v2" .Team}}T{{end}}`)},
			"missing.html":     {Data: []byte(`{{feature "nope"}}`)},
			"wrong-scope.html": {Data: []byte(`{{feature "billing_v2"}}`)},
			"extra-scope.html": {Data: []byte(`{{feature "maintenance_banner" .Team}}`)},
			"no-auth.html":     {Data: []byte(`{{feature "new_api"}}`)},
			"too-many.html":    {Data: []byte(`{{feature "new_api" .A .B}}`)},
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/home", func(*web.Request) *web.Response {
				return web.View("home", map[string]any{"Team": viewTeam{ID: 7, Paid: true}})
			})
			route.Get("/home-ptr", func(*web.Request) *web.Response {
				return web.View("home", map[string]any{"Team": &viewTeam{ID: 8, Paid: false}})
			})
			route.Get("/wrong-scope", func(*web.Request) *web.Response {
				return web.View("wrong-scope", nil)
			})
			route.Get("/extra-scope", func(*web.Request) *web.Response {
				return web.View("extra-scope", map[string]any{"Team": viewTeam{ID: 7}})
			})
			route.Get("/missing", func(*web.Request) *web.Response {
				return web.View("missing", nil)
			})
		}},
	})

	// Guest sees Global, ForGuests, and explicit Team scope; non-guest user flags are inactive.
	client.Get("/home").AssertOK().AssertSee("MHT")

	// Logged-in staff user sees user flags, rich value, and value-passed Team scope.
	client.ActingAs(&viewUser{ID: 1, Staff: true}).Get("/home").AssertOK().AssertSee("MAOBT")

	// Logged-in non-staff user gets inactive false for rich value and pointer-passed inactive Team.
	client.ActingAs(&viewUser{ID: 2, Staff: false}).Get("/home-ptr").AssertOK().AssertSee("MH")

	// Outside an HTTP request (mail views, jobs), global and explicitly scoped flags work.
	if html, err := view.Render(client.Context(), "global", nil); err != nil || string(html) != "M" {
		t.Errorf("global rendered %q, %v, want %q", html, err, "M")
	}
	if html, err := view.Render(client.Context(), "explicit", map[string]any{
		"User": viewUser{ID: 1, Staff: true},
		"Team": &viewTeam{ID: 7, Paid: true},
	}); err != nil || string(html) != "AT" {
		t.Errorf("explicit rendered %q, %v, want %q", html, err, "AT")
	}

	// Error paths fail the render with actionable messages.
	client.Get("/missing").AssertStatus(500)
	client.ActingAs(&viewUser{ID: 1}).Get("/wrong-scope").AssertStatus(500)
	client.ActingAs(&viewUser{ID: 1}).Get("/extra-scope").AssertStatus(500)

	if _, err := view.Render(client.Context(), "missing", nil); err == nil || !strings.Contains(err.Error(), "no feature named nope") {
		t.Errorf("missing error = %v, want unknown feature message", err)
	}
	if _, err := view.Render(client.Context(), "no-auth", nil); err == nil || !strings.Contains(err.Error(), "needs a scope") {
		t.Errorf("no-auth error = %v, want missing scope/auth message", err)
	}
	if _, err := view.Render(client.Context(), "too-many", map[string]any{"A": 1, "B": 2}); err == nil || !strings.Contains(err.Error(), "at most one scope") {
		t.Errorf("too-many error = %v, want arity error", err)
	}
}

func TestViewFuncsContextSurvivesDatabaseQueriesAfterRender(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"

	client := laraveltest.New(t, laravel.Options{
		Config:  cfg,
		Drivers: []db.Driver{sqlite.Driver},
		Views: fstest.MapFS{
			"item.html": {Data: []byte(`{{if can (editItem .ID)}}edit{{else}}view{{end}}`)},
		},
		ViewFuncs: func(context.Context) template.FuncMap {
			return template.FuncMap{
				"editItem": func(id int64) auth.Ability[viewUser] {
					return func(ctx context.Context, user *viewUser) error {
						allowed, err := db.Table("view_item_editors").
							Where("item_id", "=", id).
							Where("user_id", "=", user.ID).
							Exists(ctx)
						if err != nil {
							return err
						}
						if !allowed {
							return auth.Deny("forbidden")
						}
						return nil
					}
				},
			}
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/items/{id}", func(r *web.Request) *web.Response {
				var id int64
				if r.PathValue("id") == "1" {
					id = 1
				} else {
					id = 2
				}
				return web.View("item", struct{ ID int64 }{ID: id})
			})
		}},
	})

	ctx := client.Context()
	if err := db.From(ctx).Schema().Create(ctx, "view_item_editors", func(table *schema.Blueprint) {
		table.ID()
		table.BigInteger("item_id")
		table.BigInteger("user_id")
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Table("view_item_editors").Insert(ctx, db.Values{"item_id": 1, "user_id": 10}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				var cancel context.CancelFunc
				client.ActingAs(&viewUser{ID: 10}).WithContext(func(ctx context.Context) context.Context {
					ctx, cancel = context.WithCancel(ctx)
					return ctx
				}).Get("/items/1").AssertOK().AssertSee("edit")
				cancel()

				var cancel2 context.CancelFunc
				client.ActingAs(&viewUser{ID: 10}).WithContext(func(ctx context.Context) context.Context {
					ctx, cancel2 = context.WithCancel(ctx)
					return ctx
				}).Get("/items/2").AssertOK().AssertSee("view")
				cancel2()
			}
		}()
	}
	wg.Wait()
}
