package model

import (
	"reflect"
	"time"

	"go.laravel.com/db"
)

// Created is the event dispatched after [Create], [FirstOrCreate],
// [UpdateOrCreate], or [CreateRelated] inserts a model row. Model holds the
// record as stored in the database.
type Created[T any] struct {
	Model T
}

// Updated is the event dispatched after [Update], [Save], or [UpdateOrCreate]
// modifies a model row. Model holds the updated record, and Changes lists
// every column whose value changed.
type Updated[T any] struct {
	Model   T
	Changes []Change
}

// Changed returns the [Change] for column and reports whether the update
// modified that column:
//
//	if change, ok := e.Changed("email"); ok {
//		previous := change.Old.(string)
//		// Notify the previous email address.
//	}
func (e Updated[T]) Changed(column string) (Change, bool) {
	for _, change := range e.Changes {
		if change.Column == column {
			return change, true
		}
	}

	return Change{}, false
}

// Change records a single column modification made by an update, capturing its
// value before and after the write.
type Change struct {
	// Column is the database column name that changed.
	Column string
	// Old is the field value before the update.
	Old any
	// New is the field value after the update.
	New any
}

// Deleted is the event dispatched after [Delete] removes a model row. Model
// holds the deleted record.
type Deleted[T any] struct {
	Model T
}

// dirty returns the entries of values that would change the model that v
// holds: a [db.Expr], a key of a JSON column, a column without a field,
// which the write's check rejects, and a value its field doesn't hold.
func (s *schema) dirty(v reflect.Value, values db.Values) db.Values {
	dirty := db.Values{}
	for column, value := range values {
		f, ok := s.lookup(column)
		if _, expr := value.(db.Expr); expr || !ok || !holds(f.Value(v), value) {
			dirty[column] = value
		}
	}

	return dirty
}

// holds reports whether the field already holds value, as assign would set
// it. Times compare as instants, so a time in another location is the same.
// An encrypted field that the previous key decrypted holds no value, so
// writing it again moves it to the current key.
func holds(field reflect.Value, value any) bool {
	nilPointer := field.Kind() == reflect.Pointer && field.IsNil()
	if rotated, ok := field.Interface().(interface{ UsesPreviousKey() bool }); ok && !nilPointer && rotated.UsesPreviousKey() {
		return false
	}
	if value == nil {
		switch field.Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
			return field.IsNil()
		}

		return false
	}
	assigned := reflect.New(field.Type()).Elem()
	if assign(assigned, value) != nil {
		return false
	}
	current, next := field.Interface(), assigned.Interface()
	if a, ok := current.(time.Time); ok {
		return a.Equal(next.(time.Time))
	}
	if a, ok := current.(*time.Time); ok {
		b := next.(*time.Time)
		if a == nil || b == nil {
			return a == b
		}
		return a.Equal(*b)
	}

	return reflect.DeepEqual(current, next)
}

// changes returns the columns among values whose fields differ between
// before and after, in the order of the model's fields.
func (s *schema) changes(before, after reflect.Value, values db.Values) []Change {
	written := map[string]bool{}
	for column := range values {
		written[jsonColumn(column)] = true
	}
	var changes []Change
	for _, f := range s.fields {
		if !written[f.Column] {
			continue
		}
		old, value := f.Value(before).Interface(), f.Value(after).Interface()
		if !reflect.DeepEqual(old, value) {
			changes = append(changes, Change{Column: f.Column, Old: old, New: value})
		}
	}

	return changes
}
