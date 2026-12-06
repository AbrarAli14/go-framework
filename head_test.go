package laravel_test

import (
	"context"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/head"
	"go.laravel.com/head/jsonld"
	"go.laravel.com/inertia"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// errorViews are the test views, with a page for every error that shows
// the head alone.
func errorViews() fs.FS {
	views := fstest.MapFS{"errors/4xx.html": {Data: []byte(`<head>{{head}}</head>`)}}
	for _, name := range []string{"page.html", "app.html"} {
		data, _ := fs.ReadFile(testviews.Files, name)
		views[name] = &fstest.MapFile{Data: data}
	}

	return views
}

func headApp(t *testing.T) *webtest.Client {
	cfg := laraveltest.Config()
	cfg.App.Name = "Laravel"
	cfg.App.Debug = false

	return laraveltest.New(t, laravel.Options{
		Config: cfg,
		Head: head.Config{
			Defaults: head.Head{
				Description: "Build something great.",
				Canonical:   head.CurrentURL("page"),
				Type:        "website",
				SiteName:    "Laravel",
				TwitterCard: "summary_large_image",
			},
			Errors: func(status int) head.Head {
				return head.Head{Robots: "noindex"}
			},
		},
		Views: errorViews(),
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(inertia.Middleware{})
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.View("/about", "page", "").WithHead(head.Head{Title: "About", Description: "Who we are."})
			route.View("/contact", "page", "Contact")
			route.Get("/posts/{post}", func(r *web.Request) *web.Response {
				head.Merge(r, head.Head{
					Title:  "Hello <World>",
					Images: []head.Image{{URL: "/images/hero.jpg", Alt: `Taylor's "sunrise"`, Width: 1200, Height: 630}},
					Meta:   map[string]string{"twitter:title": "Hello"},
				})
				return web.View("page", "")
			})

			admin := route.Prefix("/admin").WithHead(head.Head{Robots: "noindex, nofollow", TitleTemplate: "%s · Admin", Description: "Group"})
			admin.Get("/posts", func(r *web.Request) *web.Response {
				head.Merge(r, head.Head{Title: "Posts"})
				head.Merge(r, head.Head{Description: "Handler"})
				return web.View("page", "")
			}).WithHead(head.Head{Description: "Route", Title: "Route"})

			route.Get("/dashboard", func(r *web.Request) *web.Response {
				head.Merge(r, head.Head{Title: "Dashboard"})
				return inertia.Render("Dashboard", inertia.Props{"stats": inertia.Optional(func(ctx context.Context) (any, error) { return 7, nil })})
			})
			route.Get("/clash", func(*web.Request) *web.Response {
				return inertia.Render("Dashboard", inertia.Props{"head": "mine"})
			})
			route.Get("/template", func(r *web.Request) *web.Response {
				head.Merge(r, head.Head{Title: "Posts", TitleTemplate: "Posts"})
				return web.View("page", "")
			})
		}},
	}).Client
}

func TestAPagesHeadLayersItsDefaultsRoutesAndHandler(t *testing.T) {
	client := headApp(t)

	client.Get("/posts/1?utm_source=news&page=2").AssertOK().
		AssertTitle("Hello <World> · Laravel").
		AssertMeta("description", "Build something great.").
		AssertLink("canonical", "http://example.com/posts/1?page=2").
		AssertMeta("og:type", "website").
		AssertMeta("og:site_name", "Laravel").
		AssertMeta("og:title", "Hello <World> · Laravel").
		AssertMeta("og:description", "Build something great.").
		AssertMeta("og:image", "http://example.com/images/hero.jpg").
		AssertMeta("og:image:alt", `Taylor's "sunrise"`).
		AssertMeta("og:image:width", "1200").
		AssertMeta("twitter:card", "summary_large_image").
		AssertMeta("twitter:title", "Hello").
		AssertMeta("twitter:description", "Build something great.").
		AssertMeta("twitter:image", "http://example.com/images/hero.jpg").
		AssertMetaMissing("robots").
		AssertSee(`<meta property="og:title" content="Hello &lt;World&gt; · Laravel">`).
		AssertSee(`<meta property="og:image:alt" content="Taylor&#039;s &quot;sunrise&quot;">`)

	// A route's metadata, and a title the layout gives the head.
	client.Get("/about").AssertTitle("About · Laravel").AssertMeta("description", "Who we are.")
	client.Get("/contact").AssertTitle("Contact · Laravel").AssertMeta("description", "Build something great.")

	// The handler wins over the route, which wins over its group.
	client.Get("/admin/posts").AssertTitle("Posts · Admin").
		AssertMeta("description", "Handler").
		AssertMeta("robots", "noindex, nofollow")

	// An error page takes its title from the status and its metadata from
	// the errors' head, without a canonical link.
	client.Get("/nothing-here").AssertNotFound().AssertTitle("Not Found · Laravel").
		AssertMeta("robots", "noindex").
		AssertDontSee(`rel="canonical"`)

	// A title template without %s fails the render.
	client.Get("/template").AssertStatus(http.StatusInternalServerError)
}

func TestInertiaPagesCarryTheirHead(t *testing.T) {
	client := headApp(t)

	page := client.Get("/dashboard").AssertOK().AssertInertia("Dashboard").
		AssertTitle("Dashboard · Laravel").
		AssertSee(`<head><title data-inertia="title">Dashboard · Laravel</title>`)

	client.WithHeader("X-Inertia", "true").Get("/dashboard").
		AssertTitle("Dashboard · Laravel").
		AssertMeta("og:title", "Dashboard · Laravel")

	// A partial reload leaves the head out, and the client keeps the last.
	page.ReloadOnly("stats").AssertProp("stats", 7).AssertPropMissing("head")

	// A page prop can't replace the head.
	client.Get("/clash").AssertStatus(http.StatusInternalServerError)
}

type jobPosting struct {
	Title    string `json:"title"`
	Location string `json:"jobLocation,omitzero"`
}

func (jobPosting) SchemaType() string { return "JobPosting" }

func TestSchemasRenderAsJSONLD(t *testing.T) {
	schemaApp := func(schemas ...head.Schema) *webtest.Client {
		cfg := laraveltest.Config()
		cfg.App.Debug = false

		return laraveltest.New(t, laravel.Options{
			Config: cfg,
			Head:   head.Config{Defaults: head.Head{Schemas: []head.Schema{jsonld.WebSite{Name: "Laravel", URL: "https://example.com"}}}},
			Views:  errorViews(),
			Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/page", func(r *web.Request) *web.Response {
					head.Merge(r, head.Head{Schemas: schemas})
					return web.View("page", "")
				})
			}},
		}).Client
	}

	product := jsonld.Product{
		Name:   "Shoes </script>",
		Brand:  &jsonld.Brand{Name: "Acme"},
		Offers: &jsonld.Offer{Price: "49.99", Currency: "USD", Availability: jsonld.InStock},
	}
	res := schemaApp(
		product,
		jsonld.Breadcrumbs{{Name: "Home", URL: "https://example.com"}, {Name: "Shop", URL: "https://example.com/shop"}},
		jsonld.Thing{"@type": "Recipe", "name": "Pancakes", "recipeYield": 4},
		jobPosting{Title: "Go developer"},
		// The same schema twice renders once.
		jobPosting{Title: "Go developer"},
	).Get("/page").AssertOK()

	res.AssertSee(`<script type="application/ld+json">{"@context":"https://schema.org","@type":"WebSite","name":"Laravel","url":"https://example.com"}</script>`).
		AssertSee(`{"@context":"https://schema.org","@type":"Product","brand":{"@type":"Brand","name":"Acme"},"name":"Shoes \u003c/script\u003e","offers":{"@type":"Offer","availability":"https://schema.org/InStock","price":"49.99","priceCurrency":"USD"}}`).
		AssertSee(`{"@context":"https://schema.org","@type":"BreadcrumbList","itemListElement":[{"@type":"ListItem","position":1,"name":"Home","item":"https://example.com"},{"@type":"ListItem","position":2,"name":"Shop","item":"https://example.com/shop"}]}`).
		AssertSee(`{"@context":"https://schema.org","@type":"Recipe","name":"Pancakes","recipeYield":4}`).
		AssertDontSee("Shoes </script>")
	if n := strings.Count(res.Body, `"@type":"JobPosting"`); n != 1 {
		t.Errorf("the job posting rendered %d times: %s", n, res.Body)
	}

	// An empty value, or an empty type, fails the render.
	for _, schema := range []head.Schema{
		jsonld.Thing{"@type": "Recipe", "ingredients": []string{"eggs", ""}},
		jsonld.Thing{"name": "Untyped"},
	} {
		schemaApp(schema).Get("/page").AssertStatus(http.StatusInternalServerError)
	}
}

func TestPaginatedHeadSetsCanonicalAndNeighborLinks(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.Name = "Laravel"

	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Head:   head.Config{Defaults: head.Head{Canonical: head.CurrentURL()}},
		Views:  errorViews(),
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(r *web.Request) *web.Response {
				posts := pagination.New([]string{"a", "b"}, 6, r.Page(2))
				head.Merge(r, head.Paginated(posts))

				return web.View("page", "")
			})
			route.Get("/articles", func(r *web.Request) *web.Response {
				articles := pagination.NewSimple([]string{"a", "b", "c"}, r.PageNamed("p", 2))
				head.Merge(r, head.Paginated(articles))

				return web.View("page", "")
			})
			route.Get("/feed", func(r *web.Request) *web.Response {
				prev := pagination.Cursor{Values: map[string]any{"id": int64(10)}, Before: true}
				next := pagination.Cursor{Values: map[string]any{"id": int64(20)}}
				items := pagination.NewCursor([]string{"a", "b"}, r.Page(2), prev, next)
				head.Merge(r, head.Paginated(items))

				return web.View("page", "")
			})
		}},
	}).Client

	// First page has next, no prev.
	client.Get("/posts?page=1&utm_source=news").AssertOK().
		AssertLink("canonical", "http://example.com/posts?page=1").
		AssertLinkMissing("prev").
		AssertLink("next", "http://example.com/posts?page=2")

	// Middle page has both prev and next.
	client.Get("/posts?page=2&utm_source=news").AssertOK().
		AssertLink("canonical", "http://example.com/posts?page=2").
		AssertLink("prev", "http://example.com/posts?page=1").
		AssertLink("next", "http://example.com/posts?page=3")

	// Last page has prev, no next.
	client.Get("/posts?page=3").AssertOK().
		AssertLink("canonical", "http://example.com/posts?page=3").
		AssertLink("prev", "http://example.com/posts?page=2").
		AssertLinkMissing("next")

	// Custom page name is preserved in canonical and links.
	client.Get("/articles?p=2&utm_source=news").AssertOK().
		AssertLink("canonical", "http://example.com/articles?p=2").
		AssertLink("prev", "http://example.com/articles?p=1").
		AssertLink("next", "http://example.com/articles?p=3")

	// Cursor paginator preserves the cursor query parameter.
	nextCursor := pagination.Cursor{Values: map[string]any{"id": int64(20)}}.String()
	prevCursor := pagination.Cursor{Values: map[string]any{"id": int64(10)}, Before: true}.String()
	client.Get("/feed?cursor="+nextCursor+"&utm_source=news").AssertOK().
		AssertLink("canonical", "http://example.com/feed?cursor="+nextCursor).
		AssertLink("prev", "http://example.com/feed?cursor="+prevCursor).
		AssertLink("next", "http://example.com/feed?cursor="+nextCursor)
}

func TestHeadIconsThemeColorsHintsAndFeeds(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.Name = "Acme"
	cfg.App.URL = "https://acme.test"

	var inertiaTags []string

	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Head: head.Config{
			Defaults: head.Head{
				ThemeColors: []head.ThemeColor{
					{Color: "#ffffff"},
					{Color: "#111827", Media: head.Dark},
				},
				Icons: []head.Icon{
					{Href: "/favicon.svg", Type: "image/svg+xml"},
					{Href: "/favicon-32.png", Type: "image/png", Sizes: "32x32"},
					{Href: "/favicon-dark.svg", Type: "image/svg+xml", Media: head.Dark},
					head.AppleTouchIcon("/apple-touch-icon.png", "180x180"),
				},
				Manifest:   "/site.webmanifest",
				Preconnect: []string{"https://fonts.bunny.net"},
				Preloads: []head.Preload{
					{Href: "/fonts/inter.woff2", As: "font", Type: "font/woff2"},
					{Href: "/css/critical.css", As: "style"},
				},
				Feeds: []head.Feed{
					head.Atom("/feed.atom", "Acme Blog"),
				},
			},
		},
		Views: errorViews(),
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/", func(r *web.Request) *web.Response {
				var err error
				inertiaTags, err = head.Tags(r)
				if err != nil {
					return web.Fail(err)
				}

				return web.View("page", "")
			})
			route.Get("/blog", func(r *web.Request) *web.Response {
				head.Merge(r, head.Head{
					Title: "Blog",
					// Replaces default unscoped theme color while keeping Dark.
					ThemeColors: []head.ThemeColor{
						{Color: "#f8fafc"},
					},
					Manifest:   "/blog.webmanifest",
					Preconnect: []string{"https://fonts.bunny.net", "https://cdn.acme.test"},
					Preloads: []head.Preload{
						{Href: "/fonts/mono.woff2", As: "font", Type: "font/woff2", CrossOrigin: "anonymous"},
					},
					Feeds: []head.Feed{
						head.Atom("/feed.atom", "Acme Engineering"),
						head.RSS("/blog/rss.xml", "Engineering RSS"),
					},
					Links: []head.Link{
						{Rel: "search", Href: "/opensearch.xml", Type: "application/opensearchdescription+xml", Title: "Search Acme"},
						{Rel: "search", Href: "/blog-search.xml", Type: "application/opensearchdescription+xml", Title: "Search Blog"},
					},
				})

				return web.View("page", "")
			})
		}},
	}).Client

	client.Get("/").AssertOK().
		AssertSee(`<meta name="theme-color" content="#ffffff">`).
		AssertSee(`<meta name="theme-color" content="#111827" media="(prefers-color-scheme: dark)">`).
		AssertSee(`<link rel="icon" href="/favicon.svg" type="image/svg+xml">`).
		AssertSee(`<link rel="icon" href="/favicon-32.png" type="image/png" sizes="32x32">`).
		AssertSee(`<link rel="icon" href="/favicon-dark.svg" type="image/svg+xml" media="(prefers-color-scheme: dark)">`).
		AssertSee(`<link rel="apple-touch-icon" href="/apple-touch-icon.png" sizes="180x180">`).
		AssertSee(`<link rel="manifest" href="/site.webmanifest">`).
		AssertSee(`<link rel="preconnect" href="https://fonts.bunny.net">`).
		AssertSee(`<link rel="preload" href="/fonts/inter.woff2" as="font" type="font/woff2" crossorigin>`).
		AssertSee(`<link rel="preload" href="/css/critical.css" as="style">`).
		AssertSee(`<link rel="alternate" type="application/atom+xml" title="Acme Blog" href="/feed.atom">`)

	joinedTags := strings.Join(inertiaTags, "\n")
	for _, want := range []string{
		`<meta data-inertia="theme-color" name="theme-color" content="#ffffff">`,
		`<meta data-inertia="theme-color:(prefers-color-scheme: dark)" name="theme-color" content="#111827" media="(prefers-color-scheme: dark)">`,
		`<link data-inertia="manifest" rel="manifest" href="/site.webmanifest">`,
		`<link data-inertia="preconnect:https://fonts.bunny.net" rel="preconnect" href="https://fonts.bunny.net">`,
		`<link data-inertia="preload:font:/fonts/inter.woff2" rel="preload" href="/fonts/inter.woff2" as="font" type="font/woff2" crossorigin>`,
		`<link data-inertia="feed:application/atom+xml:/feed.atom" rel="alternate" type="application/atom+xml" title="Acme Blog" href="/feed.atom">`,
	} {
		if !strings.Contains(joinedTags, want) {
			t.Errorf("Inertia tags missing %s\ngot:\n%s", want, joinedTags)
		}
	}

	res := client.Get("/blog").AssertOK().
		AssertSee(`<meta name="theme-color" content="#f8fafc">`).
		AssertDontSee(`content="#ffffff"`).
		AssertSee(`<meta name="theme-color" content="#111827" media="(prefers-color-scheme: dark)">`).
		AssertSee(`<link rel="manifest" href="/blog.webmanifest">`).
		AssertDontSee(`href="/site.webmanifest"`).
		AssertSee(`<link rel="preconnect" href="https://fonts.bunny.net">`).
		AssertSee(`<link rel="preconnect" href="https://cdn.acme.test">`).
		AssertSee(`<link rel="preload" href="/fonts/mono.woff2" as="font" type="font/woff2" crossorigin="anonymous">`).
		AssertSee(`<link rel="alternate" type="application/atom+xml" title="Acme Engineering" href="/feed.atom">`).
		AssertDontSee(`title="Acme Blog"`).
		AssertSee(`<link rel="alternate" type="application/rss+xml" title="Engineering RSS" href="/blog/rss.xml">`).
		AssertSee(`<link rel="search" href="http://example.com/opensearch.xml" type="application/opensearchdescription+xml" title="Search Acme">`).
		AssertSee(`<link rel="search" href="http://example.com/blog-search.xml" type="application/opensearchdescription+xml" title="Search Blog">`)

	if n := strings.Count(res.Body, `href="https://fonts.bunny.net"`); n != 1 {
		t.Errorf("expected preconnect deduplication, got %d occurrences", n)
	}
}

func TestMetaOpenGraphImageReplacesTheImages(t *testing.T) {
	cfg := head.Config{Defaults: head.Head{
		TwitterCard: "summary_large_image",
		Images:      []head.Image{{URL: "/images/default.png", Alt: "Laravel", Width: 1200, Height: 630}},
	}}
	ctx := head.NewContext(context.Background(), cfg, head.Page{Name: "Laravel", Root: "https://example.com"})
	head.Merge(ctx, head.Head{Meta: map[string]string{
		"og:image":     "https://cdn.example.com/post.jpg",
		"og:image:alt": "The post",
	}})

	out, err := head.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(out, "default.png") || strings.Count(out, `property="og:image"`) != 1 || strings.Count(out, `property="og:image:alt"`) != 1 {
		t.Errorf("want the Meta image alone, got:\n%s", out)
	}
	for _, want := range []string{
		`<meta property="og:image" content="https://cdn.example.com/post.jpg">`,
		`<meta name="twitter:image" content="https://cdn.example.com/post.jpg">`,
		`<meta name="twitter:image:alt" content="The post">`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
}
