package search

import (
	"cmp"
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/numeric"
)

// declare reads the search tags of the model type t into its index, whose
// name is name, or the model's table when name is empty, after prefix. When
// doc isn't nil, the model has a SearchDocument method that returns a doc,
// whose tags declare the fields instead.
func declare(t, doc reflect.Type, name, prefix string) (*Index, error) {
	keyField, err := model.KeyField(t)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}

	ix := &Index{Model: t, Name: prefix + cmp.Or(name, tableOf(t))}
	for _, f := range db.Fields(t) {
		if slices.Equal(f.Index, keyField.Index) {
			ix.Key = Field{Column: f.Column, Kind: kindOf(keyField.Type), path: f.Index, goType: keyField.Type}
			break
		}
	}

	tagged := cmp.Or(doc, t)
	columns := db.Fields(tagged)
	var errs []error
	for _, sf := range reflect.VisibleFields(tagged) {
		tag, ok := sf.Tag.Lookup("search")
		if !ok {
			continue
		}
		at := slices.IndexFunc(columns, func(f db.Field) bool { return slices.Equal(f.Index, sf.Index) })
		if at < 0 {
			errs = append(errs, fmt.Errorf("search: %s.%s has a search tag, but it isn't a column: tag a column, such as a string field", tagged, sf.Name))
			continue
		}
		// A document struct holds the key under the key's column.
		key := doc == nil && slices.Equal(sf.Index, keyField.Index) || doc != nil && columns[at].Column == ix.Key.Column
		f, err := parseTag(tagged, sf, columns[at].Column, tag, key)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ix.Fields = append(ix.Fields, f)
	}
	if doc != nil {
		for _, sf := range reflect.VisibleFields(t) {
			if _, ok := sf.Tag.Lookup("search"); ok {
				errs = append(errs, fmt.Errorf("search: %s has a SearchDocument method, so the index holds %s's tagged fields, and %[1]s.%[3]s's search tag does nothing: move it to %[2]s", t, doc, sf.Name))
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if !slices.ContainsFunc(ix.Fields, func(f Field) bool { return f.Match != NoMatch }) {
		return nil, fmt.Errorf(`search: %s has no field that a search matches: tag the fields to search with search:"text", search:"prefix", or search:"fulltext", such as a Title string field`, tagged)
	}

	return ix, nil
}

// parseTag reads the search tag of the struct field sf of t, whose column
// is column. key reports whether the field holds the model's key, as the
// key field does, or a document struct's field with the key's column.
func parseTag(t reflect.Type, sf reflect.StructField, column, tag string, key bool) (Field, error) {
	f := Field{Column: column, Kind: kindOf(sf.Type), Optional: sf.Type.Kind() == reflect.Pointer, Weight: 1, path: sf.Index, goType: sf.Type}
	name := t.String() + "." + sf.Name
	weighted := false
	for option := range strings.SplitSeq(tag, ",") {
		option = strings.TrimSpace(option)
		match := NoMatch
		switch option {
		case "text":
			match = Contains
		case "prefix":
			match = Prefix
		case "fulltext":
			match = FullText
		case "filterable":
			f.Filter = true
			continue
		case "sortable":
			f.Sort = true
			continue
		default:
			weight, ok := strings.CutPrefix(option, "weight=")
			n, err := strconv.Atoi(weight)
			if !ok || err != nil || n < 1 {
				return f, fmt.Errorf(`search: %s has the search tag option %q, which isn't one of text, prefix, fulltext, weight=N with N at least 1, filterable, and sortable`, name, option)
			}
			f.Weight, weighted = n, true
			continue
		}
		if f.Match != NoMatch {
			return f, fmt.Errorf(`search: %s's search tag has more than one of text, prefix, and fulltext: keep the one that says how the field matches`, name)
		}
		f.Match = match
	}
	switch {
	case key && f.Match != NoMatch:
		return f, fmt.Errorf("search: %s is the model's key, which a search doesn't match as text: remove its text, prefix, or fulltext tag, and look a row up by its key in your handler when a query is an ID", name)
	case weighted && f.Match == NoMatch:
		return f, fmt.Errorf(`search: %s's search tag has a weight but no text, prefix, or fulltext: a weight ranks text matches, such as search:"text,weight=3"`, name)
	case f.Match != NoMatch && underlying(sf.Type).Kind() != reflect.String:
		return f, fmt.Errorf("search: %s is tagged to match text, but it's a %s: tag a string field", name, sf.Type)
	case !indexable(sf.Type):
		return f, fmt.Errorf("search: %s is a %s, which an index can't hold: tag a string, number, bool, or time.Time field", name, sf.Type)
	}

	return f, nil
}

var (
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
	timeType      = reflect.TypeFor[time.Time]()
	decimalType   = reflect.TypeFor[numeric.Decimal]()
)

// underlying returns t without its pointers.
func underlying(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	return t
}

// marshalsText reports whether values of t, which isn't a pointer, marshal to
// text.
func marshalsText(t reflect.Type) bool {
	return t.Implements(textMarshaler) || reflect.PointerTo(t).Implements(textMarshaler)
}

// indexable reports whether an index holds values of type t, as [value]
// converts them.
func indexable(t reflect.Type) bool {
	t = underlying(t)
	if t == timeType || marshalsText(t) {
		return true
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}

	return false
}

// kindOf returns the kind of value that documents hold for a field of type t,
// which is indexable.
func kindOf(t reflect.Type) Kind {
	t = underlying(t)
	switch {
	case t == timeType:
		return Int
	case t == decimalType:
		return Float
	case marshalsText(t):
		return String
	}
	switch t.Kind() {
	case reflect.Bool:
		return Bool
	case reflect.Float32, reflect.Float64:
		return Float
	case reflect.String:
		return String
	}

	return Int
}

// tableOf returns the table of the model type t, as package model names it.
func tableOf(t reflect.Type) string {
	if named, ok := reflect.New(t).Interface().(interface{ TableName() string }); ok {
		return named.TableName()
	}

	return db.TableName(t.Name())
}
