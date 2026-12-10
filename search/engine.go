package search

import (
	"context"
	"encoding"
	"reflect"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/numeric"
)

// Engine stores the documents of searchable models and answers searches with
// their keys. It never sees a model or a query: Laravel turns each search into
// a [Request] and loads the models of the [Hits] the engine returns.
//
// Laravel ships the meilisearch, typesense, turbopuffer, and discard engines,
// and searches the database without an Engine. Register another engine by
// name in laravel.Options.SearchEngines, and select it with SEARCH_ENGINE.
// An Engine is safe for concurrent use.
type Engine interface {
	// Upsert stores documents in the index, replacing the documents with
	// their keys. An engine that creates indexes on demand creates a missing
	// index first.
	Upsert(ctx context.Context, index *Index, documents []Document) error
	// Delete removes the documents with keys, each as documents hold it
	// under the key's column, such as an int64 or a string. Keys the index
	// doesn't hold, and a missing index, are ignored.
	Delete(ctx context.Context, index *Index, keys []any) error
	// Search returns the keys of the documents that match request, in the
	// engine's order. A missing index has no hits. An engine that can't run
	// the request's Mode returns an error that says so.
	Search(ctx context.Context, index *Index, request Request) (Hits, error)
	// Flush removes every document from the index. A missing index isn't an
	// error.
	Flush(ctx context.Context, index *Index) error
	// SyncIndex creates the index when it's missing and sends the
	// settings the index's fields derive, such as which fields are
	// filterable.
	SyncIndex(ctx context.Context, index *Index) error
	// DeleteIndex deletes the index called name, with its documents and
	// settings, and reports whether it existed. A missing index isn't an
	// error.
	DeleteIndex(ctx context.Context, name string) (bool, error)
}

// Index is what a searchable model's search tags declare: the index's name,
// the model's key, and the fields its documents hold.
type Index struct {
	// Name is the index's name, after SEARCH_PREFIX, such as posts.
	Name string
	// Model is the model's type.
	Model reflect.Type
	// Key is the model's key, which every document holds under its column.
	Key Field
	// Fields are the tagged fields, in the order the struct declares them:
	// the model's, or its document struct's when it has a SearchDocument
	// method. The key is among them only when it's tagged.
	Fields []Field
	// Dimensions is the number of components of the model's embeddings,
	// from its SearchEmbeddingDimensions method, or 0 when Laravel doesn't
	// embed the model. Documents hold the embedding under EmbeddingColumn,
	// or nil when the row has no text to embed.
	Dimensions int
}

// EmbeddingColumn is the column that holds a model's embedding: the table's
// vector column on the database engine, and the documents' attribute on the
// others.
const EmbeddingColumn = "embedding"

// Field is a tagged field of a model or a document struct.
type Field struct {
	// Column names the field in documents, filters, and orders. It's the
	// model's column, and for a document struct, the column a model field
	// of the same name would have.
	Column string
	// Kind is the kind of value documents hold for the field.
	Kind Kind
	// Optional reports whether the field is a pointer, which documents
	// hold as null when it's nil.
	Optional bool
	// Match is how the terms match the field, or NoMatch for a field that's
	// only filtered or sorted by.
	Match Match
	// Weight ranks matches in the field above matches in lighter fields.
	// It's 1 unless the tag sets it.
	Weight int
	// Filter and Sort report whether searches may filter and sort by the
	// field.
	Filter, Sort bool

	// path is the field's index path in its struct, and goType is its Go
	// type.
	path   []int
	goType reflect.Type
}

// Kind is the kind of value a [Field] holds in documents.
type Kind int

const (
	// String is text, which a string field or a field that marshals to
	// text, such as a UUID, holds.
	String Kind = iota
	// Int is an integer, which integer fields hold, and time.Time fields
	// hold as Unix seconds.
	Int
	// Float is a floating-point number.
	Float
	// Bool is true or false.
	Bool
)

// Match is how a search's terms match a text field.
type Match int

const (
	// NoMatch is a field that the terms don't match, such as a filter.
	NoMatch Match = iota
	// Contains matches the terms anywhere in the field, tagged text.
	Contains
	// Prefix matches the terms at the start of the field, tagged prefix.
	Prefix
	// FullText matches the field's words, tagged fulltext.
	FullText
)

// Field returns the tagged field or the key whose column is column.
func (ix *Index) Field(column string) (Field, bool) {
	for _, f := range ix.Fields {
		if f.Column == column {
			return f, true
		}
	}
	if column == ix.Key.Column {
		return ix.Key, true
	}

	return Field{}, false
}

// Text returns the fields that the terms match word by word: those tagged
// text, prefix, or fulltext.
func (ix *Index) Text() []Field {
	var text []Field
	for _, f := range ix.Fields {
		if f.Match != NoMatch {
			text = append(text, f)
		}
	}

	return text
}

// Document is a model as an index stores it.
type Document struct {
	// Key is the model's key, as its Go type holds it.
	Key any
	// Values holds the key and each tagged field under its column. Text is
	// a string, integers and times are int64 or uint64, floats are float64,
	// booleans are bool, an embedding is a db.Vector, and a nil pointer or
	// vector is nil.
	Values map[string]any
}

// Order sorts the documents by a column.
type Order struct {
	Column string
	Desc   bool
}

// Mode is how a search ranks its matches.
type Mode int

const (
	// TextSearch ranks the documents whose text fields match the terms.
	TextSearch Mode = iota
	// SemanticSearch ranks the documents by the cosine similarity of their
	// embedding to the terms' embedding, most similar first, without
	// matching their text.
	SemanticSearch
	// HybridSearch fuses the text ranking and the semantic ranking.
	HybridSearch
)

// Request is what a search asks an engine.
type Request struct {
	// Terms are the search's terms, or "" for a search that lists every
	// document that passes the filters. A semantic or hybrid search has
	// terms.
	Terms string
	// Mode is how the search ranks its matches. Semantic and hybrid
	// searches have no Orders.
	Mode Mode
	// Vector is the terms' embedding, from the application's embedder,
	// for a semantic or hybrid search of a model that Laravel embeds. It's
	// nil for another model, whose engine embeds the terms
	// itself, or returns an error that says how to embed them.
	Vector db.Vector
	// MinSimilarity is the least cosine similarity, from 0 to 1, of a
	// semantic or hybrid search's matches, or nil when the search didn't
	// set one, so the engine applies its own.
	MinSimilarity *float64
	// TextWeight and SemanticWeight weigh a hybrid search's text and
	// semantic rankings, each positive.
	TextWeight, SemanticWeight float64
	// Filters keep the documents that pass every filter. Their values are
	// as the application passed them, in the form documents hold.
	Filters []Filter
	// Orders sort the matches in place of relevance. Without any, the
	// engine orders by relevance.
	Orders []Order
	// Offset skips the first matches, and Limit, which is positive, keeps at
	// most that many.
	Offset, Limit int
	// Count reports whether the search needs [Hits.Total], as
	// Builder.Paginate does. An engine that counts with a request of its
	// own may skip it otherwise.
	Count bool
	// Options are the engine's own parameters from Builder.Options, which
	// the engine merges into its request, replacing its own.
	Options map[string]any
}

// Hits are what an engine found.
type Hits struct {
	// Keys are the keys of the matching documents in the engine's order, as
	// text, such as "1042". Laravel converts them to the model's key type.
	Keys []string
	// Total is the number of documents that match in all, when
	// Request.Count asks for it.
	Total int
	// Raw is the engine's response, which Builder.Raw returns, or nil when
	// the index is missing.
	Raw map[string]any
}

// value returns v as an index stores it: a time as Unix seconds, an integer
// as an int64 or uint64, a float or a numeric.Decimal as a float64, a text
// marshaler as its text, a string or a bool as itself, and a nil pointer as
// nil.
func value(v any) any {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() || rv.Kind() == reflect.Slice && rv.IsNil() {
		return nil
	}
	switch v := rv.Interface().(type) {
	case time.Time:
		return v.Unix()
	case numeric.Decimal:
		return v.Float64()
	case encoding.TextMarshaler:
		text, err := v.MarshalText()
		if err != nil {
			return nil
		}
		return string(text)
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint()
	case reflect.Float32, reflect.Float64:
		return rv.Float()
	case reflect.String:
		return rv.String()
	case reflect.Bool:
		return rv.Bool()
	}

	return rv.Interface()
}

// document returns the document that the index holds for the model that m
// holds, whose tagged fields doc holds: m itself, or its document struct.
func (ix *Index) document(m, doc reflect.Value) Document {
	key := m.FieldByIndex(ix.Key.path).Interface()
	held := map[string]any{ix.Key.Column: value(key)}
	for _, f := range ix.Fields {
		held[f.Column] = value(doc.FieldByIndex(f.path).Interface())
	}

	return Document{Key: key, Values: held}
}
