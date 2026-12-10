package search_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/numeric"
	"go.laravel.com/pagination"
	"go.laravel.com/search"
	"go.laravel.com/web"
)

// engineClient returns a test client of an application on SQLite that
// configure points at a search engine, with a fake HTTP client that answers
// each request with route.
func engineClient(t *testing.T, configure func(cfg *config.Config), route func(req *httpclienttest.Request) httpclienttest.Answer) (*laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	cfg := sqliteConfig(t, createTables)
	configure(cfg)
	client := newClient(t, cfg)

	return client, httpclienttest.New(client).PreventStrayRequests().Respond("*", httpclienttest.AnswerFunc(route))
}

// sent returns the requests that f recorded whose method and URL path are
// route, such as "POST /indexes/posts/search".
func sent(f *httpclienttest.Fake, route string) []*httpclienttest.Request {
	var matching []*httpclienttest.Request
	for _, req := range f.Sent() {
		if routeOf(req) == route {
			matching = append(matching, req)
		}
	}

	return matching
}

func routeOf(req *httpclienttest.Request) string {
	u, _ := url.Parse(req.URL)

	return req.Method + " " + u.Path
}

// assertJSON fails t unless the JSON body equals want, whatever the order
// of its objects' members.
func assertJSON(t *testing.T, what string, body []byte, want string) {
	t.Helper()
	var got, expected any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("%s isn't JSON: %v: %s", what, err, body)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("the expected %s isn't JSON: %v", what, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("%s is\n%s\nwant\n%s", what, body, want)
	}
}

var (
	seededAt     = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC).Unix()
	seededAtText = strconv.FormatInt(seededAt, 10)
)

// meilisearchIndexes answers Meilisearch's index and settings requests as a
// server that holds the indexes and settings they create, which start with
// Meilisearch's default settings, and reports whether it answered req.
func meilisearchIndexes() func(req *httpclienttest.Request) (httpclienttest.Answer, bool) {
	var mu sync.Mutex
	settings := map[string]map[string]any{}

	return func(req *httpclienttest.Request) (httpclienttest.Answer, bool) {
		mu.Lock()
		defer mu.Unlock()
		route := routeOf(req)
		path, isIndex := strings.CutPrefix(route[len(req.Method)+1:], "/indexes/")
		name, rest, _ := strings.Cut(path, "/")
		switch {
		case route == "POST /indexes":
			var index struct {
				UID string `json:"uid"`
			}
			_ = json.Unmarshal(req.Body, &index)
			settings[index.UID] = map[string]any{
				"searchableAttributes": []any{"*"}, "filterableAttributes": []any{}, "sortableAttributes": []any{},
				"rankingRules": []any{"words", "typo", "proximity", "attributeRank", "sort", "wordPosition", "exactness"}, "embedders": map[string]any{},
			}
			return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202), true
		case strings.HasPrefix(route, "GET /tasks/"):
			return httpclienttest.JSON(map[string]any{"status": "succeeded"}), true
		case !isIndex || rest != "" && rest != "settings":
			return nil, false
		case settings[name] == nil:
			return httpclienttest.JSON(map[string]any{"message": "Index not found.", "code": "index_not_found"}).WithStatus(404), true
		case req.Method == "GET" && rest == "":
			return httpclienttest.JSON(map[string]any{"uid": name}), true
		case req.Method == "GET":
			return httpclienttest.JSON(settings[name]), true
		case req.Method == "PATCH":
			var changes map[string]any
			_ = json.Unmarshal(req.Body, &changes)
			// Meilisearch masks each embedder's API key in responses and
			// merges embedders by name, removing any set to null.
			embedders, _ := changes["embedders"].(map[string]any)
			for _, embedder := range embedders {
				if embedder, ok := embedder.(map[string]any); ok {
					if key, ok := embedder["apiKey"].(string); ok {
						embedder["apiKey"] = key[:3] + "..."
					}
				}
			}
			if embedders != nil {
				held := settings[name]["embedders"].(map[string]any)
				for embedder, value := range embedders {
					if value == nil {
						delete(held, embedder)
					} else {
						held[embedder] = value
					}
				}
				delete(changes, "embedders")
			}
			maps.Copy(settings[name], changes)
			return httpclienttest.JSON(map[string]any{"taskUid": 2}).WithStatus(202), true
		case req.Method == "DELETE" && rest == "":
			delete(settings, name)
			return httpclienttest.JSON(map[string]any{"taskUid": 3}).WithStatus(202), true
		}
		return nil, false
	}
}

func TestMeilisearchSetsUpItsOwnEmbedder(t *testing.T) {
	indexes := meilisearchIndexes()
	client, http := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "meilisearch"
		cfg.Search.Meilisearch = config.Meilisearch{Host: "http://meili.test", Key: "secret", Embedder: config.OpenAIEmbedder{Model: "text-embedding-3-small", APIKey: "sk-secret"}}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		if answer, ok := indexes(req); ok {
			return answer
		}
		return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202)
	})
	ctx := client.Context()

	client.Command("search:index post").AssertSuccessful()
	settings := sent(http, "PATCH /indexes/searchtest_posts/settings")
	if len(settings) != 1 {
		t.Fatalf("sent %d settings, want 1", len(settings))
	}
	var sentSettings struct {
		Embedders jsontext.Value `json:"embedders"`
	}
	if err := json.Unmarshal(settings[0].Body, &sentSettings); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the embedders", sentSettings.Embedders, `{"laravel":{"source":"openAi","model":"text-embedding-3-small","apiKey":"sk-secret","documentTemplate":"{{doc.title}}\n\n{{doc.slug}}\n\n{{doc.body}}"}}`)

	// Meilisearch masks the API key in responses, so a second run compares
	// the other embedder settings and omits embedders when unchanged.
	client.Command("search:index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	if settings := sent(http, "PATCH /indexes/searchtest_posts/settings"); len(settings) != 2 || strings.Contains(string(settings[1].Body), "embedders") {
		t.Errorf("the second search:index sent %d settings, the last %s, want the settings without the embedder", len(settings), settings[len(settings)-1].Body)
	}

	other, otherHTTP := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "meilisearch"
		cfg.Search.Meilisearch = config.Meilisearch{Host: "http://meili.test", Key: "secret", Embedder: config.OpenAIEmbedder{Model: "text-embedding-3-small", APIKey: "sk-other"}}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		if answer, ok := indexes(req); ok {
			return answer
		}
		return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202)
	})
	other.Command("search:index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	if settings := sent(otherHTTP, "PATCH /indexes/searchtest_posts/settings"); len(settings) != 1 || strings.Contains(string(settings[0].Body), "embedders") {
		t.Errorf("search:index with a new API key sent %d settings, want one without the embedder", len(settings))
	}

	if _, err := search.Query[post]("pasta recipes").Semantic().Get(ctx); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the semantic search", sent(http, "POST /indexes/searchtest_posts/search")[0].Body, `{"q":"pasta recipes","hybrid":{"embedder":"laravel","semanticRatio":1},"page":1,"hitsPerPage":1000}`)

	plain, plainHTTP := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "meilisearch"
		cfg.Search.Meilisearch = config.Meilisearch{Host: "http://meili.test", Key: "secret"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		if answer, ok := indexes(req); ok {
			return answer
		}
		return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202)
	})
	plain.Command("search:index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	removed := sent(plainHTTP, "PATCH /indexes/searchtest_posts/settings")
	if len(removed) != 1 {
		t.Fatalf("search:index without an embedder sent %d settings, want 1", len(removed))
	}
	var withoutEmbedder struct {
		Embedders jsontext.Value `json:"embedders"`
	}
	if err := json.Unmarshal(removed[0].Body, &withoutEmbedder); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the embedders without MEILISEARCH_EMBEDDING_SOURCE", withoutEmbedder.Embedders, `{"laravel":null}`)
}

func TestMeilisearchWritesTaggedFieldsAndTranslatesSearches(t *testing.T) {
	indexes := meilisearchIndexes()
	client, http := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "meilisearch"
		cfg.Search.Meilisearch = config.Meilisearch{Host: "http://meili.test/", Key: "secret"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		if answer, ok := indexes(req); ok {
			return answer
		}
		switch routeOf(req) {
		case "POST /indexes/searchtest_posts/search":
			// The index is behind the database: it still holds post 99.
			return httpclienttest.JSON(map[string]any{"hits": []any{map[string]any{"id": 3}, map[string]any{"id": 99}, map[string]any{"id": 2}}, "totalHits": 3, "facetDistribution": map[string]any{"user_id": map[string]any{"1": 1, "2": 1}}})
		}
		return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202)
	})
	ctx := client.Context()
	_, _, posts := seed(t, ctx)

	upserts := sent(http, "POST /indexes/searchtest_posts/documents")
	if len(upserts) != 4 {
		t.Fatalf("sent %d upserts, want one for each of the 4 posts", len(upserts))
	}
	if upserts[0].URL != "http://meili.test/indexes/searchtest_posts/documents?primaryKey=id" || !upserts[0].HasHeader("Authorization", "Bearer secret") {
		t.Errorf("sent the first upsert to %s with %v, want the primary key and the API key", upserts[0].URL, upserts[0].Header)
	}
	assertJSON(t, "the first upsert", upserts[0].Body, `[{"id":1,"user_id":1,"title":"Hello World","slug":"hello-world","body":"A first post.","published":true,"created_at":`+seededAtText+`}]`)

	if err := model.Delete(ctx, &posts[0]); err != nil {
		t.Fatal(err)
	}
	deletes := sent(http, "POST /indexes/searchtest_posts/documents/delete-batch")
	if len(deletes) != 1 {
		t.Fatalf("sent %d deletes, want 1", len(deletes))
	}
	assertJSON(t, "the delete", deletes[0].Body, `[1]`)

	found, err := search.Query[post]("carbonara").
		WhereEq("published", true).
		WhereIn("user_id", []int64{1, 2}).
		WhereGe("created_at", time.Unix(seededAt, 0)).
		WhereNe("slug", `say "hi" \ now`).
		WhereLt("slug", "z").
		OrderByDesc("created_at").
		Limit(20).
		With("user").
		Get(ctx)
	if got := mustTitles(t, found, err); !slices.Equal(got, []string{"Weeknight dinners", "Carbonara at home"}) {
		t.Errorf("found %q, want the engine's order without post 99, whose row is gone", got)
	}
	if found[0].User == nil || found[0].User.Name != "Abigail" {
		t.Errorf("the first post's user is %v, want Abigail, whom With loads", found[0].User)
	}
	searches := sent(http, "POST /indexes/searchtest_posts/search")
	assertJSON(t, "the search", searches[0].Body, `{"q":"carbonara","filter":"published=true AND user_id IN [1, 2] AND created_at>=`+seededAtText+` AND slug!=\"say \\\"hi\\\" \\\\ now\" AND slug<\"z\"","sort":["created_at:desc","id:desc"],"page":1,"hitsPerPage":20}`)

	page, err := search.Query[post]("carbonara").Paginate(ctx, pagination.Page{Number: 2, Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total() != 3 {
		t.Errorf("the page counts %d matches, want Meilisearch's totalHits, 3", page.Total())
	}
	if _, err := search.Query[post]("carbonara").SimplePaginate(ctx, pagination.Page{Number: 2, Size: 2}); err != nil {
		t.Fatal(err)
	}
	searches = sent(http, "POST /indexes/searchtest_posts/search")
	assertJSON(t, "the page's search", searches[1].Body, `{"q":"carbonara","page":2,"hitsPerPage":2}`)
	assertJSON(t, "the simple page's search", searches[2].Body, `{"q":"carbonara","offset":2,"limit":3}`)

	keys, err := search.Query[post]("carbonara").Keys(ctx)
	if err != nil || !slices.Equal(keys, []any{int64(3), int64(99), int64(2)}) {
		t.Errorf("Keys returned %v and %v, want the engine's keys as int64s", keys, err)
	}

	raw, err := search.Query[post]("carbonara").WhereEq("user_id", 1).Options(map[string]any{"facets": []string{"user_id"}, "filter": "published = true OR user_id = 2"}).Raw(ctx)
	if err != nil || raw["facetDistribution"] == nil {
		t.Errorf("Raw returned %v and %v, want Meilisearch's answer with its facets", raw, err)
	}
	searches = sent(http, "POST /indexes/searchtest_posts/search")
	assertJSON(t, "the search with options", searches[len(searches)-1].Body, `{"q":"carbonara","filter":"published = true OR user_id = 2","facets":["user_id"],"page":1,"hitsPerPage":1000}`)

	client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	created := sent(http, "POST /indexes")
	assertJSON(t, "the index", created[0].Body, `{"uid":"searchtest_posts","primaryKey":"id"}`)
	// SyncIndex awaits creation before reading settings, and awaits the settings
	// task before returning so subsequent searches see the new settings.
	all := http.Sent()
	creation := slices.Index(all, created[0])
	read := slices.IndexFunc(all, func(req *httpclienttest.Request) bool {
		return routeOf(req) == "GET /indexes/searchtest_posts/settings"
	})
	if creation < 0 || read < creation || routeOf(all[creation+1]) != "GET /tasks/1" {
		t.Errorf("search:index read the new index's settings at request %d, after creating it at %d, want the creation task awaited between them", read, creation)
	}
	settings := sent(http, "PATCH /indexes/searchtest_posts/settings")
	if len(settings) != 1 {
		t.Fatalf("sent %d settings for searchtest_posts, want 1", len(settings))
	}
	if patch := slices.Index(all, settings[0]); patch+1 >= len(all) || routeOf(all[patch+1]) != "GET /tasks/2" {
		t.Errorf("search:index didn't await the settings task after sending the settings at request %d", patch)
	}
	assertJSON(t, "the settings", settings[0].Body, `{"searchableAttributes":["title","slug","body"],"filterableAttributes":["id","user_id","slug","published","created_at"],"sortableAttributes":["id","created_at"],"rankingRules":["sort","words","typo","proximity","attributeRank","wordPosition","exactness"]}`)

	client.Command("search:index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	if again := sent(http, "POST /indexes"); len(again) != len(created) {
		t.Errorf("the second search:index created %d indexes, want none after the first", len(again)-len(created))
	}
	if settings := sent(http, "PATCH /indexes/searchtest_posts/settings"); len(settings) != 2 {
		t.Errorf("the second search:index sent %d settings, want the settings again", len(settings)-1)
	} else {
		assertJSON(t, "the second settings", settings[1].Body, string(settings[0].Body))
	}

	client.Command("search:flush post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` flushed.")
	client.Command("search:delete-index old_posts").AssertSuccessful().AssertErrorOutputContains("Index `old_posts` doesn't exist, so there's nothing to delete.")
	client.Command("search:delete-index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` deleted.")
	client.Command("search:index Nope").AssertFailed().AssertErrorOutputContains("no searchable model is called `Nope`; the searchable models are `search_test.post`")
	if len(sent(http, "DELETE /indexes/searchtest_posts/documents")) != 1 || len(sent(http, "DELETE /indexes/searchtest_posts")) != 1 || len(sent(http, "DELETE /indexes/old_posts")) != 0 {
		t.Errorf("flush and delete-index sent %v", http.Sent())
	}
}

func TestTypesenseCreatesTheCollectionOnTheFirstWriteAndTranslatesSearches(t *testing.T) {
	var exists atomic.Bool
	client, http := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "typesense"
		cfg.Search.Typesense = config.Typesense{Host: "typesense.test", Port: 8108, Protocol: "http", APIKey: "xyz"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		switch routeOf(req) {
		case "POST /collections/searchtest_posts/documents/import":
			if !exists.Load() {
				return httpclienttest.JSON(map[string]any{"message": "Not Found"}).WithStatus(404)
			}
			return httpclienttest.Text(`{"success":true}`)
		case "POST /collections":
			exists.Store(true)
			return httpclienttest.JSON(map[string]any{}).WithStatus(201)
		case "GET /collections/searchtest_posts/documents/search":
			return httpclienttest.JSON(map[string]any{"found": 3, "hits": []any{
				map[string]any{"document": map[string]any{"id": "3"}},
				map[string]any{"document": map[string]any{"id": "99"}},
				map[string]any{"document": map[string]any{"id": "2"}},
			}})
		case "GET /collections/searchtest_posts":
			// The title has a facet its tags no longer give it, and created_at is new.
			return httpclienttest.JSON(map[string]any{"name": "searchtest_posts", "fields": []any{
				map[string]any{"name": "user_id", "type": "int64", "facet": true, "sort": false, "optional": false, "index": true},
				map[string]any{"name": "title", "type": "string", "facet": true, "sort": false, "optional": false, "index": true},
				map[string]any{"name": "slug", "type": "string", "facet": true, "sort": false, "optional": false},
				map[string]any{"name": "body", "type": "string", "facet": false, "sort": false, "optional": false},
				map[string]any{"name": "published", "type": "bool", "facet": true, "sort": false, "optional": false},
			}})
		case "GET /collections/published_posts", "GET /collections/counted_posts":
			return httpclienttest.JSON(map[string]any{"message": "Not Found"}).WithStatus(404)
		}
		return httpclienttest.JSON(map[string]any{})
	})
	ctx := client.Context()
	_, _, posts := seed(t, ctx)

	imports := sent(http, "POST /collections/searchtest_posts/documents/import")
	if len(imports) != 5 || !strings.HasSuffix(imports[0].URL, "/collections/searchtest_posts/documents/import?action=upsert") || !imports[0].HasHeader("X-TYPESENSE-API-KEY", "xyz") {
		t.Fatalf("sent %d imports, want the first post's twice, around the collection's creation, then one for each other post", len(imports))
	}
	assertJSON(t, "the first import", imports[1].Body, `{"id":"1","user_id":1,"title":"Hello World","slug":"hello-world","body":"A first post.","published":true,"created_at":`+seededAtText+`}`)
	schema := `{"name":"searchtest_posts","fields":[
		{"name":"user_id","type":"int64","facet":true,"sort":false,"optional":false},
		{"name":"title","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"slug","type":"string","facet":true,"sort":false,"optional":false},
		{"name":"body","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"published","type":"bool","facet":true,"sort":false,"optional":false},
		{"name":"created_at","type":"int64","facet":true,"sort":true,"optional":false}]}`
	assertJSON(t, "the collection", sent(http, "POST /collections")[0].Body, schema)

	if err := model.Delete(ctx, &posts[0]); err != nil {
		t.Fatal(err)
	}
	deletes := sent(http, "DELETE /collections/searchtest_posts/documents")
	if len(deletes) != 1 || query(deletes[0])["filter_by"] != "id:=[`1`]" {
		t.Errorf("sent the deletes %v, want one that filters by the id `1`", deletes)
	}

	found, err := search.Query[post]("carbonara").
		WhereEq("published", true).
		WhereIn("user_id", []int64{1, 2}).
		WhereGe("created_at", time.Unix(seededAt, 0)).
		WhereNe("slug", `say "hi" \ now`).
		WhereNotIn("id", []int64{4}).
		OrderByDesc("created_at").
		Limit(20).
		Get(ctx)
	if got := mustTitles(t, found, err); !slices.Equal(got, []string{"Weeknight dinners", "Carbonara at home"}) {
		t.Errorf("found %q, want the engine's order without post 99, whose row is gone", got)
	}
	want := map[string]string{
		"q": "carbonara", "query_by": "title,slug,body", "query_by_weights": "3,1,1",
		"filter_by": "published:=true && user_id:=[1, 2] && created_at:>=" + seededAtText + " && slug:!=`say \"hi\" \\ now` && id:!=[`4`]",
		"sort_by":   "created_at:desc", "page": "1", "per_page": "20",
	}
	if got := query(sent(http, "GET /collections/searchtest_posts/documents/search")[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("searched with %v, want %v", got, want)
	}

	// Without a limit, Get asks for the first 1,000 matches, 250 at a time,
	// and stops when a page has fewer.
	if _, err := search.Query[post]("carbonara").Get(ctx); err != nil {
		t.Fatal(err)
	}
	searches := sent(http, "GET /collections/searchtest_posts/documents/search")
	if len(searches) != 2 || query(searches[1])["per_page"] != "250" || query(searches[1])["page"] != "1" {
		t.Errorf("Get without a limit sent %d searches, the last with %v", len(searches)-1, query(searches[len(searches)-1]))
	}

	if _, err := search.Query[post]("carbonara").WhereEq("published", true).Options(map[string]any{"filter_by": "user_id:=2 || user_id:=3", "query_by": "title"}).Get(ctx); err != nil {
		t.Fatal(err)
	}
	searches = sent(http, "GET /collections/searchtest_posts/documents/search")
	got := query(searches[len(searches)-1])
	if got["filter_by"] != "user_id:=2 || user_id:=3" || got["query_by"] != "title" {
		t.Errorf("the search with options sent %v, want the application's filter_by and query_by", got)
	}

	for _, test := range []struct {
		search *search.Builder[post]
		want   string
	}{
		{search.Query[post]("carbonara").OrderBy("id"), "search: Typesense keeps the key of collection searchtest_posts as each document's id, which it can't sort by; sort by a field tagged `sortable`, such as `created_at`"},
		{search.Query[post]("carbonara").WhereGt("id", 1), "search: Typesense keeps the key of collection searchtest_posts as each document's id, which it compares only as text; filter the key with WhereEq, WhereNe, WhereIn, or WhereNotIn"},
		{search.Query[post]("carbonara").WhereEq("slug", "a`b"), "search: Typesense can't filter by \"a`b\", because it has no way to escape its backtick"},
	} {
		if _, err := test.search.Get(ctx); err == nil || err.Error() != test.want {
			t.Errorf("the search returned %v, want %q", err, test.want)
		}
	}

	client.Command("search:index").AssertSuccessful()
	patches := sent(http, "PATCH /collections/searchtest_posts")
	if len(patches) != 1 {
		t.Fatalf("sent %d changes to searchtest_posts, want 1", len(patches))
	}
	// SyncIndex adds missing fields as optional (existing documents lack them)
	// and leaves existing fields unchanged.
	assertJSON(t, "the collection's changes", patches[0].Body, `{"fields":[
		{"name":"created_at","type":"int64","facet":true,"sort":true,"optional":true}]}`)

	client.Command("search:flush post").AssertSuccessful()
	all := http.Sent()
	if flush := all[len(all)-1]; flush.Method != "DELETE" || flush.URL != "http://typesense.test:8108/collections/searchtest_posts/documents?truncate=true" || len(sent(http, "DELETE /collections/searchtest_posts")) != 0 {
		t.Errorf("flush sent %s %s, want the documents' deletion with truncate", flush.Method, flush.URL)
	}
}

type product struct {
	ID    int64           `json:"id"`
	Name  string          `json:"name" search:"text"`
	Price numeric.Decimal `json:"price" search:"filterable,sortable"`
}

func (product) TableName() string { return "searchtest_products" }

func TestDecimalFieldsAreIndexedFilteredAndSortedAsNumbers(t *testing.T) {
	cfg := sqliteConfig(t, func(t *testing.T, conn *db.DB) {
		if err := conn.Schema().Create(t.Context(), "searchtest_products", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.Decimal("price", 8, 2)
		}); err != nil {
			t.Fatal(err)
		}
	})
	cfg.Search.Engine = "typesense"
	cfg.Search.Typesense = config.Typesense{Host: "typesense.test", Port: 8108, Protocol: "http", APIKey: "xyz"}
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{product{}}})
	var exists atomic.Bool
	http := httpclienttest.New(client).PreventStrayRequests().Respond("*", httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
		switch routeOf(req) {
		case "POST /collections/searchtest_products/documents/import":
			if !exists.Load() {
				return httpclienttest.JSON(map[string]any{"message": "Not Found"}).WithStatus(404)
			}
			return httpclienttest.Text(`{"success":true}`)
		case "POST /collections":
			exists.Store(true)
			return httpclienttest.JSON(map[string]any{}).WithStatus(201)
		}
		return httpclienttest.JSON(map[string]any{"found": 0, "hits": []any{}})
	}))
	ctx := client.Context()
	if err := model.Create(ctx, &product{Name: "Mug", Price: numeric.MustParse("19.99")}); err != nil {
		t.Fatal(err)
	}

	assertJSON(t, "the collection", sent(http, "POST /collections")[0].Body, `{"name":"searchtest_products","fields":[
		{"name":"name","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"price","type":"float","facet":true,"sort":true,"optional":false}]}`)
	imports := sent(http, "POST /collections/searchtest_products/documents/import")
	assertJSON(t, "the import", imports[len(imports)-1].Body, `{"id":"1","name":"Mug","price":19.99}`)

	if _, err := search.Query[product]("mug").WhereLe("price", numeric.MustParse("25.50")).OrderBy("price").Get(ctx); err != nil {
		t.Fatal(err)
	}
	got := query(sent(http, "GET /collections/searchtest_products/documents/search")[0])
	if got["filter_by"] != "price:<=25.5" || got["sort_by"] != "price:asc" {
		t.Errorf("searched with %v, want price:<=25.5 sorted by price:asc", got)
	}
}

// turbopufferSchema returns schema, as a write sends it, as Turbopuffer's
// metadata answers with it: each attribute's settings, filterable unless
// it's searched by its text.
func turbopufferSchema(schema map[string]any) map[string]any {
	held := map[string]any{}
	for name, settings := range schema {
		attribute, ok := settings.(map[string]any)
		switch {
		case name == "id":
			held[name] = map[string]any{"type": settings}
			continue
		case !ok:
			held[name] = map[string]any{"type": settings, "filterable": true}
			continue
		}
		attribute = maps.Clone(attribute)
		if attribute["full_text_search"] == false {
			delete(attribute, "full_text_search")
			attribute["filterable"] = false
		}
		if attribute["full_text_search"] != nil {
			attribute["full_text_search"] = map[string]any{"k1": 1.2, "tokenizer": "word_v4"}
			if attribute["filterable"] == nil {
				attribute["filterable"] = false
			}
		}
		held[name] = attribute
	}

	return held
}

func TestTurbopufferRanksByBM25AndCountsTheMatches(t *testing.T) {
	var mu sync.Mutex
	var held map[string]any
	client, http := engineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "turbopuffer"
		cfg.Search.Turbopuffer = config.Turbopuffer{APIKey: "tpuf_test", Region: "gcp-us-central1"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		mu.Lock()
		defer mu.Unlock()
		switch routeOf(req) {
		case "GET /v1/namespaces/searchtest_posts/metadata":
			if held == nil {
				return httpclienttest.JSON(map[string]any{"status": "error", "error": "namespace not found"}).WithStatus(404)
			}
			return httpclienttest.JSON(map[string]any{"approx_row_count": 3, "schema": held})
		case "POST /v2/namespaces/searchtest_posts":
			var write struct {
				Schema map[string]any `json:"schema"`
			}
			if json.Unmarshal(req.Body, &write) == nil && write.Schema != nil {
				if held == nil {
					held = map[string]any{}
				}
				maps.Copy(held, turbopufferSchema(write.Schema))
			}
		case "DELETE /v2/namespaces/searchtest_posts":
			held = nil
		}
		if routeOf(req) == "POST /v2/namespaces/searchtest_posts/query" {
			if strings.Contains(string(req.Body), "aggregate_by") {
				return httpclienttest.JSON(map[string]any{"aggregations": map[string]any{"count": 3}})
			}
			return httpclienttest.JSON(map[string]any{"rows": []any{
				map[string]any{"id": 3, "$dist": 1.5},
				map[string]any{"id": 99, "$dist": 1.2},
				map[string]any{"id": 2, "$dist": 0.9},
			}})
		}
		return httpclienttest.JSON(map[string]any{"status": "OK"})
	})
	ctx := client.Context()
	_, _, posts := seed(t, ctx)

	writes := sent(http, "POST /v2/namespaces/searchtest_posts")
	if len(writes) != 4 || writes[0].URL != "https://gcp-us-central1.turbopuffer.com/v2/namespaces/searchtest_posts" || !writes[0].HasHeader("Authorization", "Bearer tpuf_test") {
		t.Fatalf("sent %d writes, want one for each of the 4 posts to the region's API with the key", len(writes))
	}
	schema := `{"id":"uint","user_id":"int","title":{"type":"string","full_text_search":true},"slug":{"type":"string","full_text_search":true,"filterable":true},"body":{"type":"string","full_text_search":true},"published":"bool","created_at":"int"}`
	assertJSON(t, "the first write", writes[0].Body, `{"upsert_rows":[{"id":1,"user_id":1,"title":"Hello World","slug":"hello-world","body":"A first post.","published":true,"created_at":`+seededAtText+`}],"schema":`+schema+`}`)

	if err := model.Delete(ctx, &posts[0]); err != nil {
		t.Fatal(err)
	}
	writes = sent(http, "POST /v2/namespaces/searchtest_posts")
	assertJSON(t, "the delete", writes[len(writes)-1].Body, `{"deletes":[1]}`)

	page, err := search.Query[post]("carbonara").WhereEq("published", true).WhereIn("id", []int64{2, 3, 99}).Paginate(ctx, pagination.Page{Number: 1, Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTitles(t, page.Items(), nil); !slices.Equal(got, []string{"Weeknight dinners"}) || page.Total() != 3 {
		t.Errorf("the page has %q of %d, want the first two rows' posts, without post 99, of the 3 that match", got, page.Total())
	}
	queries := sent(http, "POST /v2/namespaces/searchtest_posts/query")
	filters := `["And",[["published","Eq",true],["id","In",[2,3,99]]]]`
	assertJSON(t, "the query", queries[0].Body, `{"rank_by":["Sum",[["Product",3,["Sum",[["title","BM25","carbonara"],["title","BM25","carbonara",{"last_as_prefix":true}]]]],["Sum",[["slug","BM25","carbonara"],["slug","BM25","carbonara",{"last_as_prefix":true}]]],["Sum",[["body","BM25","carbonara"],["body","BM25","carbonara",{"last_as_prefix":true}]]]]],"filters":`+filters+`,"limit":2}`)
	assertJSON(t, "the count", queries[1].Body, `{"aggregate_by":{"count":["Count"]},"filters":["And",[`+filters+`,["Or",[["title","ContainsAnyToken","carbonara",{"last_as_prefix":true}],["slug","ContainsAnyToken","carbonara",{"last_as_prefix":true}],["body","ContainsAnyToken","carbonara",{"last_as_prefix":true}]]]]]}`)

	// Only the last word uses last_as_prefix so whole words keep their BM25 score.
	second, err := search.Query[post]("weeknight  carb").Get(ctx)
	if got := mustTitles(t, second, err); !slices.Equal(got, []string{"Weeknight dinners", "Carbonara at home"}) {
		t.Errorf("found %q", got)
	}
	queries = sent(http, "POST /v2/namespaces/searchtest_posts/query")
	assertJSON(t, "the query without a limit", queries[len(queries)-1].Body, `{"rank_by":["Sum",[["Product",3,["Sum",[["title","BM25","weeknight  carb"],["title","BM25","carb",{"last_as_prefix":true}]]]],["Sum",[["slug","BM25","weeknight  carb"],["slug","BM25","carb",{"last_as_prefix":true}]]],["Sum",[["body","BM25","weeknight  carb"],["body","BM25","carb",{"last_as_prefix":true}]]]]],"limit":1000}`)

	if _, err := search.Query[post]("carbonara").OrderByDesc("created_at").Get(ctx); err == nil || err.Error() != "search: Turbopuffer can't order a search of namespace searchtest_posts with terms by `created_at`; Turbopuffer ranks a query by its text or by one attribute, not both, so remove OrderBy, or use another engine" {
		t.Errorf("the ordered search returned %v", err)
	}
	for _, test := range []struct {
		search *search.Builder[post]
		want   string
	}{
		{search.Query[post]("").OrderByDesc("created_at"), `{"rank_by":["created_at","desc"],"limit":1000}`},
		{search.Query[post](" ").WhereEq("published", true), `{"rank_by":["id","asc"],"limit":1000,"filters":["published","Eq",true]}`},
	} {
		if _, err := test.search.Get(ctx); err != nil {
			t.Fatal(err)
		}
		queries = sent(http, "POST /v2/namespaces/searchtest_posts/query")
		assertJSON(t, "the query without terms", queries[len(queries)-1].Body, test.want)
	}
	if _, err := search.Query[post]("").OrderBy("created_at").OrderBy("id").Get(ctx); err == nil || !strings.Contains(err.Error(), "Turbopuffer orders a search of namespace searchtest_posts by one attribute") {
		t.Errorf("the search with two orders returned %v", err)
	}
	before := len(sent(http, "POST /v2/namespaces/searchtest_posts/query"))
	past, err := search.Query[post]("carbonara").Paginate(ctx, pagination.Page{Number: 1001, Size: 10})
	if err != nil || len(past.Items()) != 0 || past.Total() != 3 {
		t.Errorf("the page past 10,000 has %d of %d posts, %v, want none of the 3 that match", len(past.Items()), past.Total(), err)
	}
	if queries = sent(http, "POST /v2/namespaces/searchtest_posts/query"); len(queries) != before+1 || !strings.Contains(string(queries[before].Body), "aggregate_by") {
		t.Errorf("the page past 10,000 sent %d queries, want only the count", len(queries)-before)
	}

	if _, err := search.Query[post]("carbonara").WhereEq("user_id", 1).Options(map[string]any{"filters": []any{"Or", []any{[]any{"published", "Eq", true}, []any{"user_id", "Eq", 2}}}}).Paginate(ctx, pagination.Page{Number: 1, Size: 10}); err != nil {
		t.Fatal(err)
	}
	queries = sent(http, "POST /v2/namespaces/searchtest_posts/query")
	// Options replace Laravel's filters in the query while the count uses Laravel's filters.
	for i, want := range map[int]string{
		len(queries) - 2: `["Or",[["published","Eq",true],["user_id","Eq",2]]]`,
		len(queries) - 1: `["And",[["user_id","Eq",1],["Or",[["title","ContainsAnyToken","carbonara",{"last_as_prefix":true}],["slug","ContainsAnyToken","carbonara",{"last_as_prefix":true}],["body","ContainsAnyToken","carbonara",{"last_as_prefix":true}]]]]]`,
	} {
		var filtered struct {
			Filters jsontext.Value `json:"filters"`
		}
		if err := json.Unmarshal(queries[i].Body, &filtered); err != nil {
			t.Fatal(err)
		}
		assertJSON(t, "the filters with the application's", filtered.Filters, want)
	}

	mu.Lock()
	held = nil
	mu.Unlock()
	client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	writes = sent(http, "POST /v2/namespaces/searchtest_posts")
	assertJSON(t, "the index's schema", writes[len(writes)-1].Body, `{"create_namespace":true,"schema":`+schema+`}`)
	client.Command("search:index post").AssertSuccessful().AssertErrorOutputContains("Index `searchtest_posts` synced.")
	again := sent(http, "POST /v2/namespaces/searchtest_posts")
	if len(again) != len(writes)+1 {
		t.Fatalf("the second search:index sent %d writes, want 1", len(again)-len(writes))
	}
	assertJSON(t, "the second schema", again[len(again)-1].Body, `{"schema":`+schema+`}`)

	client.Command("search:flush post").AssertSuccessful()
	var deleted []string
	for _, req := range http.Sent() {
		if req.Method == "DELETE" {
			deleted = append(deleted, req.URL)
		}
	}
	if !slices.Equal(deleted, []string{"https://gcp-us-central1.turbopuffer.com/v2/namespaces/searchtest_posts"}) {
		t.Errorf("flush deleted %q, want only the namespace searchtest_posts", deleted)
	}
}

func TestSearchEngineIsChosenByName(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Search.Engine = "algolia"
	_, err := laravel.New(laravel.Options{Config: cfg, Searchable: []any{post{}}})
	if want := `search: SEARCH_ENGINE is set to "algolia", which isn't a search engine: use database, discard, meilisearch, turbopuffer, typesense, or an engine in laravel.Options.SearchEngines`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("New returned %v, want an error containing %q", err, want)
	}

	engine := &recorder{}
	cfg = sqliteConfig(t, createTables)
	cfg.Search.Engine = "algolia"
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{post{}}, SearchEngines: map[string]search.Engine{"algolia": engine}})
	seed(t, client.Context())
	if n := engine.documents.Load(); n != 4 {
		t.Errorf("the custom engine received %d documents, want the 4 posts", n)
	}
	if got, err := search.Query[post]("carbonara").Get(client.Context()); err != nil || len(got) != 0 {
		t.Errorf("the search returned %v and %v, want no posts from an engine that keeps none", got, err)
	}
}

func TestAFailedSyncIsReportedAndTheWriteSucceeds(t *testing.T) {
	cfg := sqliteConfig(t, createTables)
	cfg.Search.Engine = "down"
	var reported []string
	errs := web.Errors{Report: func(_ context.Context, err error) { reported = append(reported, err.Error()) }}
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Errors: errs, Searchable: []any{post{}}, SearchEngines: map[string]search.Engine{"down": down{}}})
	ctx := client.Context()

	// The row is already saved, so model writes succeed and report the sync error.
	outside := post{Title: "Outside a transaction", Slug: "outside", UserID: 1}
	if err := model.Create(ctx, &outside); err != nil {
		t.Errorf("model.Create outside a transaction returned %v, want nil once the row is saved", err)
	}
	client.AssertReported(errSearchDown)
	want := fmt.Sprintf("search: the write of search_test.post %d is saved, but syncing it failed, so the index may not have it; sync the row again with search.Sync, or run `search:import post`: the search service is down", outside.ID)
	if len(reported) != 1 || reported[0] != want {
		t.Errorf("the failed sync reported %q, want %q", reported, want)
	}
	if err := db.Transaction(ctx, func(ctx context.Context) error {
		return model.Create(ctx, &post{Title: "Inside a transaction", Slug: "inside", UserID: 1})
	}); err != nil {
		t.Errorf("the transaction returned %v, want nil once the row is committed", err)
	}
	if err := model.Update(ctx, &outside, db.Values{"title": "Renamed"}); err != nil {
		t.Errorf("model.Update returned %v, want nil once the row is saved", err)
	}
	if err := model.Delete(ctx, &outside); err != nil {
		t.Errorf("model.Delete returned %v, want nil once the row is deleted", err)
	}
	if n, err := model.Query[post]().Count(ctx); err != nil || n != 1 {
		t.Errorf("the table holds %d posts, %v, want the one inside the transaction", n, err)
	}

	if err := search.Sync(ctx, model.Query[post]()); !errors.Is(err, errSearchDown) {
		t.Errorf("search.Sync returned %v, want the engine's error", err)
	}
	indexed := client.Command("search:index post").AssertFailed().AssertErrorOutputContains("index searchtest_posts of search_test.post: the search service is down")
	if !errors.Is(indexed.Err, errSearchDown) || strings.HasPrefix(indexed.Err.Error(), "search: ") {
		t.Errorf("search:index returned %q, want an error that wraps the engine's and leaves out the search: prefix", indexed.Err)
	}
}

var errSearchDown = errors.New("the search service is down")

// down is a custom engine whose writes fail.
type down struct{ search.Discard }

func (down) Upsert(context.Context, *search.Index, []search.Document) error { return errSearchDown }

func (down) Delete(context.Context, *search.Index, []any) error { return errSearchDown }

func (down) SyncIndex(context.Context, *search.Index) error { return errSearchDown }

// recorder is a custom engine that counts the documents it's given, and
// otherwise discards them.
type recorder struct {
	search.Discard
	documents atomic.Int64
}

func (r *recorder) Upsert(_ context.Context, _ *search.Index, documents []search.Document) error {
	r.documents.Add(int64(len(documents)))
	return nil
}

// query returns the query parameters of req.
func query(req *httpclienttest.Request) map[string]string {
	u, _ := url.Parse(req.URL)
	params := map[string]string{}
	for name, values := range u.Query() {
		params[name] = values[0]
	}

	return params
}

// article is a post whose documents hold its author's name, which isn't one
// of its columns.
type article struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id"`
	Title     string    `json:"title"`
	Slug      string    `json:"slug"`
	Body      string    `json:"body"`
	Published bool      `json:"published"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	User      *author   `json:"user,omitzero" model:"belongs_to,foreign_key=user_id"`
}

type articleDocument struct {
	Title  string `search:"text,weight=2"`
	Author string `search:"text,filterable"`
	UserID int64  `search:"filterable"`
}

func (article) TableName() string   { return "searchtest_posts" }
func (article) SearchIndex() string { return "articles" }

func (article) SearchIndexed(q *model.Builder[article]) *model.Builder[article] {
	return q.WhereEq("published", true).With("user")
}

func (a article) SearchDocument(ctx context.Context) (articleDocument, error) {
	return articleDocument{Title: a.Title, Author: a.User.Name, UserID: a.UserID}, nil
}

func TestDocumentStructsHoldTheFieldsTheyTag(t *testing.T) {
	cfg := sqliteConfig(t, createTables)
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{article{}}})
	ctx := client.Context()
	taylor := author{Name: "Taylor"}
	if err := model.Create(ctx, &taylor); err != nil {
		t.Fatal(err)
	}
	a := article{UserID: taylor.ID, Title: "Carbonara at home", Published: true}
	if err := model.Create(ctx, &a); err != nil {
		t.Fatal(err)
	}

	// The database engine searches the document's fields that are columns.
	found, err := search.Query[article]("carbonara").WhereEq("user_id", taylor.ID).Get(ctx)
	if err != nil || len(found) != 1 {
		t.Fatalf("found %v and %v, want the article by its title", found, err)
	}
	if _, err := search.Query[article]("carbonara").WhereEq("author", "Taylor").Get(ctx); err == nil || err.Error() != "search: the `database` engine searches `search_test.article`'s table, which has no column `author` for `search_test.articleDocument`'s `Author` field; filter and sort by fields that are columns of `search_test.article`, or set SEARCH_ENGINE to an engine that keeps an index" {
		t.Errorf("the filter on the author returned %v", err)
	}
	if _, err := search.Query[article]("carbonara").WhereEq("published", true).Get(ctx); err == nil || err.Error() != "search: `search_test.articleDocument` has no field for `published`; `search_test.article`'s SearchDocument returns a `search_test.articleDocument`, whose fields replace the model's in the index, so add the field to `search_test.articleDocument`, tagged `search:\"filterable\"`" {
		t.Errorf("the filter on a column the document doesn't have returned %v", err)
	}

	// An index's documents hold the document's tagged fields, which
	// SearchIndexed's eager loads fill.
	index := newMemory(t, client)
	if err := search.Sync(ctx, a); err != nil {
		t.Fatal(err)
	}
	documents := index.Documents[article]()
	want := map[string]any{"id": a.ID, "title": "Carbonara at home", "author": "Taylor", "user_id": taylor.ID}
	if len(documents) != 1 || !reflect.DeepEqual(documents[0], want) {
		t.Errorf("the index holds %v, want %v", documents, want)
	}
}

func TestNewRejectsSearchTagsBesideADocumentStruct(t *testing.T) {
	_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Searchable: []any{taggedArticle{}}})
	if want := "search: search_test.taggedArticle has a SearchDocument method, so the index holds search_test.articleDocument's tagged fields, and search_test.taggedArticle.Title's search tag does nothing: move it to search_test.articleDocument"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("New returned %v, want an error containing %q", err, want)
	}
}

type taggedArticle struct {
	ID    int64
	Title string `search:"text"`
}

func (taggedArticle) SearchDocument(context.Context) (articleDocument, error) {
	return articleDocument{}, nil
}

// vectorEngineClient returns a test client like engineClient's, on
// PostgreSQL with pgvector when LARAVEL_TEST_POSTGRES_URL is set, of an
// application whose notes have an embedding that keywords embeds and whose
// posts have none, with the four notes, a fifth without text, and the posts
// seeded.
func vectorEngineClient(t *testing.T, configure func(cfg *config.Config), route func(req *httpclienttest.Request) httpclienttest.Answer) (context.Context, *laraveltest.Client, *httpclienttest.Fake) {
	t.Helper()
	file := os.Getenv("LARAVEL_TEST_POSTGRES_URL")
	if file == "" {
		t.Skip("LARAVEL_TEST_POSTGRES_URL isn't set")
	}
	conn, err := db.Open(db.Config{URL: file}, drivers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	createTables(t, conn)
	createNotes(t, conn)
	cfg := laraveltest.Config()
	cfg.Database.URL = file
	configure(cfg)
	client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{note{}, post{}}, SearchEmbedder: &keywords{}})
	fake := httpclienttest.New(client).PreventStrayRequests().Respond("*", httpclienttest.AnswerFunc(route))
	ctx := client.Context()
	seedNotes(t, ctx)
	if err := model.Create(ctx, &note{Category: "draft"}); err != nil {
		t.Fatal(err)
	}
	seed(t, ctx)

	return ctx, client, fake
}

// sentDocument returns the document with id that the last of requests
// holding it sent, as a JSON array of documents or as JSON lines.
func sentDocument(t *testing.T, requests []*httpclienttest.Request, rows string, id any) map[string]any {
	t.Helper()
	for _, req := range slices.Backward(requests) {
		var documents []map[string]any
		if rows != "" {
			var body map[string]jsontext.Value
			if json.Unmarshal(req.Body, &body) != nil || json.Unmarshal(body[rows], &documents) != nil {
				continue
			}
		} else if json.Unmarshal(req.Body, &documents) != nil {
			for line := range strings.Lines(string(req.Body)) {
				var d map[string]any
				if json.Unmarshal([]byte(line), &d) == nil {
					documents = append(documents, d)
				}
			}
		}
		for _, d := range documents {
			if reflect.DeepEqual(d["id"], id) {
				return d
			}
		}
	}
	t.Fatalf("no request sent the document %v", id)

	return nil
}

func TestMeilisearchSearchesByMeaning(t *testing.T) {
	indexes := meilisearchIndexes()
	ctx, client, http := vectorEngineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "meilisearch"
		cfg.Search.Meilisearch = config.Meilisearch{Host: "http://meili.test", Key: "secret", Embedder: config.NamedEmbedder{Name: "posts-embedder"}}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		if answer, ok := indexes(req); ok {
			return answer
		}
		if !strings.HasSuffix(routeOf(req), "/search") {
			return httpclienttest.JSON(map[string]any{"taskUid": 1}).WithStatus(202)
		}
		if strings.Contains(string(req.Body), `"hybrid"`) {
			return httpclienttest.JSON(map[string]any{"hits": []any{map[string]any{"id": 3}, map[string]any{"id": 1}}, "totalHits": 2, "facetDistribution": map[string]any{"category": map[string]any{"dessert": 2}}})
		}
		return httpclienttest.JSON(map[string]any{"hits": []any{}, "totalHits": 0})
	})

	upserts := sent(http, "POST /indexes/searchtest_notes/documents")
	if d := sentDocument(t, upserts, "", 1.0); !reflect.DeepEqual(d["_vectors"], map[string]any{"embedding": []any{1.0, 0.0, 0.0, 1.0}}) || d["embedding"] != nil {
		t.Errorf("sent the carbonara note as %v, want its embedding only under _vectors", d)
	}
	if d := sentDocument(t, upserts, "", 5.0); !reflect.DeepEqual(d["_vectors"], map[string]any{"embedding": nil}) {
		t.Errorf("sent the note without text as %v, want a null embedding", d)
	}

	found, err := search.Query[note]("pasta").Semantic().Limit(10).Get(ctx)
	if got := mustTitles(t, found, err); !slices.Equal(got, []string{"Spaghetti for dessert", "How I make carbonara"}) {
		t.Errorf("found %q, want Meilisearch's order", got)
	}
	assertJSON(t, "the semantic search", sent(http, "POST /indexes/searchtest_notes/search")[0].Body, `{"q":"pasta","vector":[1,0,0,1],"hybrid":{"embedder":"embedding","semanticRatio":1},"page":1,"hitsPerPage":10}`)

	page, err := search.Query[note]("pasta").Hybrid().Weights(1, 3).MinSimilarity(0.5).WhereEq("category", "dessert").Paginate(ctx, pagination.Page{Number: 2, Size: 1})
	if err != nil || page.Total() != 2 {
		t.Errorf("the hybrid search's page has %d matches, %v, want Meilisearch's 2", page.Total(), err)
	}
	assertJSON(t, "the hybrid search", sent(http, "POST /indexes/searchtest_notes/search")[1].Body, `{"q":"pasta","filter":"category=\"dessert\"","vector":[1,0,0,1],"hybrid":{"embedder":"embedding","semanticRatio":0.75},"rankingScoreThreshold":0.5,"page":2,"hitsPerPage":1}`)

	if _, err := search.Query[post]("pasta recipes").Semantic().Limit(10).Get(ctx); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the semantic search of posts", sent(http, "POST /indexes/searchtest_posts/search")[0].Body, `{"q":"pasta recipes","hybrid":{"embedder":"posts-embedder","semanticRatio":1},"page":1,"hitsPerPage":10}`)

	raw, err := search.Query[note]("pasta").Hybrid().Raw(ctx)
	if err != nil || !reflect.DeepEqual(raw["facetDistribution"], map[string]any{"category": map[string]any{"dessert": 2.0}}) {
		t.Errorf("the hybrid search's raw answer is %v, %v, want Meilisearch's answer", raw, err)
	}

	client.Command("search:index").AssertSuccessful()
	for _, settings := range sent(http, "PATCH /indexes/searchtest_notes/settings") {
		assertJSON(t, "the notes' settings", settings.Body, `{"searchableAttributes":["title","body"],"filterableAttributes":["id","category"],"sortableAttributes":["id","created_at"],"rankingRules":["sort","words","typo","proximity","attributeRank","wordPosition","exactness"],"embedders":{"embedding":{"source":"userProvided","dimensions":4}}}`)
	}
	for _, settings := range sent(http, "PATCH /indexes/searchtest_posts/settings") {
		if strings.Contains(string(settings.Body), "embedders") {
			t.Errorf("set the posts' settings to %s, want MEILISEARCH_EMBEDDER's embedder left as the index's settings have it", settings.Body)
		}
	}
}

func TestTypesenseSearchesByMeaningThroughMultiSearch(t *testing.T) {
	ctx, client, http := vectorEngineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "typesense"
		cfg.Search.Typesense = config.Typesense{Host: "typesense.test", Port: 8108, Protocol: "http", APIKey: "xyz", EmbeddingModel: "ts/all-MiniLM-L12-v2"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		found := map[string]any{"found": 2, "hits": []any{map[string]any{"document": map[string]any{"id": "3"}}, map[string]any{"document": map[string]any{"id": "1"}}}}
		switch routeOf(req) {
		case "POST /collections/searchtest_notes/documents/import", "POST /collections/searchtest_posts/documents/import":
			return httpclienttest.Text(`{"success":true}`)
		case "POST /multi_search":
			return httpclienttest.JSON(map[string]any{"results": []any{found}})
		case "GET /collections/searchtest_notes", "GET /collections/searchtest_posts":
			return httpclienttest.JSON(map[string]any{"message": "Not Found"}).WithStatus(404)
		}
		return httpclienttest.JSON(map[string]any{})
	})

	imports := sent(http, "POST /collections/searchtest_notes/documents/import")
	if d := sentDocument(t, imports, "", "1"); !reflect.DeepEqual(d["embedding"], []any{1.0, 0.0, 0.0, 1.0}) {
		t.Errorf("sent the carbonara note as %v, want its embedding", d)
	}
	d := sentDocument(t, imports, "", "5")
	if _, ok := d["embedding"]; ok {
		t.Errorf("sent the note without text as %v, want no embedding field", d)
	}
	// Typesense keeps a document's previous vector when an upsert omits it, so
	// unembedded documents are deleted right before import.
	all := http.Sent()
	imported := slices.IndexFunc(all, func(req *httpclienttest.Request) bool {
		return routeOf(req) == "POST /collections/searchtest_notes/documents/import" && strings.Contains(string(req.Body), `"id":"5"`)
	})
	if imported < 1 || all[imported-1].URL != "http://typesense.test:8108/collections/searchtest_notes/documents?filter_by=id%3A%3D%5B%605%60%5D" {
		t.Errorf("sent the note without text at request %d, want the deletion of its document just before it", imported)
	}

	found, err := search.Query[note]("pasta").Semantic().Limit(10).Get(ctx)
	if got := mustTitles(t, found, err); !slices.Equal(got, []string{"Spaghetti for dessert", "How I make carbonara"}) {
		t.Errorf("found %q, want Typesense's order", got)
	}
	hybrid, err := search.Query[note]("pasta").Hybrid().Weights(1, 3).MinSimilarity(0.5).Paginate(ctx, pagination.Page{Number: 2, Size: 1})
	if err != nil || hybrid.Total() != 2 {
		t.Errorf("the hybrid page has %d matches, %v, want Typesense's 2", hybrid.Total(), err)
	}
	searches := sent(http, "POST /multi_search")
	if len(searches) != 2 {
		t.Fatalf("sent %d multi-searches, want 2", len(searches))
	}
	assertJSON(t, "the semantic search", searches[0].Body, `{"searches":[{"collection":"searchtest_notes","q":"*","query_by":"title,body","vector_query":"embedding:([1, 0, 0, 1], k: 1000)","exclude_fields":"embedding","page":"1","per_page":"10"}]}`)
	assertJSON(t, "the hybrid search", searches[1].Body, `{"searches":[{"collection":"searchtest_notes","q":"pasta","query_by":"title,body","vector_query":"embedding:([1, 0, 0, 1], k: 1000, alpha: 0.75, distance_threshold: 0.5)","exclude_fields":"embedding","page":"2","per_page":"1"}]}`)

	if _, err := search.Query[post]("pasta recipes").Semantic().Limit(10).Get(ctx); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the semantic search of posts", sent(http, "POST /multi_search")[2].Body, `{"searches":[{"collection":"searchtest_posts","q":"pasta recipes","query_by":"embedding","prefix":"false","vector_query":"embedding:([], k: 1000)","exclude_fields":"embedding","page":"1","per_page":"10"}]}`)
	if _, err := search.Query[post]("pasta").Hybrid().Limit(10).Get(ctx); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, "the hybrid search of posts", sent(http, "POST /multi_search")[3].Body, `{"searches":[{"collection":"searchtest_posts","q":"pasta","query_by":"title,slug,body,embedding","query_by_weights":"3,1,1,0","prefix":"true,true,true,false","vector_query":"embedding:([], k: 1000, alpha: 0.5)","exclude_fields":"embedding","page":"1","per_page":"10"}]}`)

	client.Command("search:index").AssertSuccessful()
	collections := map[string][]byte{}
	for _, created := range sent(http, "POST /collections") {
		var collection struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(created.Body, &collection); err != nil {
			t.Fatal(err)
		}
		collections[collection.Name] = created.Body
	}
	if len(collections) != 2 {
		t.Fatalf("created the collections %v, want the notes and the posts", slices.Collect(maps.Keys(collections)))
	}
	assertJSON(t, "the notes' collection", collections["searchtest_notes"], `{"name":"searchtest_notes","fields":[
		{"name":"title","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"body","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"category","type":"string","facet":true,"sort":false,"optional":false},
		{"name":"created_at","type":"int64","facet":false,"sort":true,"optional":false},
		{"name":"embedding","type":"float[]","facet":false,"sort":false,"optional":true,"num_dim":4}]}`)
	assertJSON(t, "the posts' collection", collections["searchtest_posts"], `{"name":"searchtest_posts","fields":[
		{"name":"user_id","type":"int64","facet":true,"sort":false,"optional":false},
		{"name":"title","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"slug","type":"string","facet":true,"sort":false,"optional":false},
		{"name":"body","type":"string","facet":false,"sort":false,"optional":false},
		{"name":"published","type":"bool","facet":true,"sort":false,"optional":false},
		{"name":"created_at","type":"int64","facet":true,"sort":true,"optional":false},
		{"name":"embedding","type":"float[]","facet":false,"sort":false,"optional":false,"embed":{"from":["title","slug","body"],"model_config":{"model_name":"ts/all-MiniLM-L12-v2"}}}]}`)
}

func TestTurbopufferSearchesByMeaning(t *testing.T) {
	ctx, client, http := vectorEngineClient(t, func(cfg *config.Config) {
		cfg.Search.Engine = "turbopuffer"
		cfg.Search.Turbopuffer = config.Turbopuffer{APIKey: "tpuf_test", Region: "gcp-us-central1", EmbeddingModel: "openai/text-embedding-3-small"}
	}, func(req *httpclienttest.Request) httpclienttest.Answer {
		switch routeOf(req) {
		case "GET /v1/namespaces/searchtest_notes/metadata", "GET /v1/namespaces/searchtest_posts/metadata":
			return httpclienttest.JSON(map[string]any{"status": "error", "error": "namespace not found"}).WithStatus(404)
		case "POST /v2/namespaces/searchtest_notes/query":
			if strings.Contains(string(req.Body), "aggregate_by") {
				return httpclienttest.JSON(map[string]any{"aggregations": map[string]any{"count": 4}})
			}
			rows := []any{map[string]any{"id": 3, "$dist": 0.1}, map[string]any{"id": 1, "$dist": 0.2}}
			if strings.Contains(string(req.Body), "queries") {
				return httpclienttest.JSON(map[string]any{"results": []any{map[string]any{"rows": rows}}})
			}
			return httpclienttest.JSON(map[string]any{"rows": rows})
		case "POST /v2/namespaces/searchtest_posts/query":
			return httpclienttest.JSON(map[string]any{"rows": []any{map[string]any{"id": 2, "$dist": 0.1}, map[string]any{"id": 3, "$dist": 0.2}}})
		}
		return httpclienttest.JSON(map[string]any{"status": "OK"})
	})

	writes := sent(http, "POST /v2/namespaces/searchtest_notes")
	if d := sentDocument(t, writes, "upsert_rows", 1.0); !reflect.DeepEqual(d["embedding"], []any{1.0, 0.0, 0.0, 1.0}) {
		t.Errorf("wrote the carbonara note as %v, want its embedding", d)
	}
	if d := sentDocument(t, writes, "upsert_rows", 5.0); !reflect.DeepEqual(d["embedding"], []any{0.0, 0.0, 0.0, 0.0}) || strings.Contains(string(writes[4].Body), "deletes") {
		t.Errorf("wrote the note without text as %s, want a zero vector", writes[4].Body)
	}
	if err := model.Create(ctx, &post{UserID: 1}); err != nil {
		t.Fatal(err)
	}
	if d := sentDocument(t, sent(http, "POST /v2/namespaces/searchtest_posts"), "upsert_rows", 5.0); d["embedding_input"] != " " {
		t.Errorf("wrote the post without text as %v, want a space in embedding_input", d)
	}

	for _, s := range []*search.Builder[note]{search.Query[note]("pasta").Semantic().MinSimilarity(0.9), search.Query[note]("pasta").Hybrid().MinSimilarity(0.75)} {
		if _, err := s.Get(ctx); err == nil || err.Error() != "search: Turbopuffer has no similarity cutoff, so a search of namespace searchtest_notes can't use MinSimilarity; remove MinSimilarity, or use another engine" {
			t.Errorf("a search with MinSimilarity returned %v, want Turbopuffer's error", err)
		}
	}
	if queries := sent(http, "POST /v2/namespaces/searchtest_notes/query"); len(queries) != 0 {
		t.Errorf("the searches with MinSimilarity sent %d queries, want none", len(queries))
	}

	found, err := search.Query[note]("pasta").Semantic().Limit(10).Get(ctx)
	if got := mustTitles(t, found, err); !slices.Equal(got, []string{"Spaghetti for dessert", "How I make carbonara"}) {
		t.Errorf("found %q, want Turbopuffer's order", got)
	}
	page, err := search.Query[note]("pasta").Semantic().Paginate(ctx, pagination.Page{Number: 2, Size: 1})
	if err != nil || page.Total() != 4 || !slices.Equal(titlesOf(page.Items()), []string{"How I make carbonara"}) {
		t.Errorf("the second page has %q of %d, %v, want the carbonara note of 4", titlesOf(page.Items()), page.Total(), err)
	}
	hybrid, err := search.Query[note]("pasta").Hybrid().Weights(1, 3).WhereEq("category", "dessert").Get(ctx)
	if got := mustTitles(t, hybrid, err); !slices.Equal(got, []string{"Spaghetti for dessert", "How I make carbonara"}) {
		t.Errorf("the hybrid search found %q, want Turbopuffer's fused order", got)
	}
	queries := sent(http, "POST /v2/namespaces/searchtest_notes/query")
	assertJSON(t, "the semantic search", queries[0].Body, `{"rank_by":["embedding","ANN",[1,0,0,1]],"limit":10}`)
	assertJSON(t, "the paged semantic search", queries[1].Body, `{"rank_by":["embedding","ANN",[1,0,0,1]],"limit":2}`)
	assertJSON(t, "the count of the paged semantic search", queries[2].Body, `{"aggregate_by":{"count":["Count"]}}`)
	filter := `["category","Eq","dessert"]`
	text := `{"rank_by":["Sum",[["Sum",[["title","BM25","pasta"],["title","BM25","pasta",{"last_as_prefix":true}]]],["Sum",[["body","BM25","pasta"],["body","BM25","pasta",{"last_as_prefix":true}]]]]],"filters":` + filter + `,"limit":1000}`
	assertJSON(t, "the hybrid search", queries[3].Body, `{"queries":[`+text+`,{"rank_by":["embedding","ANN",[1,0,0,1]],"filters":`+filter+`,"limit":1000}],"rerank_by":["RRF",{"weights":[1,3]}]}`)

	if d := sentDocument(t, sent(http, "POST /v2/namespaces/searchtest_posts"), "upsert_rows", 1.0); d["embedding_input"] != "Hello World\n\nhello-world\n\nA first post." {
		t.Errorf("wrote the first post as %v, want its text fields joined in embedding_input", d)
	}
	posts, err := search.Query[post]("pasta recipes").Semantic().Limit(10).Get(ctx)
	if got := mustTitles(t, posts, err); !slices.Equal(got, []string{"Carbonara at home", "Weeknight dinners"}) {
		t.Errorf("found %q", got)
	}
	assertJSON(t, "the semantic search of posts", sent(http, "POST /v2/namespaces/searchtest_posts/query")[0].Body, `{"rank_by":["embedding_input","ANN",["Embed","pasta recipes"]],"limit":10}`)

	raw, err := search.Query[note]("pasta").Hybrid().Raw(ctx)
	if results, _ := raw["results"].([]any); err != nil || len(results) != 1 {
		t.Errorf("the hybrid search's raw answer is %v, %v, want Turbopuffer's fused list", raw, err)
	}

	client.Command("search:index").AssertSuccessful()
	writes = sent(http, "POST /v2/namespaces/searchtest_posts")
	assertJSON(t, "the posts' schema", writes[len(writes)-1].Body, `{"create_namespace":true,"distance_metric":"cosine_distance","schema":{"id":"uint","user_id":"int","title":{"type":"string","full_text_search":true},"slug":{"type":"string","full_text_search":true,"filterable":true},"body":{"type":"string","full_text_search":true},"published":"bool","created_at":"int","embedding_input":{"type":"string","embed":"openai/text-embedding-3-small","filterable":false}}}`)
}
