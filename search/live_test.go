package search_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/httpclient"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/search"
	"go.laravel.com/search/meilisearch"
	"go.laravel.com/search/turbopuffer"
	"go.laravel.com/search/typesense"
)

// liveEngines are the engines that the live tests run against: Meilisearch
// and Typesense when LARAVEL_TEST_MEILISEARCH_URL and
// LARAVEL_TEST_TYPESENSE_URL are set, with their keys in
// LARAVEL_TEST_MEILISEARCH_KEY and LARAVEL_TEST_TYPESENSE_KEY, and
// Turbopuffer when LARAVEL_TEST_TURBOPUFFER_KEY is set and go test runs with
// -v, so the log names every namespace a run creates and deletes.
var liveEngines = []struct {
	name      string
	available func() bool
	configure func(cfg *config.Config)
	// engine returns the engine for cfg.
	engine func(cfg *config.Config) search.Engine
	// orders reports whether the engine sorts by an attribute.
	orders bool
}{
	{"meilisearch", func() bool { return os.Getenv("LARAVEL_TEST_MEILISEARCH_URL") != "" }, func(cfg *config.Config) {
		cfg.Search.Meilisearch = config.Meilisearch{Host: os.Getenv("LARAVEL_TEST_MEILISEARCH_URL"), Key: os.Getenv("LARAVEL_TEST_MEILISEARCH_KEY")}
	}, func(cfg *config.Config) search.Engine { return meilisearch.New(cfg.Search.Meilisearch) }, true},
	{"typesense", func() bool { return os.Getenv("LARAVEL_TEST_TYPESENSE_URL") != "" }, func(cfg *config.Config) {
		host, port, _ := strings.Cut(strings.TrimPrefix(os.Getenv("LARAVEL_TEST_TYPESENSE_URL"), "http://"), ":")
		n, _ := strconv.Atoi(port)
		cfg.Search.Typesense = config.Typesense{Host: host, Port: n, Protocol: "http", APIKey: os.Getenv("LARAVEL_TEST_TYPESENSE_KEY")}
	}, func(cfg *config.Config) search.Engine { return typesense.New(cfg.Search.Typesense) }, true},
	{"turbopuffer", func() bool { return os.Getenv("LARAVEL_TEST_TURBOPUFFER_KEY") != "" && testing.Verbose() }, func(cfg *config.Config) {
		cfg.Search.Turbopuffer = config.Turbopuffer{APIKey: os.Getenv("LARAVEL_TEST_TURBOPUFFER_KEY"), Region: "gcp-us-central1"}
	}, func(cfg *config.Config) search.Engine { return turbopuffer.New(cfg.Search.Turbopuffer) }, false},
}

func randomPrefix() string {
	random := make([]byte, 4)
	_, _ = rand.Read(random)

	return "omega_go_test_" + hex.EncodeToString(random) + "_"
}

// TestEnginesAnswerSearchesForReal syncs posts to each live engine and
// checks the exact results of its searches. Each run uses an index of its
// own, with a random prefix, and deletes only that index when it ends.
func TestEnginesAnswerSearchesForReal(t *testing.T) {
	for _, engine := range liveEngines {
		t.Run(engine.name, func(t *testing.T) {
			if !engine.available() {
				t.Skip("the engine's URL or key isn't set, or Turbopuffer runs without -v")
			}
			prefix := randomPrefix()

			cfg := sqliteConfig(t, createTables)
			cfg.Search.Engine, cfg.Search.Prefix = engine.name, prefix
			engine.configure(cfg)
			client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{post{}}})
			ctx := client.Context()

			cleanUp(t, ctx, engine.name, engine.engine(cfg), prefix+"searchtest_posts")
			client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `" + prefix + "searchtest_posts` synced.")
			client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `" + prefix + "searchtest_posts` synced.")
			_, _, posts := seed(t, ctx)

			published := search.Query[post]("carbonara").WhereEq("published", true)
			eventually(t, ctx, "the published posts about carbonara", published, []string{"Carbonara at home", "Weeknight dinners"})
			eventually(t, ctx, "Abigail's posts about carbonara", search.Query[post]("carbonara").WhereIn("user_id", []int64{posts[2].UserID}), []string{"Draft about carbonara", "Weeknight dinners"})
			eventually(t, ctx, "the posts about carbonara but post 2", search.Query[post]("carbonara").WhereNotIn("id", []int64{posts[1].ID}), []string{"Draft about carbonara", "Weeknight dinners"})
			eventually(t, ctx, "the post whose slug is carbonara", search.Query[post]("carbonara").WhereEq("slug", "carbonara"), []string{"Carbonara at home"})
			eventually(t, ctx, "the posts about eggs", search.Query[post]("eggs"), []string{"Carbonara at home"})
			// Every engine matches the last word as a prefix.
			eventually(t, ctx, "the posts with a word starting with guanc", search.Query[post]("guanc"), []string{"Carbonara at home"})
			eventually(t, ctx, "the posts about a first po", search.Query[post]("first po"), []string{"Hello World"})
			if engine.orders {
				eventually(t, ctx, "the posts about carbonara, newest first", search.Query[post]("carbonara").OrderByDesc("created_at"), []string{"Draft about carbonara", "Weeknight dinners", "Carbonara at home"})
			}

			// An empty search lists every post passing the filters in the
			// requested order, including on Turbopuffer when terms are empty.
			eventually(t, ctx, "the published posts, newest first", search.Query[post]("").WhereEq("published", true).OrderByDesc("created_at"), []string{"Weeknight dinners", "Carbonara at home", "Hello World"})
			everything, err := search.Query[post]("").Paginate(ctx, pagination.Page{Number: 1, Size: 10})
			if err != nil || everything.Total() != 4 || len(everything.Items()) != 4 {
				t.Errorf("an empty search found %d of %d posts, %v, want all 4", len(everything.Items()), everything.Total(), err)
			} else {
				t.Logf("%s: an empty search without an order lists %q", engine.name, titlesOf(everything.Items()))
			}

			page, err := search.Query[post]("carbonara").Paginate(ctx, pagination.Page{Number: 2, Size: 2})
			if err != nil {
				t.Fatal(err)
			}
			if page.Total() != 3 || len(page.Items()) != 1 {
				t.Errorf("page 2 has %d of %d posts, want the last of the 3 that mention carbonara", len(page.Items()), page.Total())
			}

			if err := model.Update(ctx, &posts[1], db.Values{"title": "Pasta at home"}); err != nil {
				t.Fatal(err)
			}
			if err := model.Delete(ctx, &posts[2]); err != nil {
				t.Fatal(err)
			}
			// Post 2's slug still starts with carbonara, and post 3 is deleted.
			eventually(t, ctx, "the published posts about carbonara after the edits", published, []string{"Pasta at home"})
			eventually(t, ctx, "the posts about pasta", search.Query[post]("pasta"), []string{"Pasta at home"})

			client.Command("search:flush post").AssertSuccessful()
			eventually(t, ctx, "the posts about hello after the flush", search.Query[post]("hello"), []string{})
			client.Command("search:import post").AssertSuccessful().AssertErrorOutputContains("3 `search_test.post` rows imported into index `" + prefix + "searchtest_posts`.")
			eventually(t, ctx, "the posts about hello after the import", search.Query[post]("hello"), []string{"Hello World"})

			// Tied posts break ties newest key first in both directions.
			if engine.orders {
				for _, title := range []string{"Zebra one", "Zebra two", "Zebra three"} {
					if err := model.Create(ctx, &post{UserID: posts[0].UserID, Title: title, Slug: "zebra", Body: "Stripes.", CreatedAt: posts[0].CreatedAt}); err != nil {
						t.Fatal(err)
					}
				}
				newest := []string{"Zebra three", "Zebra two", "Zebra one"}
				eventually(t, ctx, "the zebra posts in created order", search.Query[post]("zebra").OrderBy("created_at"), newest)
				eventually(t, ctx, "the zebra posts newest created first", search.Query[post]("zebra").OrderByDesc("created_at"), newest)
			}
		})
	}
}

// cleanUp deletes the one index called name, which the test creates, when
// the test ends, even when it fails, with a context that outlives the
// test's. It logs the name, and checks that a Turbopuffer namespace is gone.
func cleanUp(t *testing.T, ctx context.Context, name string, engine search.Engine, index string) {
	t.Helper()
	kind := map[bool]string{false: "index", true: "namespace"}[name == "turbopuffer"]
	t.Logf("%s: this run creates the %s %s", name, kind, index)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		if _, err := engine.DeleteIndex(ctx, index); err != nil {
			t.Errorf("%s: couldn't delete the %s %s: %v", name, kind, index, err)
			return
		}
		if name != "turbopuffer" {
			return
		}
		res, err := httpclient.BaseURL("https://gcp-us-central1.turbopuffer.com").Token(os.Getenv("LARAVEL_TEST_TURBOPUFFER_KEY")).Get(ctx, "/v1/namespaces/"+index+"/metadata")
		if err != nil || res.Status != 404 {
			t.Errorf("after deleting the namespace %s, its metadata answered %v, %v, want a 404", index, res, err)
			return
		}
		t.Logf("turbopuffer: deleted the namespace %s, whose metadata now answers 404", index)
	})
}

// TestEnginesAnswerSemanticSearchesForReal syncs notes with the keywords
// embedder's embeddings to each live engine, from a PostgreSQL table with
// pgvector, and checks the exact results of semantic and hybrid searches.
func TestEnginesAnswerSemanticSearchesForReal(t *testing.T) {
	databaseURL := os.Getenv("LARAVEL_TEST_POSTGRES_URL")
	for _, engine := range liveEngines {
		t.Run(engine.name, func(t *testing.T) {
			if !engine.available() || databaseURL == "" {
				t.Skip("the engine's URL or key, or LARAVEL_TEST_POSTGRES_URL, isn't set, or Turbopuffer runs without -v")
			}
			prefix := randomPrefix()

			conn, err := db.Open(db.Config{URL: databaseURL}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			createTables(t, conn)
			createNotes(t, conn)
			cfg := laraveltest.Config()
			cfg.Database.URL = databaseURL
			cfg.Search.Engine, cfg.Search.Prefix = engine.name, prefix
			engine.configure(cfg)
			client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{note{}}, SearchEmbedder: &keywords{}})
			ctx := client.Context()
			cleanUp(t, ctx, engine.name, engine.engine(cfg), prefix+"searchtest_notes")
			client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `" + prefix + "searchtest_notes` synced.")
			seedNotes(t, ctx)

			// "pasta" embeds as [1 0 0 1]: the carbonara note's similarity is 1,
			// spaghetti 0.71, Japan 0.22, and cake 0.17. Without MinSimilarity,
			// indexed engines return every note, most similar first.
			all := []string{"How I make carbonara", "Spaghetti for dessert", "Packing for Japan", "Chocolate cake"}
			eventually(t, ctx, "the notes similar to pasta", search.Query[note]("pasta").Semantic(), all)
			// MinSimilarity(0.8) maps to distance_threshold 0.2 on Typesense,
			// rankingScoreThreshold 0.8 on Meilisearch (where semantic score is
			// (1 + similarity) / 2), and an error on Turbopuffer.
			if engine.name == "turbopuffer" {
				if _, err := search.Query[note]("pasta").Semantic().MinSimilarity(0.8).Get(ctx); err == nil || !strings.Contains(err.Error(), "Turbopuffer has no similarity cutoff") {
					t.Errorf("MinSimilarity on Turbopuffer returned %v, want its error", err)
				}
			} else {
				similar := map[string][]string{"typesense": all[:1], "meilisearch": all[:2]}[engine.name]
				eventually(t, ctx, "the notes with MinSimilarity(0.8) to pasta", search.Query[note]("pasta").Semantic().MinSimilarity(0.8), similar)
			}
			eventually(t, ctx, "the desserts similar to pasta", search.Query[note]("pasta").Semantic().WhereEq("category", "dessert"), []string{"Spaghetti for dessert", "Chocolate cake"})
			// Rank fusion places spaghetti first (text match + 2nd semantically),
			// whereas Meilisearch combines scores so carbonara's similarity of 1 leads.
			fused := []string{"Spaghetti for dessert", "How I make carbonara", "Packing for Japan", "Chocolate cake"}
			if engine.name == "meilisearch" {
				fused = all
			}
			eventually(t, ctx, "the hybrid search for pasta", search.Query[note]("pasta").Hybrid(), fused)
			page, err := search.Query[note]("pasta").Semantic().Paginate(ctx, pagination.Page{Number: 2, Size: 1})
			if err != nil || page.Total() != 4 || len(page.Items()) != 1 || page.Items()[0].Title != "Spaghetti for dessert" {
				t.Errorf("page 2 of the semantic search is %v of %d, %v, want the spaghetti note of 4", page, page.Total(), err)
			}
		})
	}
}

// TestEnginesEmbedNativelyForReal searches posts by meaning with the
// engines' own embedding models: Typesense's built-in ts/all-MiniLM-L12-v2
// and a Hugging Face embedder in Meilisearch, which run in Docker, and
// Turbopuffer's nvidia/nemotron-3-embed-8b, which bills about $0.01 for each
// million tokens, far less than a cent for the four short posts.
func TestEnginesEmbedNativelyForReal(t *testing.T) {
	for _, engine := range liveEngines {
		t.Run(engine.name, func(t *testing.T) {
			if !engine.available() {
				t.Skip("the engine's URL or key isn't set, or Turbopuffer runs without -v")
			}
			prefix := randomPrefix()

			cfg := sqliteConfig(t, createTables)
			cfg.Search.Engine, cfg.Search.Prefix = engine.name, prefix
			engine.configure(cfg)
			cfg.Search.Meilisearch.Embedder = config.HuggingFaceEmbedder{Model: "BAAI/bge-small-en-v1.5"}
			cfg.Search.Typesense.EmbeddingModel = "ts/all-MiniLM-L12-v2"
			cfg.Search.Turbopuffer.EmbeddingModel = "nvidia/nemotron-3-embed-8b"
			client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{post{}}})
			ctx := client.Context()
			cleanUp(t, ctx, engine.name, engine.engine(cfg), prefix+"searchtest_posts")
			// On Meilisearch, a second search:index sends settings without the unchanged embedder.
			client.Command("search:index").AssertSuccessful()
			client.Command("search:index").AssertSuccessful().AssertErrorOutputContains("Index `" + prefix + "searchtest_posts` synced.")
			seed(t, ctx)

			deadline := time.Now().Add(60 * time.Second)
			for {
				semantic := search.Query[post]("pasta recipes").Semantic()
				if engine.name != "turbopuffer" {
					semantic = semantic.MinSimilarity(0)
				}
				found, err := semantic.Get(ctx)
				titles := titlesOf(found)
				exact := engine.name != "meilisearch" || slices.Equal(titles, []string{"Weeknight dinners", "Carbonara at home", "Hello World", "Draft about carbonara"})
				if err == nil && len(titles) == 4 && slices.Contains(titles[:2], "Carbonara at home") && slices.Contains(titles[:2], "Weeknight dinners") && exact {
					t.Logf("%s: the semantic search for pasta recipes found %q", engine.name, titles)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the semantic search for pasta recipes found %q, %v, want the two posts about cooking carbonara first", titles, err)
				}
				time.Sleep(time.Second)
			}
			hybrid, err := search.Query[post]("carbonara").Hybrid().Get(ctx)
			titles := titlesOf(hybrid)
			t.Logf("%s: the hybrid search for carbonara found %q, %v", engine.name, titles, err)
			if err != nil || len(titles) != 4 || titles[0] != "Carbonara at home" {
				t.Errorf("the hybrid search for carbonara found %q, %v, want every post, Carbonara at home first", titles, err)
			}
		})
	}
}

// eventually fails t unless the titles that s finds become want, in order,
// within 30 seconds, as an engine that indexes in the background catches up.
func eventually[T any](t *testing.T, ctx context.Context, what string, s *search.Builder[T], want []string) {
	t.Helper()
	eventuallyMatching(t, ctx, what, s, want, titlesOf[T])
}

// eventuallySorted waits until the search finds want, in any order.
func eventuallySorted[T any](t *testing.T, ctx context.Context, what string, s *search.Builder[T], want []string) {
	t.Helper()
	eventuallyMatching(t, ctx, what, s, want, sortedTitles[T])
}

func eventuallyMatching[T any](t *testing.T, ctx context.Context, what string, s *search.Builder[T], want []string, extract func([]T) []string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		found, err := s.Get(ctx)
		got := extract(found)
		if err == nil && slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s found %q with %v, want %q", what, got, err, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
