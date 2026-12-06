package view

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/numeric"
)

// A group is the items of a list that share a field's value, as a view's
// groupBy returns them:
//
//	{{range groupBy "Status" .Orders}}
//		<h2>{{.Key}}</h2>
//		{{range .Items}}<p>{{.Number}}</p>{{end}}
//	{{end}}
type group struct {
	// Key is the field's value that the items share.
	Key any
	// Items are the list's items with that value, in the list's order.
	Items []any
}

// elements returns a list's items and their type. A nil list has no items.
func elements(list any) (reflect.Type, []reflect.Value, error) {
	v := indirect(reflect.ValueOf(list))
	if !v.IsValid() {
		return nil, nil, nil
	}
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, nil, fmt.Errorf("a list is needed, not %T", list)
	}

	items := make([]reflect.Value, v.Len())
	for i := range items {
		items[i] = v.Index(i)
	}

	return v.Type().Elem(), items, nil
}

// collect returns items as a slice of the type its list held.
func collect(elem reflect.Type, items []reflect.Value) any {
	if elem == nil {
		return []any{}
	}

	return reflect.Append(reflect.MakeSlice(reflect.SliceOf(elem), 0, len(items)), items...).Interface()
}

// fieldAndList splits arguments into the field that may come first and the
// list, which comes last so a pipeline can pass it.
func fieldAndList(args []any) (string, any, error) {
	switch len(args) {
	case 1:
		return "", args[0], nil
	case 2:
		field, ok := args[0].(string)
		if !ok {
			return "", nil, fmt.Errorf("the field must be a string, not %T", args[0])
		}

		return field, args[1], nil
	}

	return "", nil, fmt.Errorf("a list is needed, after an optional field, but there are %d arguments", len(args))
}

// field returns an item's field, or a map's key, at a path such as
// Author.Name. A nil along the path gives the zero Value.
func field(item reflect.Value, path string) (reflect.Value, error) {
	if path == "" {
		return item, nil
	}
	for name := range strings.SplitSeq(path, ".") {
		item = indirect(item)
		switch item.Kind() {
		case reflect.Invalid:
			return item, nil
		case reflect.Struct:
			f, ok := item.Type().FieldByName(name)
			if !ok || !f.IsExported() {
				return reflect.Value{}, fmt.Errorf("%s has no exported field %s", item.Type(), name)
			}
			item, _ = item.FieldByIndexErr(f.Index)
		case reflect.Map:
			if item.Type().Key().Kind() != reflect.String {
				return reflect.Value{}, fmt.Errorf("%s has no field %s, because its keys aren't strings", item.Type(), name)
			}
			item = item.MapIndex(reflect.ValueOf(name).Convert(item.Type().Key()))
		default:
			return reflect.Value{}, fmt.Errorf("%s has no field %s", item.Type(), name)
		}
	}

	return item, nil
}

// fieldType returns the type of the field at path in items of type t, or
// nil when only the items' values can tell, as in a list of []any.
func fieldType(t reflect.Type, path string) reflect.Type {
	if t == nil {
		return nil
	}
	if path != "" {
		for name := range strings.SplitSeq(path, ".") {
			for t.Kind() == reflect.Pointer {
				t = t.Elem()
			}
			switch t.Kind() {
			case reflect.Struct:
				f, ok := t.FieldByName(name)
				if !ok {
					return nil
				}
				t = f.Type
			case reflect.Map:
				t = t.Elem()
			default:
				return nil
			}
		}
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Interface {
		return nil
	}

	return t
}

func interfaceOf(v reflect.Value) any {
	if !v.IsValid() {
		return nil
	}

	return v.Interface()
}

func join(separator string, list any) (string, error) {
	_, items, err := elements(list)
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = display(item.Interface())
	}

	return strings.Join(texts, separator), err
}

func first(list any) (any, error) {
	_, items, err := elements(list)
	if err != nil || len(items) == 0 {
		return nil, err
	}

	return items[0].Interface(), nil
}

func last(list any) (any, error) {
	_, items, err := elements(list)
	if err != nil || len(items) == 0 {
		return nil, err
	}

	return items[len(items)-1].Interface(), nil
}

// sortList returns a list sorted by its items, or by a field of each, which
// comes first. Items that compare equal keep their order.
func sortList(args ...any) (any, error) {
	path, list, err := fieldAndList(args)
	if err != nil {
		return nil, err
	}
	elem, items, err := elements(list)
	if err != nil {
		return nil, err
	}
	keys := make([]reflect.Value, len(items))
	order := make([]int, len(items))
	for i, item := range items {
		order[i] = i
		if keys[i], err = field(item, path); err != nil {
			return nil, err
		}
	}

	slices.SortStableFunc(order, func(a, b int) int {
		c, compareErr := compare(keys[a], keys[b])
		err = cmp.Or(err, compareErr)

		return c
	})
	sorted := make([]reflect.Value, len(order))
	for i, index := range order {
		sorted[i] = items[index]
	}

	return collect(elem, sorted), err
}

func reverse(list any) (any, error) {
	elem, items, err := elements(list)
	slices.Reverse(items)

	return collect(elem, items), err
}

func unique(list any) (any, error) {
	elem, items, err := elements(list)
	if err != nil {
		return nil, err
	}
	seen := map[any]bool{}
	var kept []reflect.Value
	for _, item := range items {
		if !item.Comparable() {
			return nil, fmt.Errorf("%s values can't be compared, so unique can't find duplicates", item.Type())
		}
		if key := keyOf(item); !seen[key] {
			seen[key] = true
			kept = append(kept, item)
		}
	}

	return collect(elem, kept), nil
}

func pluck(path string, list any) ([]any, error) {
	_, items, err := elements(list)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(items))
	for i, item := range items {
		v, err := field(item, path)
		if err != nil {
			return nil, err
		}
		values[i] = interfaceOf(v)
	}

	return values, nil
}

// groupBy groups a list's items by a field, with the groups in the order
// their first items appear.
func groupBy(path string, list any) ([]group, error) {
	_, items, err := elements(list)
	if err != nil {
		return nil, err
	}
	var groups []group
	index := map[any]int{}
	for _, item := range items {
		v, err := field(item, path)
		if err != nil {
			return nil, err
		}
		v = indirect(v)
		if v.IsValid() && !v.Comparable() {
			return nil, fmt.Errorf("%s values can't be compared, so groupBy can't group by %s", v.Type(), path)
		}
		key := keyOf(v)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, group{Key: interfaceOf(v)})
		}
		groups[i].Items = append(groups[i].Items, item.Interface())
	}

	return groups, nil
}

func batch(size int, list any) ([][]any, error) {
	if size < 1 {
		return nil, fmt.Errorf("a batch's size must be at least 1, not %d", size)
	}
	_, items, err := elements(list)
	if err != nil {
		return nil, err
	}

	var rows [][]any
	for chunk := range slices.Chunk(items, size) {
		row := make([]any, len(chunk))
		for i, item := range chunk {
			row[i] = item.Interface()
		}
		rows = append(rows, row)
	}

	return rows, nil
}

// sum adds a list's numbers, or a field of each item, which comes first. A
// list of integers sums to an int64, one with a float to a float64, and one
// with a numeric.Decimal to an exact Decimal. The type the list declares
// decides too, so an empty list of Decimals sums to a zero Decimal.
func sum(args ...any) (any, error) {
	path, list, err := fieldAndList(args)
	if err != nil {
		return nil, err
	}
	elem, items, err := elements(list)
	if err != nil {
		return nil, err
	}

	var ints int64
	var floats float64
	var decimals numeric.Decimal
	hasFloat, hasDecimal := false, false
	if t := fieldType(elem, path); t != nil {
		hasFloat = t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64
		hasDecimal = t == decimalType
	}
	for _, item := range items {
		v, err := field(item, path)
		if err != nil {
			return nil, err
		}
		switch v = indirect(v); {
		case !v.IsValid():
		case v.CanInt():
			ints += v.Int()
		case v.CanUint():
			ints += int64(v.Uint())
		case v.CanFloat():
			floats += v.Float()
			hasFloat = true
		case v.Type() == decimalType:
			decimals = decimals.Add(v.Interface().(numeric.Decimal))
			hasDecimal = true
		default:
			return nil, fmt.Errorf("sum adds numbers, not %s", v.Type())
		}
	}
	switch {
	case hasDecimal && hasFloat:
		return nil, errors.New("sum can't add a float to a numeric.Decimal exactly, so make every number a Decimal")
	case hasDecimal:
		return decimals.Add(numeric.FromInt(ints)), nil
	case hasFloat:
		return float64(ints) + floats, nil
	}

	return ints, nil
}

// extreme returns the list's value, or the value of a field of each item,
// that comes first in the order want gives. It skips nil values, and
// returns nil for a list without others.
func extreme(want int, args []any) (any, error) {
	path, list, err := fieldAndList(args)
	if err != nil {
		return nil, err
	}
	_, items, err := elements(list)
	if err != nil {
		return nil, err
	}

	var best reflect.Value
	for _, item := range items {
		v, err := field(item, path)
		if err != nil {
			return nil, err
		}
		if v = indirect(v); !v.IsValid() {
			continue
		}
		c, err := compare(v, best)
		if err != nil {
			return nil, err
		}
		if !best.IsValid() || c == want {
			best = v
		}
	}

	return interfaceOf(best), nil
}

// seq returns the integers from first to last, as the seq command counts:
// seq 3 is 1, 2, 3, seq 2 4 is 2, 3, 4, and seq 10 -5 0 is 10, 5, 0.
func seq(args ...int) ([]int, error) {
	first, step, last := 1, 1, 0
	switch len(args) {
	case 1:
		last = args[0]
	case 2:
		first, last = args[0], args[1]
	case 3:
		first, step, last = args[0], args[1], args[2]
	default:
		return nil, fmt.Errorf("seq takes a last number, a first and a last, or a first, a step, and a last, but has %d arguments", len(args))
	}
	if step == 0 {
		return nil, errors.New("seq's step can't be 0")
	}

	var numbers []int
	for n := first; step > 0 && n <= last || step < 0 && n >= last; n += step {
		numbers = append(numbers, n)
	}

	return numbers, nil
}

var (
	timeType    = reflect.TypeFor[time.Time]()
	decimalType = reflect.TypeFor[numeric.Decimal]()
)

// compare orders two values of a list: numbers, text, booleans, or times,
// with nil before everything. A numeric.Decimal compares exactly with
// another or with an integer.
func compare(a, b reflect.Value) (int, error) {
	a, b = indirect(a), indirect(b)
	switch {
	case !a.IsValid() || !b.IsValid():
		return cmp.Compare(boolInt(a.IsValid()), boolInt(b.IsValid())), nil
	case a.CanInt() && b.CanInt():
		return cmp.Compare(a.Int(), b.Int()), nil
	case a.CanUint() && b.CanUint():
		return cmp.Compare(a.Uint(), b.Uint()), nil
	case a.Kind() == reflect.String && b.Kind() == reflect.String:
		return cmp.Compare(a.String(), b.String()), nil
	case a.Kind() == reflect.Bool && b.Kind() == reflect.Bool:
		return cmp.Compare(boolInt(a.Bool()), boolInt(b.Bool())), nil
	case a.Type() == timeType && b.Type() == timeType:
		return a.Interface().(time.Time).Compare(b.Interface().(time.Time)), nil
	}
	if x, ok := exact(a); ok && (a.Type() == decimalType || b.Type() == decimalType) {
		if y, ok := exact(b); ok {
			return x.Cmp(y), nil
		}
	}
	x, aIsNumber := toFloat(a)
	y, bIsNumber := toFloat(b)
	if aIsNumber && bIsNumber {
		return cmp.Compare(x, y), nil
	}

	return 0, fmt.Errorf("%s and %s can't be compared", a.Type(), b.Type())
}

func exact(v reflect.Value) (numeric.Decimal, bool) {
	switch {
	case v.Type() == decimalType:
		return v.Interface().(numeric.Decimal), true
	case v.CanInt():
		return numeric.FromInt(v.Int()), true
	case v.CanUint() && v.Uint() <= math.MaxInt64:
		return numeric.FromInt(int64(v.Uint())), true
	}

	return numeric.Decimal{}, false
}

// keyOf returns what a list's value is equal by, for a map's key. A
// numeric.Decimal is equal by its number, whatever its scale, so 8.25 and
// 8.250 are one value.
func keyOf(v reflect.Value) any {
	if d := indirect(v); d.IsValid() && d.Type() == decimalType {
		return decimalKey(trimZeros(d.Interface().(numeric.Decimal).String()))
	}

	return interfaceOf(v)
}

type decimalKey string

func trimZeros(number string) string {
	if !strings.Contains(number, ".") {
		return number
	}

	return strings.TrimSuffix(strings.TrimRight(number, "0"), ".")
}

func boolInt(b bool) int {
	if b {
		return 1
	}

	return 0
}
