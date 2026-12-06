package laravel_test

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type benchUser struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (benchUser) TableName() string { return "bench_users" }

type benchArticle struct {
	ID        int64          `json:"id"`
	UserID    int64          `json:"user_id"`
	Title     string         `json:"title"`
	Slug      string         `json:"slug"`
	Body      string         `json:"body"`
	Votes     int64          `json:"votes"`
	Published bool           `json:"published"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	User      *benchUser     `json:"user,omitempty" model:"belongs_to,foreign_key=user_id"`
	Comments  []benchComment `json:"comments,omitempty" model:"has_many,foreign_key=article_id"`
}

func (benchArticle) TableName() string { return "bench_articles" }

type benchComment struct {
	ID        int64     `json:"id"`
	ArticleID int64     `json:"article_id"`
	UserID    int64     `json:"user_id"`
	Body      string    `json:"body"`
	Approved  bool      `json:"approved"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (benchComment) TableName() string { return "bench_comments" }

type benchAuthorInput struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (a *benchAuthorInput) Rules() validation.Rules {
	return validation.For(a,
		rule.Field(&a.Name, rule.Required, rule.Min(2), rule.Max(100)),
		rule.Field(&a.Email, rule.Required, rule.Email, rule.Max(255)),
	)
}

type benchCreateArticle struct {
	Title     string           `json:"title"`
	Slug      string           `json:"slug"`
	Body      string           `json:"body"`
	Category  string           `json:"category"`
	Website   string           `json:"website"`
	Votes     int64            `json:"votes"`
	Published bool             `json:"published"`
	Tags      []string         `json:"tags"`
	Author    benchAuthorInput `json:"author"`
}

func (f *benchCreateArticle) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Title, rule.Required, rule.Min(3), rule.Max(160)),
		rule.Field(&f.Slug, rule.Required, rule.AlphaDash, rule.Max(120)),
		rule.Field(&f.Body, rule.Required, rule.Min(10), rule.Max(10000)),
		rule.Field(&f.Category, rule.Required, rule.In("news", "engineering", "release", "guide")),
		rule.Field(&f.Website, rule.URL),
		rule.Field(&f.Votes, rule.Min(0), rule.Max(100000)),
		rule.Field(&f.Tags, rule.Min(1), rule.Max(5), rule.Each(rule.Required, rule.AlphaDash, rule.Max(32))),
	)
}

type benchPingResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

func newBenchApp(b *testing.B, seedArticles int, register func(*routing.Router)) (*laravel.App, *db.DB) {
	b.Helper()

	cfg := laraveltest.Config()
	cfg.App.Env = config.Production
	cfg.App.Debug = false
	cfg.App.URL = "http://example.com"
	cfg.Database.URL = "sqlite::memory:"

	app, err := laravel.New(laravel.Options{
		Config:  cfg,
		Logger:  slog.New(slog.DiscardHandler),
		Drivers: []db.Driver{sqlite.Driver},
		Routes: laravel.Routes{
			API: func(route *routing.Router, _ *config.Config) {
				if register != nil {
					register(route)
				}
			},
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/web-ping", func(*web.Request) *web.Response {
					return web.JSON(benchPingResponse{Status: "ok", Version: laravel.Version})
				})
			},
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = app.Close() })

	ctx := app.Context(b.Context())
	conn := db.From(ctx)
	for _, stmt := range []string{
		`create table bench_users (
			id integer primary key autoincrement,
			name varchar(255) not null,
			email varchar(255) not null,
			created_at datetime not null,
			updated_at datetime not null
		)`,
		`create table bench_articles (
			id integer primary key autoincrement,
			user_id bigint not null,
			title varchar(255) not null,
			slug varchar(255) not null,
			body text not null,
			votes bigint not null,
			published boolean not null,
			created_at datetime not null,
			updated_at datetime not null
		)`,
		`create table bench_comments (
			id integer primary key autoincrement,
			article_id bigint not null,
			user_id bigint not null,
			body text not null,
			approved boolean not null,
			created_at datetime not null,
			updated_at datetime not null
		)`,
		`create index bench_articles_published_idx on bench_articles (published)`,
		`create index bench_comments_article_id_idx on bench_comments (article_id)`,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			b.Fatal(err)
		}
	}

	if seedArticles > 0 {
		user := benchUser{Name: "Taylor Otwell", Email: "taylor@laravel.com"}
		if err := model.Create(ctx, &user); err != nil {
			b.Fatal(err)
		}
		for i := range seedArticles {
			article := benchArticle{
				UserID:    user.ID,
				Title:     "Performance Engineering in Go #" + strconv.Itoa(i+1),
				Slug:      "perf-go-" + strconv.Itoa(i+1),
				Body:      "Measuring and optimizing routing, database queries, models, and validation across the request lifecycle.",
				Votes:     int64(10 + i),
				Published: true,
			}
			if err := model.Create(ctx, &article); err != nil {
				b.Fatal(err)
			}
			if i < 10 {
				for j := range 3 {
					comment := benchComment{
						ArticleID: article.ID,
						UserID:    user.ID,
						Body:      "Great post, comment #" + strconv.Itoa(j+1),
						Approved:  true,
					}
					if err := model.Create(ctx, &comment); err != nil {
						b.Fatal(err)
					}
				}
			}
		}
	}

	return app, conn
}

type discardResponseWriter struct {
	header http.Header
	status int
	bytes  int
}

func (w *discardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header, 4)
	}
	return w.header
}

func (w *discardResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.bytes += len(p)
	return len(p), nil
}

func (w *discardResponseWriter) WriteHeader(code int) {
	w.status = code
}

func (w *discardResponseWriter) reset() {
	clear(w.header)
	w.status = 0
	w.bytes = 0
}

// serveBench serves the request that newRequest returns on each iteration,
// and fails unless the response has the status, and a body unless the status
// is 204.
func serveBench(b *testing.B, handler http.Handler, status int, newRequest func() *http.Request) {
	b.Helper()
	rw := &discardResponseWriter{}
	for b.Loop() {
		rw.reset()
		handler.ServeHTTP(rw, newRequest())
		if rw.status != status || rw.bytes == 0 && status != http.StatusNoContent {
			b.Fatalf("status=%d bytes=%d", rw.status, rw.bytes)
		}
	}
}

// newBenchKernel returns a production kernel for a router with 50 resource
// routes and the routes that register adds.
func newBenchKernel(b *testing.B, register func(rt *routing.Router)) *web.Kernel {
	b.Helper()
	rt := routing.New()
	noop := func(*web.Request) *web.Response { return web.NoContent() }
	for i := range 50 {
		prefix := "/api/v1/resource" + strconv.Itoa(i)
		rt.Get(prefix, noop)
		rt.Get(prefix+"/{id}", noop).Where("id", routing.Number)
	}
	register(rt)

	handler, err := rt.Handler()
	if err != nil {
		b.Fatal(err)
	}
	kernel := &web.Kernel{
		Config:  laraveltest.Config(),
		Handler: handler,
		Logger:  slog.New(slog.DiscardHandler),
	}
	kernel.Config.App.Env = config.Production

	return kernel
}

func BenchmarkRoutingStatic(b *testing.B) {
	kernel := newBenchKernel(b, func(rt *routing.Router) {
		for i := range 50 {
			rt.Post("/api/v1/resource"+strconv.Itoa(i), func(*web.Request) *web.Response { return web.NoContent() })
		}
		rt.Get("/api/ping", func(*web.Request) *web.Response {
			return web.JSON(benchPingResponse{Status: "ok", Version: laravel.Version})
		})
	})

	serveBench(b, kernel, http.StatusOK, func() *http.Request {
		return httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	})
}

func BenchmarkRoutingParam(b *testing.B) {
	kernel := newBenchKernel(b, func(rt *routing.Router) {
		rt.Get("/api/orgs/{org}/articles/{article}", func(r *web.Request) *web.Response {
			if r.PathValue("org") != "laravel" || r.PathValue("article") != "42" {
				return web.Abort(http.StatusBadRequest)
			}
			return web.NoContent()
		}).Where("article", routing.Number)
	})

	serveBench(b, kernel, http.StatusNoContent, func() *http.Request {
		return httptest.NewRequest(http.MethodGet, "/api/orgs/laravel/articles/42", nil)
	})
}

func BenchmarkHTTPAPIGetJSON(b *testing.B) {
	app, _ := newBenchApp(b, 0, func(route *routing.Router) {
		route.Get("/ping", func(*web.Request) *web.Response {
			return web.JSON(benchPingResponse{Status: "ok", Version: laravel.Version})
		})
	})

	serveBench(b, app, http.StatusOK, func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
		req.Header.Set("Accept", "application/json")

		return req
	})
}

func BenchmarkHTTPWebGetJSON(b *testing.B) {
	app, _ := newBenchApp(b, 0, nil)

	serveBench(b, app, http.StatusOK, func() *http.Request {
		return httptest.NewRequest(http.MethodGet, "/web-ping", nil)
	})
}

func BenchmarkE2EArticleShow(b *testing.B) {
	app, _ := newBenchApp(b, 10, func(route *routing.Router) {
		route.Get("/articles/{article}", func(r *web.Request) *web.Response {
			article, err := model.FromRoute[benchArticle](r, "article")
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(article)
		}).Where("article", routing.Number)
	})

	serveBench(b, app, http.StatusOK, func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/articles/1", nil)
		req.Header.Set("Accept", "application/json")

		return req
	})
}

func BenchmarkE2EArticleList(b *testing.B) {
	app, _ := newBenchApp(b, 10, func(route *routing.Router) {
		route.Get("/articles", func(r *web.Request) *web.Response {
			articles, err := model.Query[benchArticle]().
				Where("published", "=", true).
				With("user", "comments").
				Latest("id").
				Limit(10).
				Get(r)
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(articles)
		})
	})

	serveBench(b, app, http.StatusOK, func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/articles", nil)
		req.Header.Set("Accept", "application/json")

		return req
	})
}

var benchCreateJSON = []byte(`{
	"title": "Benchmarking Go Web Frameworks",
	"slug": "benchmarking-go-web-frameworks",
	"body": "A thorough look at where time and allocations actually go across routing, database queries, models, and validation.",
	"category": "engineering",
	"website": "https://laravel.com",
	"votes": 42,
	"published": true,
	"tags": ["go", "performance", "laravel"],
	"author": {"name": "Taylor Otwell", "email": "taylor@laravel.com"}
}`)

var benchInvalidJSON = []byte(`{
	"title": "No",
	"slug": "not a slug!",
	"body": "short",
	"category": "unknown",
	"website": "not-a-url",
	"votes": -5,
	"tags": [],
	"author": {"name": "A", "email": "invalid"}
}`)

func BenchmarkE2EArticleCreate(b *testing.B) {
	app, _ := newBenchApp(b, 1, func(route *routing.Router) {
		route.Post("/articles", func(r *web.Request) *web.Response {
			input, err := r.Validate[benchCreateArticle]()
			if err != nil {
				return web.Fail(err)
			}
			article := benchArticle{
				UserID:    1,
				Title:     input.Title,
				Slug:      input.Slug,
				Body:      input.Body,
				Votes:     input.Votes,
				Published: input.Published,
			}
			if err := model.Create(r, &article); err != nil {
				return web.Fail(err)
			}
			return web.JSON(article).WithStatus(http.StatusCreated)
		})
	})

	serveBench(b, app, http.StatusCreated, func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/articles", bytes.NewReader(benchCreateJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		return req
	})
}

func BenchmarkE2EArticleCreateInvalid(b *testing.B) {
	app, _ := newBenchApp(b, 0, func(route *routing.Router) {
		route.Post("/articles", func(r *web.Request) *web.Response {
			if _, err := r.Validate[benchCreateArticle](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	})

	serveBench(b, app, http.StatusUnprocessableEntity, func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/articles", bytes.NewReader(benchInvalidJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		return req
	})
}

func BenchmarkDBQueryToSQL(b *testing.B) {
	ctx := db.Unavailable(nil).Context(b.Context())
	ids := []int64{1, 2, 3, 4, 5}
	for b.Loop() {
		sqlStr, args, err := db.Table("bench_articles").
			Select("id", "user_id", "title", "slug", "votes", "published", "created_at").
			Where("published", "=", true).
			Where("votes", ">", 10).
			WhereIn("user_id", ids).
			OrderByDesc("id").
			Limit(20).
			ToSQL(ctx)
		if err != nil || sqlStr == "" || len(args) != 7 {
			b.Fatalf("sql=%q args=%d err=%v", sqlStr, len(args), err)
		}
	}
}

func BenchmarkDBScanOne(b *testing.B) {
	app, _ := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		row, err := db.Table("bench_articles").Where("id", "=", 1).First[benchArticle](ctx)
		if err != nil || row.ID != 1 {
			b.Fatalf("row=%+v err=%v", row, err)
		}
	}
}

func BenchmarkDBScan100(b *testing.B) {
	app, _ := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		rows, err := db.Table("bench_articles").
			Select("id", "user_id", "title", "slug", "body", "votes", "published", "created_at", "updated_at").
			Limit(100).
			Get[benchArticle](ctx)
		if err != nil || len(rows) != 100 {
			b.Fatalf("len=%d err=%v", len(rows), err)
		}
	}
}

func BenchmarkDBRawSQL100(b *testing.B) {
	app, conn := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	sqlDB := conn.Pool()
	const query = `select "id", "user_id", "title", "slug", "body", "votes", "published", "created_at", "updated_at" from "bench_articles" limit 100`
	for b.Loop() {
		rows, err := sqlDB.QueryContext(ctx, query)
		if err != nil {
			b.Fatal(err)
		}
		out := make([]benchArticle, 0, 100)
		for rows.Next() {
			var a benchArticle
			if err := rows.Scan(&a.ID, &a.UserID, &a.Title, &a.Slug, &a.Body, &a.Votes, &a.Published, &a.CreatedAt, &a.UpdatedAt); err != nil {
				b.Fatal(err)
			}
			out = append(out, a)
		}
		_ = rows.Close()
		if len(out) != 100 {
			b.Fatalf("len=%d", len(out))
		}
	}
}

func BenchmarkDBPaginate(b *testing.B) {
	app, _ := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		page, err := db.Table("bench_articles").
			Select("id", "user_id", "title", "slug", "body", "votes", "published", "created_at", "updated_at").
			OrderBy("id").
			Paginate[benchArticle](ctx, pagination.Page{Number: 1, Size: 15})
		if err != nil || len(page.Items()) != 15 || page.Total() != 100 {
			b.Fatalf("page=%+v err=%v", page, err)
		}
	}
}

func BenchmarkModelQueryToSQL(b *testing.B) {
	ctx := db.Unavailable(nil).Context(b.Context())
	for b.Loop() {
		q := model.Query[benchArticle]().Where("published", "=", true).Where("votes", ">", 10).With("user", "comments").Latest("id")
		if _, _, err := q.ToSQL(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkModelFindOne(b *testing.B) {
	app, _ := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		article, err := model.Find[benchArticle](ctx, 1)
		if err != nil || article.ID != 1 {
			b.Fatalf("article=%+v err=%v", article, err)
		}
	}
}

func BenchmarkModelGet100(b *testing.B) {
	app, _ := newBenchApp(b, 100, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		articles, err := model.Query[benchArticle]().Limit(100).Get(ctx)
		if err != nil || len(articles) != 100 {
			b.Fatalf("len=%d err=%v", len(articles), err)
		}
	}
}

func BenchmarkModelGetWithRelations(b *testing.B) {
	app, _ := newBenchApp(b, 10, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		articles, err := model.Query[benchArticle]().With("user", "comments").Limit(10).Get(ctx)
		if err != nil || len(articles) != 10 || articles[0].User == nil || len(articles[0].Comments) != 3 {
			b.Fatalf("len=%d err=%v", len(articles), err)
		}
	}
}

func BenchmarkModelCreate(b *testing.B) {
	app, _ := newBenchApp(b, 1, nil)
	ctx := app.Context(b.Context())
	for b.Loop() {
		article := benchArticle{
			UserID:    1,
			Title:     "New Article",
			Slug:      "new-article",
			Body:      "Body text for benchmark create.",
			Votes:     1,
			Published: true,
		}
		if err := model.Create(ctx, &article); err != nil || article.ID == 0 {
			b.Fatalf("id=%d err=%v", article.ID, err)
		}
	}
}

func BenchmarkModelSave(b *testing.B) {
	app, _ := newBenchApp(b, 1, nil)
	ctx := app.Context(b.Context())
	article, err := model.Find[benchArticle](ctx, 1)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		article.Votes++
		if err := model.Save(ctx, &article); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkValidationStructValid(b *testing.B) {
	ctx := b.Context()
	form := benchCreateArticle{
		Title:     "Benchmarking Go Web Frameworks",
		Slug:      "benchmarking-go-web-frameworks",
		Body:      "A thorough look at where time and allocations actually go across routing, database queries, models, and validation.",
		Category:  "engineering",
		Website:   "https://laravel.com",
		Votes:     42,
		Published: true,
		Tags:      []string{"go", "performance", "laravel"},
		Author:    benchAuthorInput{Name: "Taylor Otwell", Email: "taylor@laravel.com"},
	}
	for b.Loop() {
		errs, err := validation.Validate(ctx, &form)
		if err != nil || len(errs) != 0 {
			b.Fatalf("errs=%v err=%v", errs, err)
		}
	}
}

func BenchmarkValidationStructInvalid(b *testing.B) {
	ctx := b.Context()
	form := benchCreateArticle{
		Title:     "No",
		Slug:      "not a slug!",
		Body:      "short",
		Category:  "unknown",
		Website:   "not-a-url",
		Votes:     -5,
		Published: false,
		Tags:      nil,
		Author:    benchAuthorInput{Name: "A", Email: "invalid"},
	}
	for b.Loop() {
		errs, err := validation.Validate(ctx, &form)
		if err != nil || len(errs) == 0 {
			b.Fatalf("errs=%v err=%v", errs, err)
		}
	}
}

func BenchmarkWebValidateFormValid(b *testing.B) {
	app, _ := newBenchApp(b, 0, func(route *routing.Router) {
		route.Post("/validate-form", func(r *web.Request) *web.Response {
			input, err := r.Validate[benchCreateArticle]()
			if err != nil {
				return web.Fail(err)
			}
			if input.Title == "" {
				return web.Abort(http.StatusBadRequest)
			}
			return web.NoContent()
		})
	})

	vals := url.Values{
		"title":         {"Benchmarking Go Web Frameworks"},
		"slug":          {"benchmarking-go-web-frameworks"},
		"body":          {"A thorough look at where time and allocations actually go across routing, database queries, models, and validation."},
		"category":      {"engineering"},
		"website":       {"https://laravel.com"},
		"votes":         {"42"},
		"published":     {"true"},
		"tags[]":        {"go", "performance", "laravel"},
		"author[name]":  {"Taylor Otwell"},
		"author[email]": {"taylor@laravel.com"},
	}
	encoded := vals.Encode()

	serveBench(b, app, http.StatusNoContent, func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/api/validate-form", strings.NewReader(encoded))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")

		return req
	})
}

func BenchmarkJSONMarshalArticles10(b *testing.B) {
	app, _ := newBenchApp(b, 10, nil)
	ctx := app.Context(b.Context())
	articles, err := model.Query[benchArticle]().With("user", "comments").Limit(10).Get(ctx)
	if err != nil {
		b.Fatal(err)
	}
	var sink []byte
	for b.Loop() {
		data, err := json.Marshal(articles)
		if err != nil {
			b.Fatal(err)
		}
		sink = data
	}
	_, _ = io.Discard.Write(sink)
}

func BenchmarkJSONUnmarshalCreate(b *testing.B) {
	var out benchCreateArticle
	for b.Loop() {
		out = benchCreateArticle{}
		if err := json.Unmarshal(benchCreateJSON, &out); err != nil {
			b.Fatal(err)
		}
		if out.Title == "" {
			b.Fatal("empty")
		}
	}
}
