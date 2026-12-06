// Package search searches models by the text of their fields.
//
// Tag the fields that a search matches, filters, or sorts with search struct
// tags, and list the model in laravel.Options.Searchable:
//
//	type Post struct {
//		ID        int64     `json:"id"`
//		UserID    int64     `json:"user_id" search:"filterable"`
//		Title     string    `json:"title" search:"text,weight=3"`
//		Body      string    `json:"body" search:"fulltext"`
//		Published bool      `json:"published" search:"filterable"`
//		CreatedAt time.Time `json:"created_at" search:"filterable,sortable"`
//		UpdatedAt time.Time `json:"updated_at"`
//	}
//
// Then search with [Query], which takes the same filters and orders as a
// model query:
//
//	posts, err := search.Query[models.Post](r.Query("q")).WhereEq("published", true).Paginate(r, r.Page(15))
//
// The tags are text (matched anywhere in the field), prefix (matched from the
// field's start), and fulltext (matched by words, through the database's
// full-text index), which say how a search matches a string field; weight=N,
// which ranks a text field's matches above lighter fields' on engines that
// rank; filterable, for fields a search filters by; and sortable, for fields
// it sorts by. Tags combine, as in search:"filterable,sortable". The model's
// key is always in the index, and searches may filter and sort by it without
// a tag.
//
// A model may also define these methods:
//
//   - SearchEmbeddingDimensions() int makes Laravel embed the model's text
//     with the [Embedder] in laravel.Options.SearchEmbedder each time it
//     syncs the model, into embeddings of that many dimensions, which
//     [Builder.Semantic] and [Builder.Hybrid] compare. The database engine
//     stores them in the table's embedding column, which the model doesn't
//     map, and the other engines in the documents.
//   - SearchIndex() string names the index, which is otherwise the model's
//     table, after SEARCH_PREFIX.
//   - SearchIndexed(q *model.Builder[Post]) *model.Builder[Post] filters the
//     rows the index holds, such as only published posts. Searches return only
//     these rows, and syncs read rows through it, with its eager loads.
//   - SearchDocument(ctx context.Context) (PostDocument, error) returns the
//     document the index holds for the model, a struct whose search tags
//     declare the index's fields in place of the model's, such as an author's
//     name from a relationship.
//   - SearchEmbeddingInput() string returns the text to embed, which is
//     otherwise the text fields joined with blank lines.
//   - SearchNeedsReindex(e model.Updated[Post]) bool reports whether an update
//     changes what the index holds. Without it, an update syncs the model when
//     it changes a tagged field, or always when the model has SearchIndexed,
//     SearchDocument, or SearchEmbeddingInput.
//
// SEARCH_ENGINE selects the engine. The database engine, the default,
// searches each model's table directly. The meilisearch, typesense, and
// turbopuffer engines keep an index on their service, which Laravel syncs
// after each model.Create, model.Update, model.Save, and model.Delete
// commits, as [Sync] describes, and the discard engine keeps nothing. An
// application registers other engines in laravel.Options.SearchEngines, each
// an [Engine].
package search

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/hooks"
	"go.laravel.com/internal/scope"
	"go.laravel.com/model"
)

// chunkSize is how many keys a bulk sync reads, sends, and queues at once.
const chunkSize = 500

// Config configures a [Searcher] created by [New]. The laravel package builds
// it from the application's configuration and options.
type Config struct {
	// Models lists a zero value of each searchable model type, such as
	// models.Post{}.
	Models []any
	// Engine names the engine that answers searches: database, the default,
	// or one of Engines.
	Engine string
	// Engines are the engines that Engine may name, by name.
	Engines map[string]Engine
	// Prefix is prepended to every index name.
	Prefix string
	// Queue syncs indexes with queued jobs instead of during the write.
	Queue bool
	// DebounceFor and MaxWait debounce the queued sync of each row, as
	// [queue.Options] describes.
	DebounceFor, MaxWait time.Duration
	// Embedder embeds the text of models that Laravel embeds, and the
	// terms of semantic and hybrid searches, or is nil.
	Embedder Embedder
}

// Searcher holds an application's searchable models and syncs their
// indexes. laravel.New builds one from laravel.Options.Searchable.
type Searcher struct {
	cfg     Config
	indexes []*index
	byType  map[reflect.Type]*index
	// engine is the engine SEARCH_ENGINE names, which keeps the indexes,
	// or nil for the database engine, which searches each model's table.
	engine Engine
}

// An index is a searchable model: its tags' declaration, and the optional
// methods it defines.
type index struct {
	Index
	table string
	// indexed adds the model's SearchIndexed clauses to a query of its
	// rows, or is nil.
	indexed      func(q *db.Query) *db.Query
	needsReindex bool
	// doc is the type that the model's SearchDocument method returns, or
	// nil when the model has none and documents hold its own fields.
	doc            reflect.Type
	columns        map[string]bool
	embeddingInput bool
}

// embeds reports whether Laravel embeds the model, which it does when the
// model defines SearchEmbeddingDimensions.
func (ix *index) embeds() bool {
	return ix.Dimensions > 0
}

// name is the model's name, such as models.Post, which sync jobs carry.
func (ix *index) name() string {
	return ix.Model.String()
}

// tagged returns the struct whose search tags declare the index's fields:
// the model's document struct, or the model.
func (ix *index) tagged() reflect.Type {
	return cmp.Or(ix.doc, ix.Model)
}

// New returns a [Searcher] for cfg's models. It returns an error naming each
// model type that has no search tags, a tag it doesn't know, or an optional
// method with the wrong signature, and when cfg.Engine names no engine.
func New(cfg Config) (*Searcher, error) {
	s := &Searcher{cfg: cfg, byType: map[reflect.Type]*index{}}
	var errs []error
	if name := cfg.Engine; name != "" && name != "database" {
		if s.engine = cfg.Engines[name]; s.engine == nil {
			names := slices.Sorted(maps.Keys(cfg.Engines))
			errs = append(errs, fmt.Errorf("search: SEARCH_ENGINE is set to %q, which isn't a search engine: use database, %s, or an engine in laravel.Options.SearchEngines", name, strings.Join(names, ", ")))
		}
	}
	names := map[string]reflect.Type{}
	for _, m := range cfg.Models {
		ix, err := s.declare(m)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, ok := s.byType[ix.Model]; ok {
			errs = append(errs, fmt.Errorf("search: laravel.Options.Searchable lists %s twice: list it once", ix.Model))
			continue
		}
		if other, ok := names[ix.Name]; ok {
			errs = append(errs, fmt.Errorf("search: %s and %s both use the index %s: give one a SearchIndex method that names another index", other, ix.Model, ix.Name))
			continue
		}
		names[ix.Name] = ix.Model
		s.indexes = append(s.indexes, ix)
		s.byType[ix.Model] = ix
	}

	return s, errors.Join(errs...)
}

// declare reads the searchable model m's tags and optional methods.
func (s *Searcher) declare(m any) (*index, error) {
	t := reflect.TypeOf(m)
	if t == nil || t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("search: laravel.Options.Searchable lists %v, which isn't a model: list a zero value of each model type, such as models.Post{}", t)
	}
	name := ""
	if named, ok := reflect.New(t).Interface().(interface{ SearchIndex() string }); ok {
		name = named.SearchIndex()
	}
	ptr := reflect.PointerTo(t)
	var doc reflect.Type
	if method, ok := ptr.MethodByName("SearchDocument"); ok {
		if doc = documentOf(method.Type); doc == nil {
			return nil, fmt.Errorf("search: %s's SearchDocument has the wrong signature: it's func (%s) SearchDocument(ctx context.Context) (%[2]sDocument, error), returning a struct with search tags", t, t.Name())
		}
	}
	declared, err := declare(t, doc, name, s.cfg.Prefix)
	if err != nil {
		return nil, err
	}

	ix := &index{Index: *declared, table: tableOf(t), doc: doc, columns: map[string]bool{}}
	for _, f := range db.Fields(t) {
		ix.columns[f.Column] = true
	}
	if _, ok := ptr.MethodByName("SearchIndexed"); ok {
		if ix.indexed, err = hooks.ModelScope(t, "SearchIndexed"); err != nil {
			return nil, fmt.Errorf("search: %s's SearchIndexed has the wrong signature: it's func (%s) SearchIndexed(q *model.Builder[%[2]s]) *model.Builder[%[2]s]", t, t.Name())
		}
	}
	if method, ok := ptr.MethodByName("SearchEmbeddingDimensions"); ok {
		if method.Type.NumIn() != 1 || method.Type.NumOut() != 1 || method.Type.Out(0).Kind() != reflect.Int {
			return nil, fmt.Errorf("search: %s's SearchEmbeddingDimensions has the wrong signature: it's func (%s) SearchEmbeddingDimensions() int", t, t.Name())
		}
		if ix.Dimensions = int(reflect.New(t).MethodByName("SearchEmbeddingDimensions").Call(nil)[0].Int()); ix.Dimensions < 1 {
			return nil, fmt.Errorf("search: %s's SearchEmbeddingDimensions returns %d, but an embedding has at least 1 dimension; return your embedding model's dimensions, such as 1536", t, ix.Dimensions)
		}
		if _, tagged := ix.Field(EmbeddingColumn); tagged {
			return nil, fmt.Errorf("search: %s embeds its rows into `%s`, so its tagged `%[2]s` field would be replaced; rename the field's column", ix.tagged(), EmbeddingColumn)
		}
	}
	if method, ok := ptr.MethodByName("SearchEmbeddingInput"); ok {
		if method.Type.NumIn() != 1 || method.Type.NumOut() != 1 || method.Type.Out(0).Kind() != reflect.String {
			return nil, fmt.Errorf("search: %s's SearchEmbeddingInput has the wrong signature: it's func (%s) SearchEmbeddingInput() string", t, t.Name())
		}
		if !ix.embeds() {
			return nil, fmt.Errorf("search: %s has a SearchEmbeddingInput method, but Laravel doesn't embed it; give it a SearchEmbeddingDimensions method that returns your embedding model's dimensions, such as func (%s) SearchEmbeddingDimensions() int { return 1536 }", t, t.Name())
		}
		ix.embeddingInput = true
	}
	if method, ok := ptr.MethodByName("SearchNeedsReindex"); ok {
		if !takesUpdated(method.Type, t) {
			return nil, fmt.Errorf("search: %s's SearchNeedsReindex has the wrong signature: it's func (%s) SearchNeedsReindex(e model.Updated[%[2]s]) bool", t, t.Name())
		}
		ix.needsReindex = true
	}

	return ix, nil
}

// documentOf returns the struct type that the method type mt, with its
// receiver, returns with an error when it takes a context.Context, or nil.
func documentOf(mt reflect.Type) reflect.Type {
	if mt.NumIn() != 2 || mt.In(1) != reflect.TypeFor[context.Context]() || mt.NumOut() != 2 || mt.Out(1) != reflect.TypeFor[error]() || mt.Out(0).Kind() != reflect.Struct {
		return nil
	}

	return mt.Out(0)
}

// modelPackage is the path of package model, whose Created, Updated, and
// Deleted events syncing listens to.
var modelPackage = reflect.TypeFor[model.Change]().PkgPath()

// takesUpdated reports whether the method type mt, with its receiver,
// takes a model.Updated[T] for the model type t and returns a bool.
func takesUpdated(mt, t reflect.Type) bool {
	if mt.NumIn() != 2 || mt.NumOut() != 1 || mt.Out(0).Kind() != reflect.Bool {
		return false
	}
	e := mt.In(1)
	m, hasModel := e.FieldByName("Model")
	changes, hasChanges := e.FieldByName("Changes")

	return e.Kind() == reflect.Struct && e.PkgPath() == modelPackage && hasModel && m.Type == t && hasChanges && changes.Type == reflect.TypeFor[[]model.Change]()
}

// from returns the application's searcher, naming function in the panic.
func from(ctx context.Context, function string) *Searcher {
	for _, s := range scope.Get[interface{ Services() []any }](ctx, function).Services() {
		if searcher, ok := s.(*Searcher); ok {
			return searcher
		}
	}
	panic(function + " needs an application with search, but the application has none: build it with laravel.New")
}

// indexless returns the name of the engine when it keeps no indexes, which
// is database or discard, or else "".
func (s *Searcher) indexless() string {
	switch s.engine.(type) {
	case nil:
		return "database"
	case Discard:
		return "discard"
	}

	return ""
}

// index returns the index of the model type t.
func (s *Searcher) index(t reflect.Type) (*index, error) {
	if ix, ok := s.byType[t]; ok {
		return ix, nil
	}

	return nil, fmt.Errorf("search: %s isn't searchable: list %[1]s{} in laravel.Options.Searchable", t)
}

// lookup returns the index of the model named name, such as models.Post or
// Post.
func (s *Searcher) lookup(name string) (*index, error) {
	for _, ix := range s.indexes {
		if ix.name() == name || ix.Model.Name() == name {
			return ix, nil
		}
	}
	if len(s.indexes) == 0 {
		return nil, fmt.Errorf("search: no searchable model is called `%s`, and no model is listed in `laravel.Options.Searchable`", name)
	}
	names := make([]string, len(s.indexes))
	for i, ix := range s.indexes {
		names[i] = "`" + ix.name() + "`"
	}

	return nil, fmt.Errorf("search: no searchable model is called `%s`; the searchable models are %s", name, strings.Join(names, ", "))
}

// Result is what [Searcher.Import], [Searcher.Flush],
// [Searcher.SyncIndexes], or [Searcher.DeleteIndex] did to an index.
type Result struct {
	// Model is the model's name, such as models.Post, or empty when
	// DeleteIndex deletes an index no searchable model has.
	Model string
	// Index is the model's index.
	Index string
	// Rows is how many rows Import read from the database.
	Rows int
	// Queued reports whether Import queued the rows' sync instead of
	// sending them to the engine.
	Queued bool
	// Skipped reports whether the engine keeps no index to change, which is
	// true of the database engine, and of the discard engine.
	Skipped bool
	// Missing reports whether DeleteIndex found no index to delete.
	Missing bool
	// Engine names the engine when it keeps no indexes, database or
	// discard, or else is empty.
	Engine string
}

// Import sends every row of the model named model, such as models.Post or
// Post, that the model's SearchIndexed returns to its index, 500 rows at a
// time. With fresh, it removes every document from the index first. With
// SEARCH_QUEUE, Import queues a job for each 500 rows instead. It does
// nothing on the discard engine, which keeps nothing. For a model that
// Laravel embeds, Import embeds every row, and on the database engine, that's
// all it does.
func (s *Searcher) Import(ctx context.Context, model string, fresh bool) (Result, error) {
	ix, err := s.lookup(model)
	if err != nil {
		return Result{}, err
	}
	imported := Result{Model: ix.name(), Index: ix.Name, Queued: s.cfg.Queue, Engine: s.indexless()}
	if !s.syncs(ix) {
		imported.Skipped = true
		return imported, nil
	}
	if fresh && s.engine != nil {
		if err := s.engine.Flush(ctx, &ix.Index); err != nil {
			return imported, err
		}
	}

	rows := db.Table(ix.table)
	if ix.indexed != nil {
		rows = ix.indexed(rows)
	}
	err = ix.eachChunk(ctx, rows.Reselect(ix.keyColumn()), func(keys []any) error {
		imported.Rows += len(keys)
		return s.syncMany(ctx, ix, keys)
	})

	return imported, err
}

// Flush removes every document from the index of the model named model, such
// as models.Post or Post. It does nothing on the database and discard
// engines, which keep no indexes.
func (s *Searcher) Flush(ctx context.Context, model string) (Result, error) {
	ix, err := s.lookup(model)
	if err != nil {
		return Result{}, err
	}
	flushed := Result{Model: ix.name(), Index: ix.Name, Engine: s.indexless()}
	if flushed.Engine != "" {
		flushed.Skipped = true
		return flushed, nil
	}

	return flushed, s.engine.Flush(ctx, &ix.Index)
}

// SyncIndexes creates the index of each searchable model when it's missing,
// and sends the settings its tags derive, in the order
// laravel.Options.Searchable lists the models. When models names any, such
// as Post or models.Post, it syncs only their indexes. It does nothing on
// the database and discard engines, which keep no indexes.
func (s *Searcher) SyncIndexes(ctx context.Context, models ...string) ([]Result, error) {
	indexes := s.indexes
	if len(models) > 0 {
		indexes = nil
		for _, name := range models {
			ix, err := s.lookup(name)
			if err != nil {
				return nil, err
			}
			indexes = append(indexes, ix)
		}
	}
	indexless := s.indexless()
	results := make([]Result, 0, len(indexes))
	for _, ix := range indexes {
		result := Result{Model: ix.name(), Index: ix.Name, Engine: indexless, Skipped: indexless != ""}
		if !result.Skipped {
			if err := s.engine.SyncIndex(ctx, &ix.Index); err != nil {
				return results, fmt.Errorf("search: index %s of %s: %w", ix.Name, ix.Model, err)
			}
		}
		results = append(results, result)
	}

	return results, nil
}

// DeleteIndex deletes one index: the index of the searchable model called
// name, such as Post or models.Post, or else the index called name, such as
// posts, with SEARCH_PREFIX in front unless name starts with it. A missing
// index isn't an error, so a deploy script that deletes an old index may run
// again. It does nothing on the database and discard engines, which keep no
// indexes.
func (s *Searcher) DeleteIndex(ctx context.Context, name string) (Result, error) {
	deleted := Result{Index: name, Engine: s.indexless()}
	if ix, err := s.lookup(name); err == nil {
		deleted.Model, deleted.Index = ix.name(), ix.Name
	} else if !strings.HasPrefix(name, s.cfg.Prefix) {
		deleted.Index = s.cfg.Prefix + name
	}
	if deleted.Engine != "" {
		deleted.Skipped = true
		return deleted, nil
	}

	existed, err := s.engine.DeleteIndex(ctx, deleted.Index)
	deleted.Missing = !existed

	return deleted, err
}

// Discard is an [Engine] that keeps no documents and finds nothing, which
// SEARCH_ENGINE=discard selects, such as for an environment that should
// write to no search service, or tests that don't search. Laravel embeds
// nothing on it: syncs skip the rows, and a semantic or hybrid search finds
// nothing without embedding its terms or needing an embedder.
type Discard struct{}

// Upsert discards documents.
func (Discard) Upsert(context.Context, *Index, []Document) error { return nil }

// Delete does nothing.
func (Discard) Delete(context.Context, *Index, []any) error { return nil }

// Search finds nothing.
func (Discard) Search(context.Context, *Index, Request) (Hits, error) {
	return Hits{Keys: []string{}}, nil
}

// Flush does nothing.
func (Discard) Flush(context.Context, *Index) error { return nil }

// SyncIndex does nothing, and creates no index.
func (Discard) SyncIndex(context.Context, *Index) error { return nil }

// DeleteIndex does nothing, and reports that no index existed.
func (Discard) DeleteIndex(context.Context, string) (bool, error) { return false, nil }

// mutedKey is the context key of [Muted].
type mutedKey struct{}

// Muted returns a copy of ctx whose model writes don't sync any index, such
// as in a seeder that imports the rows afterward:
//
//	err := model.CreateMany(search.Muted(ctx), posts)
//
// Other listeners still receive the writes' events. To skip every listener,
// use event.Muted, which also skips syncing. [Sync] syncs a muted context's
// rows.
func Muted(ctx context.Context) context.Context {
	return context.WithValue(ctx, mutedKey{}, true)
}
