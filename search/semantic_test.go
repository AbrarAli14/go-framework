package search_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
	"go.laravel.com/search"
)

type note struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title" search:"text"`
	Body      string    `json:"body" search:"text"`
	Category  string    `json:"category" search:"filterable"`
	Views     int64     `json:"views"`
	CreatedAt time.Time `json:"created_at" search:"sortable"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (note) TableName() string              { return "searchtest_notes" }
func (note) SearchEmbeddingDimensions() int { return 4 }

// titled is a note whose embedding is of its title alone.
type titled note

func (titled) TableName() string              { return "searchtest_notes" }
func (titled) SearchIndex() string            { return "titled_notes" }
func (titled) SearchEmbeddingDimensions() int { return 4 }
func (t titled) SearchEmbeddingInput() string { return "Title: " + t.Title }

// topics are the words that keywords counts, one topic for each of an
// embedding's first three dimensions.
var topics = [][]string{
	{"pasta", "carbonara", "spaghetti"},
	{"dessert", "cake", "chocolate", "sweet"},
	{"trip", "travel", "flight", "japan"},
}

// keywords is an embedder whose embedding of a text counts the text's words
// of each topic, with 1 in a fourth dimension, so similar topics have
// similar embeddings. It records the texts of each call.
type keywords struct {
	mu    sync.Mutex
	calls [][]string
}

func (k *keywords) Embed(_ context.Context, texts []string) ([]db.Vector, error) {
	k.mu.Lock()
	k.calls = append(k.calls, slices.Clone(texts))
	k.mu.Unlock()
	vectors := make([]db.Vector, len(texts))
	for i, text := range texts {
		v := db.Vector{0, 0, 0, 1}
		for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
			for topic, words := range topics {
				if slices.Contains(words, word) {
					v[topic]++
				}
			}
		}
		vectors[i] = v
	}

	return vectors, nil
}

// batches returns the number of texts of each call, and forgets the calls.
func (k *keywords) batches() []int {
	k.mu.Lock()
	defer k.mu.Unlock()
	sizes := make([]int, len(k.calls))
	for i, call := range k.calls {
		sizes[i] = len(call)
	}
	k.calls = nil

	return sizes
}

// eachVectorDatabase runs test on PostgreSQL with pgvector and on MariaDB,
// when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MARIADB_URL are set, with
// an empty notes table and an application on it whose embedder is embedder,
// configured by configure.
func eachVectorDatabase(t *testing.T, embedder search.Embedder, test func(t *testing.T, client *laraveltest.Client, conn *db.DB), configure ...func(cfg *config.Config)) {
	t.Helper()
	for _, u := range databases(t) {
		if u.name != "postgres" && u.name != "mariadb" {
			continue
		}
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, drivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			createTables(t, conn)
			createNotes(t, conn)
			cfg := laraveltest.Config()
			cfg.Database.URL = u.url
			for _, c := range configure {
				c(cfg)
			}
			client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{note{}, titled{}, post{}}, SearchEmbedder: embedder})
			test(t, client, conn)
		})
	}
}

func createNotes(t *testing.T, conn *db.DB) {
	t.Helper()
	schema := conn.Schema()
	if conn.Dialect() == db.Postgres {
		if err := schema.EnsureVectorExtension(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := schema.DropIfExists(t.Context(), "searchtest_notes"); err != nil {
		t.Fatal(err)
	}
	if err := schema.Create(t.Context(), "searchtest_notes", func(table *db.Blueprint) {
		table.ID()
		table.String("title")
		table.Text("body")
		table.String("category")
		table.BigInteger("views").Default(0)
		table.Vector("embedding", 4).Nullable()
		table.Timestamps()
	}); err != nil {
		t.Fatal(err)
	}
}

// seedNotes creates four notes: one about carbonara for dinner, a chocolate
// cake, spaghetti for dessert, and a trip to Japan.
func seedNotes(t *testing.T, ctx context.Context) []note {
	t.Helper()
	notes := []note{
		{Title: "How I make carbonara", Body: "Guanciale and eggs.", Category: "dinner"},
		{Title: "Chocolate cake", Body: "A sweet dessert.", Category: "dessert"},
		{Title: "Spaghetti for dessert", Body: "Pasta with chocolate.", Category: "dessert"},
		{Title: "Packing for Japan", Body: "A trip by flight.", Category: "travel"},
	}
	for i := range notes {
		if err := model.Create(ctx, &notes[i]); err != nil {
			t.Fatal(err)
		}
	}

	return notes
}

// embeddingOf returns the embedding column of the note with id.
func embeddingOf(t *testing.T, ctx context.Context, id int64) db.Vector {
	t.Helper()
	stored, err := db.Table("searchtest_notes").Where("id", "=", id).Value[db.Vector](ctx, "embedding")
	if err != nil {
		t.Fatal(err)
	}

	return stored
}

func TestSemanticSearchesRankNotesByMeaning(t *testing.T) {
	embedder := &keywords{}
	eachVectorDatabase(t, embedder, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		ctx := client.Context()
		notes := seedNotes(t, ctx)

		if got, want := embeddingOf(t, ctx, notes[2].ID), (db.Vector{2, 2, 0, 1}); !slices.Equal(got, want) {
			t.Errorf("the spaghetti note's embedding is %v, want %v", got, want)
		}
		if got := embedder.batches(); !slices.Equal(got, []int{1, 1, 1, 1}) {
			t.Errorf("the creates embedded batches of %v texts, want one text each", got)
		}

		// "pasta" embeds as [1 0 0 1]: the carbonara note's similarity is 1,
		// the spaghetti note's 0.71, the Japan note's 0.22, and the cake's 0.17.
		cases := []struct {
			name   string
			search *search.Builder[note]
			want   []string
		}{
			{"at least 0.4 similar, by default", search.Query[note]("pasta").Semantic(), []string{"How I make carbonara", "Spaghetti for dessert"}},
			{"at least 0.8 similar", search.Query[note]("pasta").Semantic().MinSimilarity(0.8), []string{"How I make carbonara"}},
			{"at least 0.2 similar", search.Query[note]("pasta").Semantic().MinSimilarity(0.2), []string{"How I make carbonara", "Spaghetti for dessert", "Packing for Japan"}},
			{"desserts only", search.Query[note]("pasta").Semantic().WhereEq("category", "dessert"), []string{"Spaghetti for dessert"}},
			{"limited", search.Query[note]("pasta").Semantic().Limit(1), []string{"How I make carbonara"}},
			// Text matches only the spaghetti note's body, and it's second
			// semantically, so it scores 1/61 + 1/62 ahead of carbonara's 1/61.
			{"hybrid", search.Query[note]("pasta").Hybrid(), []string{"Spaghetti for dessert", "How I make carbonara"}},
			// "dessert" matches spaghetti and cake in opposite text vs semantic
			// orders, so they tie unless weights break it; carbonara is 0.5 similar.
			{"hybrid tie, newest first", search.Query[note]("dessert").Hybrid(), []string{"Spaghetti for dessert", "Chocolate cake", "How I make carbonara"}},
			{"hybrid weighing meaning twice", search.Query[note]("dessert").Hybrid().Weights(1, 2), []string{"Chocolate cake", "Spaghetti for dessert", "How I make carbonara"}},
			{"hybrid weighing text twice", search.Query[note]("dessert").Hybrid().Weights(2, 1), []string{"Spaghetti for dessert", "Chocolate cake", "How I make carbonara"}},
			{"hybrid limited", search.Query[note]("pasta").Hybrid().Limit(1), []string{"Spaghetti for dessert"}},
		}
		for _, c := range cases {
			got, err := c.search.Get(ctx)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if !slices.Equal(titlesOf(got), c.want) {
				t.Errorf("%s: found %q, want %q", c.name, titlesOf(got), c.want)
			}
		}

		keys, err := search.Query[note]("pasta").Hybrid().Keys(ctx)
		if err != nil || !slices.Equal(keys, []any{notes[2].ID, notes[0].ID}) {
			t.Errorf("the hybrid search's keys are %v, %v, want [%d %d]", keys, err, notes[2].ID, notes[0].ID)
		}

		page, err := search.Query[note]("pasta").Semantic().Paginate(ctx, pagination.Page{Number: 2, Size: 1})
		if err != nil || page.Total() != 2 || !slices.Equal(titlesOf(page.Items()), []string{"Spaghetti for dessert"}) {
			t.Errorf("page 2 of the semantic search has %q of %d, %v, want the spaghetti note of 2", titlesOf(page.Items()), page.Total(), err)
		}
		hybrid, err := search.Query[note]("pasta").Hybrid().Paginate(ctx, pagination.Page{Number: 2, Size: 1})
		if err != nil || hybrid.Total() != 2 || !slices.Equal(titlesOf(hybrid.Items()), []string{"How I make carbonara"}) {
			t.Errorf("page 2 of the hybrid search has %q of %d, %v, want the carbonara note of 2", titlesOf(hybrid.Items()), hybrid.Total(), err)
		}
		simple, err := search.Query[note]("pasta").Hybrid().SimplePaginate(ctx, pagination.Page{Number: 1, Size: 1})
		if err != nil || !simple.HasMorePages() || !slices.Equal(titlesOf(simple.Items()), []string{"Spaghetti for dessert"}) {
			t.Errorf("page 1 of the hybrid search has %q, more %v, %v, want the spaghetti note and more", titlesOf(simple.Items()), simple.HasMorePages(), err)
		}
		// Pages past the last match are empty while still reporting total matches.
		for _, number := range []int{3, 11} {
			past, err := search.Query[note]("pasta").Hybrid().Paginate(ctx, pagination.Page{Number: number, Size: 100})
			if err != nil || past.Total() != 2 || len(past.Items()) != 0 {
				t.Errorf("page %d of 100 of the hybrid search has %q of %d, %v, want no notes of 2", number, titlesOf(past.Items()), past.Total(), err)
			}
		}
		pastSimple, err := search.Query[note]("pasta").Hybrid().SimplePaginate(ctx, pagination.Page{Number: 11, Size: 100})
		if err != nil || pastSimple.HasMorePages() || len(pastSimple.Items()) != 0 {
			t.Errorf("simple page 11 of 100 of the hybrid search has %q, more %v, %v, want no notes and no more", titlesOf(pastSimple.Items()), pastSimple.HasMorePages(), err)
		}
		if got := embedder.batches(); slices.ContainsFunc(got, func(n int) bool { return n != 1 }) {
			t.Errorf("the searches embedded batches of %v texts, want one text each", got)
		}
	})
}

func TestSyncingEmbedsNotes(t *testing.T) {
	embedder := &keywords{}
	eachVectorDatabase(t, embedder, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		ctx := client.Context()
		notes := seedNotes(t, ctx)
		embedder.batches()

		if err := model.Update(ctx, &notes[0], db.Values{"views": 10}); err != nil {
			t.Fatal(err)
		}
		if got := embedder.batches(); len(got) != 0 {
			t.Errorf("updating the views embedded %v texts, want none", got)
		}
		if err := model.Update(ctx, &notes[0], db.Values{"title": "Chocolate carbonara"}); err != nil {
			t.Fatal(err)
		}
		if got, want := embeddingOf(t, ctx, notes[0].ID), (db.Vector{1, 1, 0, 1}); !slices.Equal(got, want) {
			t.Errorf("after the title changed, the embedding is %v, want %v", got, want)
		}

		// Import embeds rows in batches of 100.
		many := make([]note, 150)
		for i := range many {
			many[i] = note{Title: "Travel diary", Body: "A trip.", Category: "travel"}
		}
		if err := model.CreateMany(search.Muted(ctx), many); err != nil {
			t.Fatal(err)
		}
		embedder.batches()
		client.Command("search:import note").AssertSuccessful().AssertErrorOutputContains("154 `search_test.note` rows embedded.")
		if got := embedder.batches(); !slices.Equal(got, []int{100, 54}) {
			t.Errorf("the import embedded batches of %v texts, want 100 and 54", got)
		}
		if got, want := embeddingOf(t, ctx, many[149].ID), (db.Vector{0, 0, 2, 1}); !slices.Equal(got, want) {
			t.Errorf("after the import, the last diary's embedding is %v, want %v", got, want)
		}

		// Clearing all text clears the stored embedding, both on update and fresh import.
		if err := model.Update(ctx, &notes[1], db.Values{"title": "", "body": ""}); err != nil {
			t.Fatal(err)
		}
		if got := embedder.batches(); len(got) != 0 {
			t.Errorf("updating a note to no text embedded %v texts, want none", got)
		}
		if got := embeddingOf(t, ctx, notes[1].ID); got != nil {
			t.Errorf("after the note lost its text, its embedding is %v, want NULL", got)
		}
		if _, err := db.Table("searchtest_notes").Where("id", "=", notes[1].ID).Update(ctx, db.Values{"embedding": db.Vector{1, 0, 0, 1}}); err != nil {
			t.Fatal(err)
		}
		client.Command("search:import note --fresh").AssertSuccessful()
		embedder.batches()
		if got := embeddingOf(t, ctx, notes[1].ID); got != nil {
			t.Errorf("after a fresh import, the note without text has the embedding %v, want NULL", got)
		}

		if err := search.Sync(ctx, model.Query[note]().WhereIn("id", []int64{notes[0].ID, notes[3].ID})); err != nil {
			t.Fatal(err)
		}
		if got := embedder.batches(); !slices.Equal(got, []int{2}) {
			t.Errorf("syncing two notes embedded batches of %v texts, want one of 2", got)
		}
		if err := search.Sync(ctx, titled(notes[3])); err != nil {
			t.Fatal(err)
		}
		embedder.mu.Lock()
		texts := embedder.calls
		embedder.mu.Unlock()
		if want := [][]string{{"Title: Packing for Japan"}}; len(texts) != 1 || !slices.Equal(texts[0], want[0]) {
			t.Errorf("syncing the titled note embedded %q, want %q", texts, want)
		}

		if err := model.Update(event.Muted(ctx), &notes[2], db.Values{"title": "Spaghetti"}); err != nil {
			t.Fatal(err)
		}
		if got, want := embeddingOf(t, ctx, notes[2].ID), (db.Vector{2, 2, 0, 1}); !slices.Equal(got, want) {
			t.Errorf("after a muted update, the embedding is %v, want the old %v", got, want)
		}
	})
}

func TestTheDiscardEngineEmbedsNothing(t *testing.T) {
	embedder := &keywords{}
	eachVectorDatabase(t, embedder, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		ctx := client.Context()
		notes := seedNotes(t, ctx)
		if err := model.Update(ctx, &notes[0], db.Values{"title": "Carbonara again"}); err != nil {
			t.Fatal(err)
		}
		if err := search.Sync(ctx, model.Query[note]()); err != nil {
			t.Fatal(err)
		}
		client.Command("search:import note").AssertSuccessful().AssertErrorOutputContains("The `discard` engine keeps no indexes, so there's nothing to do.")
		found, err := search.Query[note]("pasta").Semantic().Get(ctx)
		if err != nil || len(found) != 0 {
			t.Errorf("the semantic search found %q, %v, want nothing", titlesOf(found), err)
		}
		hybrid, err := search.Query[note]("pasta").Hybrid().Get(ctx)
		if err != nil || len(hybrid) != 0 {
			t.Errorf("the hybrid search found %q, %v, want nothing", titlesOf(hybrid), err)
		}

		if got := embedder.batches(); len(got) != 0 {
			t.Errorf("the embedder embedded batches of %v, want none", got)
		}
		if got := embeddingOf(t, ctx, notes[0].ID); got != nil {
			t.Errorf("the carbonara note's embedding is %v, want none", got)
		}
		client.AssertNothingReported()
	}, func(cfg *config.Config) { cfg.Search.Engine = "discard" })
}

func TestSemanticSearchesExplainMistakes(t *testing.T) {
	eachVectorDatabase(t, &keywords{}, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		ctx := client.Context()
		cases := []struct {
			name   string
			search *search.Builder[note]
			want   string
		}{
			{"order", search.Query[note]("pasta").Semantic().Latest("created_at"), "a semantic search of `search_test.note` ranks its matches by similarity, so it can't also order them by `created_at`; remove OrderBy, Latest, or Oldest, or search with text alone"},
			{"hybrid order", search.Query[note]("pasta").OrderBy("created_at").Hybrid(), "a hybrid search of `search_test.note` ranks its matches by similarity, so it can't also order them by `created_at`"},
			{"similarity", search.Query[note]("pasta").Semantic().MinSimilarity(1.5), "MinSimilarity takes a cosine similarity from 0 to 1, but the search of `search_test.note` passed 1.5"},
			{"similarity of a text search", search.Query[note]("pasta").MinSimilarity(0.5), "MinSimilarity sets the least similarity of a semantic or hybrid search, but the search of `search_test.note` is a text search"},
			{"weights of a semantic search", search.Query[note]("pasta").Semantic().Weights(1, 2), "the search of `search_test.note` is a semantic search; call Hybrid in place of Semantic, or remove Weights"},
			{"weights", search.Query[note]("pasta").Hybrid().Weights(0, 1), "Weights takes positive weights, but the search of `search_test.note` passed 0 and 1"},
		}
		for _, c := range cases {
			if _, err := c.search.Get(ctx); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: the search returned %v, want an error that says %q", c.name, err, c.want)
			}
		}
		for _, blank := range []*search.Builder[note]{search.Query[note](" ").Semantic(), search.Query[note]("").Hybrid()} {
			if _, err := blank.Get(ctx); err == nil || !strings.Contains(err.Error(), "so it needs terms; run a text search when the terms are empty") {
				t.Errorf("a semantic or hybrid search for blank terms returned %v, want an error that says it needs terms", err)
			}
		}
		if _, err := search.Query[post]("pasta").Semantic().Get(ctx); err == nil || !strings.Contains(err.Error(), "Laravel doesn't embed `search_test.post`; give it a SearchEmbeddingDimensions method") {
			t.Errorf("a semantic search of a model without an embedding returned %v, want an error that says to add one", err)
		}
	})
}

func TestSemanticSearchesNeedAnEmbedder(t *testing.T) {
	eachVectorDatabase(t, nil, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		ctx := client.Context()
		want := "needs embeddings, and the application has no embedder; set laravel.Options.SearchEmbedder to a search.Embedder that calls your embedding provider"
		if _, err := search.Query[note]("pasta").Semantic().Get(ctx); err == nil || !strings.Contains(err.Error(), "a semantic search of `search_test.note` "+want) {
			t.Errorf("a semantic search without an embedder returned %v, want an error that says to set one", err)
		}
		n := note{Title: "Carbonara", Body: "Eggs.", Category: "dinner"}
		if err := model.Create(search.Muted(ctx), &n); err != nil {
			t.Fatal(err)
		}
		if err := search.Sync(ctx, n); err == nil || !strings.Contains(err.Error(), "a sync of `search_test.note` "+want) {
			t.Errorf("syncing a note without an embedder returned %v, want an error that says to set one", err)
		}
	})
}

func TestSemanticSearchesNeedVectors(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		if conn.Dialect() == db.Postgres || conn.Dialect() == db.MariaDB {
			t.Skip("the database runs semantic searches")
		}
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{note{}}, SearchEmbedder: &keywords{}})
		want := "the `database` engine runs a semantic search of `search_test.note` on PostgreSQL with pgvector and on MariaDB 11.7 or later, but the database is " + map[db.Dialect]string{db.SQLite: "SQLite", db.MySQL: "MySQL"}[conn.Dialect()]
		if _, err := search.Query[note]("pasta").Semantic().Get(client.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a semantic search returned %v, want an error that says %q", err, want)
		}
	})
}
