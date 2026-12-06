package model

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/db"
)

// An embed is a field tagged db:",embed", whose value spans several
// columns, such as Total Money, which db.Fields maps to total_amount and
// total_currency.
type embed struct {
	// column is the field's own column, which prefixes its columns.
	column string
	typ    reflect.Type
}

// embedsOf returns the fields of t, and of the structs it embeds, that are
// tagged db:",embed".
func embedsOf(t reflect.Type) []embed {
	var embeds []embed
	for i := range t.NumField() {
		f := t.Field(i)
		tag, options, _ := strings.Cut(f.Tag.Get("db"), ",")
		switch {
		case slices.Contains(strings.Split(options, ","), "embed"):
			embeds = append(embeds, embed{column: cmp.Or(tag, db.ColumnName(f.Name)), typ: f.Type})
		case f.Anonymous && tag == "":
			inner := f.Type
			if inner.Kind() == reflect.Pointer {
				inner = inner.Elem()
			}
			if inner.Kind() == reflect.Struct && inner != timeType {
				embeds = append(embeds, embedsOf(inner)...)
			}
		}
	}

	return embeds
}

func (s *schema) embedded(column string) (embed, bool) {
	i := slices.IndexFunc(s.embeds, func(e embed) bool { return e.column == column })
	if i < 0 {
		return embed{}, false
	}

	return s.embeds[i], true
}

// columns returns the value of each of the embed's columns in value, which
// is a value of its type or a pointer to one.
func (e embed) columns(s *schema, value any) db.Values {
	v := reflect.ValueOf(value)
	if v.Kind() == reflect.Pointer && v.Type().Elem() == e.typ {
		v = v.Elem()
	}
	if !v.IsValid() || v.Type() != e.typ {
		panic(fmt.Sprintf("model: %s's %s is a %s, which spans the columns %s_*, but it was given a %T", s.name, e.column, e.typ, e.column, value))
	}

	copied := reflect.New(e.typ).Elem()
	copied.Set(v)
	columns := db.Values{}
	for _, f := range db.Fields(e.typ) {
		columns[e.column+"_"+f.Column] = f.Value(copied).Interface()
	}

	return columns
}

// expand returns values with each embedded value in place of the columns
// it spans, so values{"total": price} sets total_amount and
// total_currency.
func (s *schema) expand(values db.Values) db.Values {
	expanded, cloned := values, false
	for column, value := range values {
		e, ok := s.embedded(column)
		if !ok {
			continue
		}
		if !cloned {
			expanded, cloned = maps.Clone(values), true
		}
		delete(expanded, column)
		maps.Copy(expanded, e.columns(s, value))
	}

	return expanded
}

// equals returns the conditions that each column the embed spans equals
// its value in value, for a Where on the embed.
func (e embed) equals(s *schema, operator string, value any) func(*db.Query) *db.Query {
	if operator != "=" {
		panic(fmt.Sprintf("model: %s's %s spans several columns, so a condition on it compares with =, not %s: compare one of its columns, such as %s_%s", s.name, e.column, operator, e.column, db.Fields(e.typ)[0].Column))
	}
	columns := e.columns(s, value)

	return func(q *db.Query) *db.Query {
		for _, column := range slices.Sorted(maps.Keys(columns)) {
			q = q.Where(s.table+"."+column, "=", columns[column])
		}

		return q
	}
}
