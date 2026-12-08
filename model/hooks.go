package model

import (
	"context"
	"fmt"
	"maps"
	"reflect"

	"go.laravel.com/db"
)

// CreatingHook is implemented by models that run logic before [Create],
// [FirstOrCreate], [UpdateOrCreate], or [CreateRelated] inserts a new row,
// such as deriving a slug from a title:
//
//	func (a *Article) Creating(ctx context.Context) error {
//		a.Slug = slug(a.Title)
//		return nil
//	}
//
// Creating runs inside the insert transaction, so any queries or writes made
// with ctx join and roll back with it. Field changes made by Creating are
// written to the inserted row. Returning an error aborts the insert and
// returns that error to the caller.
type CreatingHook interface {
	Creating(ctx context.Context) error
}

// UpdatingHook is implemented by models that run logic before [Update],
// [Save], or [UpdateOrCreate] modifies an existing row. The hook receives the
// pending column updates in values and may inspect, add, modify, or delete
// entries:
//
//	func (a *Article) Updating(ctx context.Context, values db.Values) error {
//		if a.Locked {
//			return ErrLocked
//		}
//		if title, ok := values["title"].(string); ok {
//			values["slug"] = slug(title)
//		}
//		return nil
//	}
//
// For [Update], the receiver holds the model's fields before the update; for
// [Save], it holds the fields your code modified. Updating runs inside the
// update transaction, and returning an error aborts the update.
type UpdatingHook interface {
	Updating(ctx context.Context, values db.Values) error
}

// DeletingHook is implemented by models that run logic before [Delete] removes
// a row. Deleting runs inside the delete transaction, and returning an error
// aborts the deletion and returns that error to the caller.
type DeletingHook interface {
	Deleting(ctx context.Context) error
}

// checkHooks panics when a pointer to t has a method named as a hook whose
// signature isn't the hook's, which would otherwise never run.
func checkHooks(t reflect.Type) {
	ptr := reflect.PointerTo(t)
	for name, hook := range map[string]reflect.Type{
		"Creating": reflect.TypeFor[CreatingHook](),
		"Updating": reflect.TypeFor[UpdatingHook](),
		"Deleting": reflect.TypeFor[DeletingHook](),
	} {
		if m, ok := ptr.MethodByName(name); ok && !ptr.Implements(hook) {
			want, _ := hook.MethodByName(name)
			panic(fmt.Sprintf("model: %s's %s method is %s, but a hook is %s, so it would never run", t, name, m.Type, want.Type))
		}
	}
}

// creating runs the Creating hook of the model that v holds, when it has
// one, on a model filled from row, and returns row with the columns whose
// fields the hook changed. Without a hook, it returns row as it is.
func (s *schema) creating(ctx context.Context, v reflect.Value, row db.Values) (db.Values, error) {
	hook, ok := v.Addr().Interface().(CreatingHook)
	if !ok {
		return row, nil
	}

	for column, value := range row {
		f := s.field(column)
		if err := assign(f.Value(v), value); err != nil {
			return nil, fmt.Errorf("model: %s's Creating hook needs a %s, but the value for %s can't fill it: %w", s.name, s.name, column, err)
		}
	}
	before := make([]any, len(s.fields))
	for i, f := range s.fields {
		before[i] = f.Value(v).Interface()
	}

	if err := hook.Creating(ctx); err != nil {
		return nil, err
	}

	changed := maps.Clone(row)
	for i, f := range s.fields {
		if after := f.Value(v).Interface(); !reflect.DeepEqual(before[i], after) {
			changed[f.Column] = after
		}
	}

	return changed, nil
}

// assign sets the field to value: a value of its type, a pointer to one, a
// value its pointer type points to, or a number or a string that converts to
// it. Nil leaves the field at its zero value.
func assign(field reflect.Value, value any) error {
	if value == nil {
		return nil
	}
	v := reflect.ValueOf(value)
	t := field.Type()

	if v.Type().AssignableTo(t) {
		field.Set(v)
		return nil
	}
	if v.Kind() == reflect.Pointer && v.Type().Elem().Kind() != reflect.Interface {
		if v.IsNil() {
			if t.Kind() == reflect.Pointer && assign(reflect.New(t.Elem()).Elem(), reflect.Zero(v.Type().Elem()).Interface()) == nil {
				field.SetZero()
				return nil
			}
			return fmt.Errorf("a %s isn't a %s", v.Type(), t)
		}
		if err := assign(field, v.Elem().Interface()); err != nil {
			return fmt.Errorf("a %s isn't a %s", v.Type(), t)
		}
		return nil
	}

	switch {
	case t.Kind() == reflect.Pointer && v.Type().AssignableTo(t.Elem()):
		p := reflect.New(t.Elem())
		p.Elem().Set(v)
		field.Set(p)
	case convertible(v.Type(), t):
		field.Set(v.Convert(t))
	case t.Kind() == reflect.Pointer && convertible(v.Type(), t.Elem()):
		p := reflect.New(t.Elem())
		p.Elem().Set(v.Convert(t.Elem()))
		field.Set(p)
	default:
		if encrypted, err := fillEncrypted(field, value); encrypted {
			return err
		}
		return fmt.Errorf("a %s isn't a %s", v.Type(), t)
	}

	return nil
}

func convertible(from, to reflect.Type) bool {
	return (isNumber(from.Kind()) && isNumber(to.Kind())) || (from.Kind() == reflect.String && to.Kind() == reflect.String)
}

func isNumber(kind reflect.Kind) bool {
	return isInteger(kind) || kind == reflect.Float32 || kind == reflect.Float64
}
