package view

import (
	"context"
	"fmt"
	"html/template"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/numeric"
)

// defaultDateLayout is the layout date formats with when a view gives none,
// as in October 5, 2026.
const defaultDateLayout = "January 2, 2006"

// formatDate formats the time that comes last in args, with the layout and
// the location that may come before it.
func formatDate(args ...any) (string, error) {
	if len(args) == 0 || len(args) > 3 {
		return "", fmt.Errorf("date takes a time, after an optional layout and location, as in {{date .CreatedAt}} or {{date \"Jan 2, 15:04\" .CreatedAt}}, but has %d arguments", len(args))
	}
	t, ok, err := timeOf(args[len(args)-1])
	if err != nil || !ok {
		return "", err
	}

	layout := defaultDateLayout
	options := args[:len(args)-1]
	if len(options) > 0 {
		if layout, ok = options[0].(string); !ok {
			return "", fmt.Errorf("the layout must be a string, such as \"Jan 2, 15:04\", not %T", options[0])
		}
	}
	if len(options) > 1 {
		name, _ := options[1].(string)
		location, err := time.LoadLocation(name)
		if err != nil {
			return "", fmt.Errorf("%v isn't a location, such as UTC or America/Chicago", options[1])
		}
		t = t.In(location)
	}

	return t.Format(layout), nil
}

// forHumans says how long ago, or until, a time is, or nothing for a nil or
// zero time or date.
func forHumans(ctx context.Context, value any, compact bool) (string, error) {
	if d, ok := value.(*date.Date); ok && d != nil {
		value = *d
	}
	if d, ok := value.(date.Date); ok {
		if d.IsZero() {
			return "", nil
		}
		if compact {
			return d.CompactForHumans(ctx), nil
		}
		return d.ForHumans(ctx), nil
	}
	t, ok, err := timeOf(value)
	if err != nil || !ok {
		return "", err
	}

	if compact {
		return date.CompactForHumans(ctx, t), nil
	}
	return date.ForHumans(ctx, t), nil
}

// timeOf returns the time a value holds, and false for a nil or zero
// time.Time or date.Date, as a nullable column or an empty create-form model
// holds. A date.Date is its midnight in UTC, so a layout formats the day it
// names.
func timeOf(value any) (time.Time, bool, error) {
	var t time.Time
	switch value := value.(type) {
	case nil:
	case time.Time:
		t = value
	case *time.Time:
		if value != nil {
			t = *value
		}
	case date.Date:
		if !value.IsZero() {
			t = value.In(time.UTC)
		}
	case *date.Date:
		if value != nil && !value.IsZero() {
			t = value.In(time.UTC)
		}
	default:
		return time.Time{}, false, fmt.Errorf("a time.Time or date.Date is needed, not %T", value)
	}

	return t, !t.IsZero(), nil
}

// fallback returns value, or fallback when value is empty, as if judges it:
// nil, zero, an empty string, or an empty list. A value whose IsZero method
// reports true, such as a zero time.Time or numeric.Decimal, is empty too.
func fallback(fallback, value any) any {
	if truth, _ := template.IsTrue(value); !truth {
		return fallback
	}
	if zero, ok := value.(interface{ IsZero() bool }); ok && zero.IsZero() {
		return fallback
	}

	return value
}

// round rounds the number that comes last in args to the number of
// decimals that may come before it, or to none. Halves round away from
// zero, and a negative number that rounds to zero shows as 0, not -0. A
// numeric.Decimal rounds exactly, and keeps the decimals it rounds
// to, so 19.5 rounded to 2 decimals shows as 19.50.
func round(args ...any) (any, error) {
	if len(args) == 0 || len(args) > 2 {
		return nil, fmt.Errorf("round takes a number, after an optional number of decimals, but has %d arguments", len(args))
	}
	places := 0
	if len(args) == 2 {
		decimals := reflect.ValueOf(args[0])
		if !decimals.CanInt() {
			return nil, fmt.Errorf("the number of decimals must be an integer, not %T", args[0])
		}
		places = int(decimals.Int())
	}

	value := indirect(reflect.ValueOf(args[len(args)-1]))
	if value.IsValid() && value.Type() == decimalType {
		return value.Interface().(numeric.Decimal).Round(places), nil
	}
	n, ok := toFloat(value)
	if !ok {
		return nil, fmt.Errorf("round needs a number, not %T", args[len(args)-1])
	}

	scale := math.Pow10(places)
	rounded := math.Round(n*scale) / scale
	if rounded == 0 {
		return 0.0, nil
	}

	return rounded, nil
}

// dump renders a value in Go syntax for debugging, in debug mode only, so
// a forgotten dump never shows in production.
func dump(ctx context.Context, value any) template.HTML {
	if !config.From(ctx).App.Debug {
		return ""
	}

	var out strings.Builder
	goSyntax(&out, reflect.ValueOf(value), map[uintptr]bool{}, 0)

	return template.HTML(`<pre class="dump">` + template.HTMLEscapeString(out.String()) + `</pre>`)
}

var goStringer = reflect.TypeFor[fmt.GoStringer]()

// goSyntax writes v as %#v does, but writes what a pointer points to, as
// in &"text", so a model's nullable columns and a list of pointers show
// their values. A pointer back to a value it's inside shows its address.
// Like gofmt, it puts each field, element, and map entry on a line of its
// own, indented by depth.
func goSyntax(out *strings.Builder, v reflect.Value, inside map[uintptr]bool, depth int) {
	if v.Kind() != reflect.Pointer && v.Kind() != reflect.Interface && v.IsValid() && v.Type().Implements(goStringer) && v.CanInterface() {
		out.WriteString(v.Interface().(fmt.GoStringer).GoString())
		return
	}

	item := func() {
		out.WriteString("\n" + strings.Repeat("  ", depth+1))
	}
	end := func(n int) {
		if n > 0 {
			out.WriteString(",\n" + strings.Repeat("  ", depth))
		}
		out.WriteString("}")
	}

	switch v.Kind() {
	case reflect.Pointer:
		switch {
		case v.IsNil():
			fmt.Fprintf(out, "(%s)(nil)", v.Type())
			return
		case inside[v.Pointer()]:
			fmt.Fprintf(out, "(%s)(%#x)", v.Type(), v.Pointer())
			return
		}
		inside[v.Pointer()] = true
		defer delete(inside, v.Pointer())
		out.WriteString("&")
		goSyntax(out, v.Elem(), inside, depth)
		return
	case reflect.Interface:
		if !v.IsNil() {
			goSyntax(out, v.Elem(), inside, depth)
			return
		}
	case reflect.Struct:
		out.WriteString(v.Type().String() + "{")
		for i := range v.NumField() {
			if i > 0 {
				out.WriteString(",")
			}
			item()
			out.WriteString(v.Type().Field(i).Name + ": ")
			goSyntax(out, v.Field(i), inside, depth+1)
		}
		end(v.NumField())
		return
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			break
		}
		out.WriteString(v.Type().String() + "{")
		for i := range v.Len() {
			if i > 0 {
				out.WriteString(",")
			}
			item()
			goSyntax(out, v.Index(i), inside, depth+1)
		}
		end(v.Len())
		return
	case reflect.Map:
		if v.IsNil() {
			break
		}
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int {
			return strings.Compare(fmt.Sprintf("%#v", a), fmt.Sprintf("%#v", b))
		})
		out.WriteString(v.Type().String() + "{")
		for i, key := range keys {
			if i > 0 {
				out.WriteString(",")
			}
			item()
			goSyntax(out, key, inside, depth+1)
			out.WriteString(": ")
			goSyntax(out, v.MapIndex(key), inside, depth+1)
		}
		end(len(keys))
		return
	}

	fmt.Fprintf(out, "%#v", v)
}

func caseOf(change func(string) string) func(any) string {
	return func(value any) string {
		return change(display(value))
	}
}

func toFloat(v reflect.Value) (float64, bool) {
	switch {
	case v.CanInt():
		return float64(v.Int()), true
	case v.CanUint():
		return float64(v.Uint()), true
	case v.CanFloat():
		return v.Float(), true
	}

	return 0, false
}

func indirect(v reflect.Value) reflect.Value {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}

	return v
}

// display returns a value as a form shows it: text as it is, nil and a nil
// pointer as "", a pointer as what it points to, and anything else as
// fmt.Sprint formats it.
func display(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	}
	if v := reflect.ValueOf(value); v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}

		return display(v.Elem().Interface())
	}

	return fmt.Sprint(value)
}
