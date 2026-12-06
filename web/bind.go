package web

import (
	"cmp"
	"encoding"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/internal/datetime"
	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/scalar"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

// Bind decodes the request's body input (JSON, URL-encoded form, or multipart
// fields and uploads) into a new value of type T. Struct fields match input
// keys by their json tag:
//
//	form, err := r.Bind[NewUser]()
//	if err != nil {
//		return web.Fail(err)
//	}
//
// Bind reads only the request body; to read query string parameters, use
// [Request.Query]. String fields (and pointers, [validation.Sometimes],
// slices, arrays, or maps of strings) may carry a transform:"lowercase" or
// transform:"uppercase" tag to normalize casing during binding without
// altering the request's stored input. Missing fields keep their zero values.
// A value that does not fit its field type returns an [*InputError], which
// renders a 422 response naming the field.
func (r *Request) Bind[T any]() (T, error) {
	var dst T
	err := r.BindInto(&dst)

	return dst, err
}

// BindInto decodes the request's body input into the struct pointed to by dst.
// BindInto panics if dst is not a non-nil pointer.
func (r *Request) BindInto(dst any) error {
	target := reflect.ValueOf(dst)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		panic(fmt.Sprintf("web: Bind and Validate need a non-nil pointer, not %T", dst))
	}
	elem := target.Elem()
	dot.CheckSometimes(elem.Type())
	checkBindSchema(elem.Type())

	return r.check(elem, dst, false, nil)
}

const maxBindErrorBytes = 256 << 10

type bindFailures struct {
	entries map[jsontext.Pointer]validation.Failure
	bytes   int
}

func (f *bindFailures) record(path jsontext.Pointer, failure validation.Failure) {
	if f.entries == nil {
		f.entries = map[jsontext.Pointer]validation.Failure{}
	}
	if _, exists := f.entries[path]; exists {
		f.entries[path] = failure
		return
	}
	if len(f.entries) > 0 && f.bytes >= maxBindErrorBytes {
		return
	}
	f.entries[path] = failure
	f.bytes += len(path)*2 + 32
}

// A binder decodes input into a struct. A value it can't store fails as
// the rule its field's type stands for, such as integer for an int, so the
// form's messages apply to it.
type binder struct {
	files            map[jsontext.Pointer][]*Upload
	mixed            map[jsontext.Pointer]bool
	failed           *bindFailures
	numberText       map[jsontext.Pointer]string
	preserveDefaults bool
	transform        string
	pathBuf          [8]string
	path             []string
}

func (b *binder) push(token string) {
	if b.path == nil {
		b.path = b.pathBuf[:0]
	}
	b.path = append(b.path, token)
}

func (b *binder) pop() {
	b.path = b.path[:len(b.path)-1]
}

func (b *binder) pointer() jsontext.Pointer {
	switch len(b.path) {
	case 0:
		return ""
	case 1:
		s := b.path[0]
		if !strings.ContainsAny(s, "~/") {
			return jsontext.Pointer("/" + s)
		}
	case 2:
		s0, s1 := b.path[0], b.path[1]
		if !strings.ContainsAny(s0, "~/") && !strings.ContainsAny(s1, "~/") {
			return jsontext.Pointer("/" + s0 + "/" + s1)
		}
	}
	return pointerOf(b.path)
}

// mixedInput stands in for input at a path where uploads meet other input,
// which fails every field's type check.
type mixedInput struct{}

var (
	fileType        = reflect.TypeFor[*Upload]()
	filesType       = reflect.TypeFor[[]*Upload]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
	timeType        = reflect.TypeFor[time.Time]()
	dateType        = reflect.TypeFor[date.Date]()
	addrType        = reflect.TypeFor[netip.Addr]()
	decimalType     = reflect.TypeFor[numeric.Decimal]()
)

// textOf returns the text of a form's value or of a JSON string or number,
// which a field that decodes text, such as a numeric.Decimal, reads.
func textOf(value any) (string, bool) {
	switch value.(type) {
	case string, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, numeric.Decimal:
		return (validation.Field{Value: value}).String(), true
	}

	return "", false
}

var bindSchemaValid sync.Map // reflect.Type -> struct{}

// checkBindSchema panics when t (or any bindable field reachable from it)
// uses a Go type that HTTP request binding can never decode into, such as a
// non-empty interface, func, chan, complex number, uintptr, or unsafe.Pointer.
func checkBindSchema(t reflect.Type) {
	if _, ok := bindSchemaValid.Load(t); ok {
		return
	}
	checkBindType(t, "", nil, map[reflect.Type]bool{})
	bindSchemaValid.Store(t, struct{}{})
}

func checkBindType(t reflect.Type, fieldName string, owner reflect.Type, seen map[reflect.Type]bool) {
	if t == nil || t == fileType || t == filesType {
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if dot.Sometimes(t) {
		checkBindType(t.Field(0).Type, fieldName, owner, seen)
		return
	}
	if decodesText(t) || seen[t] {
		return
	}
	seen[t] = true

	switch t.Kind() {
	case reflect.Interface:
		if t.NumMethod() > 0 {
			if owner != nil {
				panic(fmt.Sprintf("web: field %s on %s has unbindable non-empty interface type %s; tag it json:\"-\", unexport it, or use a concrete type", fieldName, owner, t))
			}
			panic(fmt.Sprintf("web: cannot bind request input into non-empty interface type %s; use a concrete type", t))
		}
	case reflect.Func, reflect.Chan, reflect.Complex64, reflect.Complex128, reflect.Uintptr, reflect.UnsafePointer:
		if owner != nil {
			panic(fmt.Sprintf("web: field %s on %s has unbindable type %s; tag it json:\"-\", unexport it, or use a supported type", fieldName, owner, t))
		}
		panic(fmt.Sprintf("web: cannot bind request input into type %s; use a supported type", t))
	case reflect.Slice, reflect.Array:
		checkBindType(t.Elem(), fieldName, owner, seen)
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			checkBindType(t.Elem(), fieldName, owner, seen)
		}
	case reflect.Struct:
		for _, field := range dot.Fields(t) {
			if tag := field.Tag.Get("transform"); tag != "" {
				if !dot.ValidTransform(tag) {
					panic(fmt.Sprintf("web: field %s on %s has unknown transform %q; use \"lowercase\" or \"uppercase\"", field.Name, t, tag))
				}
				if !isTransformableStringType(field.Type, map[reflect.Type]bool{}) {
					panic(fmt.Sprintf("web: field %s on %s has transform %q, which only supports string fields (or pointers, Sometimes, slices, arrays, or maps of strings), not %s", field.Name, t, tag, field.Type))
				}
			}
			checkBindType(field.Type, field.Name, t, seen)
		}
	}
}

func isTransformableStringType(t reflect.Type, seen map[reflect.Type]bool) bool {
	for t != nil {
		if seen[t] {
			return false
		}
		seen[t] = true
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
			continue
		}
		if dot.Sometimes(t) {
			t = t.Field(0).Type
			continue
		}
		break
	}
	if t == nil || decodesText(t) {
		return false
	}

	switch t.Kind() {
	case reflect.String:
		return true
	case reflect.Slice, reflect.Array:
		return isTransformableStringType(t.Elem(), seen)
	case reflect.Map:
		return t.Key().Kind() == reflect.String && isTransformableStringType(t.Elem(), seen)
	default:
		return false
	}
}

type bindFieldMeta struct {
	name      string
	index     []int
	transform string
	sometimes bool
}

var bindStructCache sync.Map // reflect.Type -> []bindFieldMeta

func bindFieldsFor(t reflect.Type) []bindFieldMeta {
	if v, ok := bindStructCache.Load(t); ok {
		return v.([]bindFieldMeta)
	}
	fields := dot.Fields(t)
	metas := make([]bindFieldMeta, len(fields))
	for i, f := range fields {
		metas[i] = bindFieldMeta{
			name:      f.Name,
			index:     f.Index,
			transform: f.Tag.Get("transform"),
			sometimes: dot.Sometimes(f.Type),
		}
	}
	actual, _ := bindStructCache.LoadOrStore(t, metas)

	return actual.([]bindFieldMeta)
}

func (b *binder) fail(rule string) {
	b.failed.record(b.pointer(), validation.Failure{Rule: rule})
}

func (b *binder) decode(target reflect.Value, value any) {
	t := target.Type()
	if dot.Sometimes(t) {
		panic(fmt.Sprintf("validation: %s can only be used as a direct struct field", t))
	}
	var ptr jsontext.Pointer
	if len(b.files) > 0 || len(b.mixed) > 0 {
		ptr = b.pointer()
	}
	if len(b.mixed) > 0 && b.mixed[ptr] {
		value = mixedInput{}
	}
	var files []*Upload
	if len(b.files) > 0 {
		files = b.files[ptr]
	}
	if t == fileType || t == filesType {
		b.decodeUploads(target, value, files)
		return
	}

	// A file where a value belongs fails the type checks below.
	if value == nil && len(files) > 0 {
		value = files[0]
	}

	if value == nil || b.preserveDefaults && isBlankString(value) {
		if isPlainStruct(t) {
			b.decodeStruct(target, nil)
		} else if !b.preserveDefaults {
			target.SetZero()
		}
		return
	}

	if decodesText(t) {
		b.decodeText(target, value, ptr)
		return
	}

	switch target.Kind() {
	case reflect.Pointer:
		if b.preserveDefaults && !target.IsNil() && isPlainStruct(t.Elem()) {
			cloned := reflect.New(t.Elem())
			cloned.Elem().Set(target.Elem())
			target.Set(cloned)
		} else {
			target.Set(reflect.New(t.Elem()))
		}
		b.decode(target.Elem(), value)
	case reflect.Interface:
		switch _, mixed := value.(mixedInput); {
		case mixed:
			b.fail("invalid")
		case target.NumMethod() == 0:
			if len(b.files) > 0 {
				target.Set(reflect.ValueOf(b.uploaded(value, ptr)))
			} else {
				target.Set(reflect.ValueOf(value))
			}
		default:
			if !b.preserveDefaults {
				target.SetZero()
			}
			b.fail("invalid")
		}
	case reflect.String:
		if text, ok := value.(string); ok {
			if b.transform != "" {
				text = dot.ApplyTransform(text, b.transform)
			}
			target.SetString(text)
		} else {
			b.fail("string")
		}
	case reflect.Bool:
		if truth, ok := scalar.ParseBool(value); ok {
			target.SetBool(truth)
		} else {
			b.fail("boolean")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		number, ok := scalar.ParseInt(value, b.numberTextAt(ptr))
		if ok && !target.OverflowInt(number) {
			target.SetInt(number)
		} else {
			b.fail("integer")
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		number, negative, ok := scalar.ParseUint(value, b.numberTextAt(ptr))
		switch {
		case negative:
			b.failed.record(b.pointer(), validation.Failure{Rule: "min", Replace: map[string]string{"min": "0"}})
		case ok && !target.OverflowUint(number):
			target.SetUint(number)
		default:
			b.fail("integer")
		}
	case reflect.Float32, reflect.Float64:
		if number, ok := (validation.Field{Value: value}).Number(); ok && !target.OverflowFloat(number) {
			target.SetFloat(number)
		} else {
			b.fail("numeric")
		}
	case reflect.Struct:
		if fields, ok := value.(map[string]any); ok {
			b.decodeStruct(target, fields)
		} else {
			b.fail("array")
		}
	case reflect.Slice:
		keys, items, ok := list(value)
		if !ok {
			b.fail("list")
			return
		}
		target.Set(reflect.MakeSlice(t, len(items), len(items)))
		prevPreserve := b.preserveDefaults
		b.preserveDefaults = false
		for i, item := range items {
			b.push(keys[i])
			b.decodeItem(target.Index(i), item)
			b.pop()
		}
		b.preserveDefaults = prevPreserve
	case reflect.Array:
		keys, items, ok := list(value)
		if !ok {
			b.fail("list")
			return
		}
		if len(items) > target.Len() {
			b.failed.record(b.pointer(), validation.Failure{
				Rule:    "max",
				Replace: map[string]string{"max": strconv.Itoa(target.Len())},
			})
			return
		}
		prevPreserve := b.preserveDefaults
		b.preserveDefaults = false
		for i, item := range items {
			target.Index(i).SetZero()
			b.push(keys[i])
			b.decodeItem(target.Index(i), item)
			b.pop()
		}
		b.preserveDefaults = prevPreserve
		for i := len(items); i < target.Len(); i++ {
			target.Index(i).SetZero()
		}
		if len(items) < target.Len() && holdsValue(t.Elem()) && !isPlainStruct(t.Elem()) {
			b.failMissingArraySlots(keys, target.Len())
		}
	case reflect.Map:
		fields, ok := value.(map[string]any)
		if !ok || t.Key().Kind() != reflect.String {
			b.fail("array")
			return
		}
		target.Set(reflect.MakeMapWithSize(t, len(fields)))
		prevPreserve := b.preserveDefaults
		b.preserveDefaults = false
		for key, item := range fields {
			element := reflect.New(t.Elem()).Elem()
			b.push(key)
			b.decodeItem(element, item)
			b.pop()
			target.SetMapIndex(reflect.ValueOf(key).Convert(t.Key()), element)
		}
		b.preserveDefaults = prevPreserve
	default:
		if !b.preserveDefaults {
			target.SetZero()
		}
		b.fail("invalid")
	}
}

// decodeUploads decodes the uploads at path into a field for one upload or
// a list of them.
func (b *binder) decodeUploads(target reflect.Value, value any, files []*Upload) {
	switch {
	case value != nil, target.Type() == fileType && len(files) > 1:
		// Validation sees several uploads as a list, so a field for one
		// would hold an upload no rule measured.
		b.fail("file")
	case target.Type() == filesType:
		target.Set(reflect.ValueOf(files))
	case len(files) > 0:
		target.Set(reflect.ValueOf(files[0]))
	case !b.preserveDefaults:
		target.SetZero()
	}
}

// decodeText decodes value into a field that reads text: a time, a date,
// or an [encoding.TextUnmarshaler].
func (b *binder) decodeText(target reflect.Value, value any, ptr jsontext.Pointer) {
	switch target.Type() {
	case timeType:
		if parsed, ok := datetime.Time(stringOf(value)); ok {
			target.Set(reflect.ValueOf(parsed))
		} else {
			b.fail("date")
		}
		return
	case dateType:
		if parsed, ok := datetime.Date(stringOf(value)); ok {
			target.Set(reflect.ValueOf(date.Of(parsed)))
		} else {
			b.fail("date")
		}
		return
	}

	text, ok := textOf(value)
	if _, number := value.(float64); number {
		text = cmp.Or(b.numberTextAt(ptr), text)
	}
	// Unmarshal into a fresh value: UnmarshalText may reuse or leave half
	// written the memory of the value it replaces, such as a big.Int's
	// digits, and that value can be a default QueryInto restores.
	fresh := reflect.New(target.Type())
	if ok && fresh.Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text)) == nil {
		target.Set(fresh.Elem())
	} else {
		rule := "invalid"
		switch target.Type() {
		case addrType:
			rule = "ip"
		case decimalType:
			rule = "numeric"
		}
		b.fail(rule)
	}
}

// numberTextAt returns the JSON text of the number at ptr, or "" when the
// input didn't send one there. ptr is "" when decode didn't need it yet.
func (b *binder) numberTextAt(ptr jsontext.Pointer) string {
	if len(b.numberText) == 0 {
		return ""
	}
	if ptr == "" {
		ptr = b.pointer()
	}

	return b.numberText[ptr]
}

func stringOf(value any) string {
	text, _ := value.(string)

	return text
}

func isBlankString(value any) bool {
	text, ok := value.(string)

	return ok && strings.TrimSpace(text) == ""
}

// uploaded returns value with the uploads at and beneath path in place of
// the nulls that shaped holds their places with, as validation sees them.
func (b *binder) uploaded(value any, path jsontext.Pointer) any {
	if files := b.files[path]; len(files) == 1 {
		return files[0]
	} else if len(files) > 1 {
		list := make([]any, len(files))
		for i, file := range files {
			list[i] = file
		}
		return list
	}

	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			value[key] = b.uploaded(item, path.AppendToken(key))
		}
	case []any:
		for i, item := range value {
			value[i] = b.uploaded(item, path.AppendToken(strconv.Itoa(i)))
		}
	}

	return value
}

// decodeItem decodes an item of a list or map, or the value of a
// [validation.Sometimes] the input sends. Rules skip a null, so one that a
// non-nilable value type (such as int64, Address, or [3]int) would hold as its
// zero value fails as required instead. Pointers, interfaces, slices, and maps
// hold null as nil.
func (b *binder) decodeItem(target reflect.Value, item any) {
	if item == nil && (len(b.files) == 0 || len(b.files[b.pointer()]) == 0) {
		if holdsValue(target.Type()) {
			if !b.preserveDefaults {
				target.SetZero()
			}
			b.fail("required")
			return
		}
		target.SetZero()
		return
	}
	b.decode(target, item)
}

func holdsValue(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
		return false
	}

	return true
}

func isPlainStruct(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && !dot.Sometimes(t) && !decodesText(t)
}

// decodesText reports whether a field of type t reads its input as text: a
// time, a date, a decimal, or another [encoding.TextUnmarshaler].
func decodesText(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(textUnmarshaler)
}

// decodeStruct decodes fields into the fields of target that input names.
// The structs it embeds by pointer are made only for input that has fields.
func (b *binder) decodeStruct(target reflect.Value, fields map[string]any) {
	var cloned map[uintptr]bool
	if b.preserveDefaults && fields != nil {
		cloned = map[uintptr]bool{}
	}
	prevTransform := b.transform
	for _, fm := range bindFieldsFor(target.Type()) {
		var field reflect.Value
		if len(fm.index) == 1 {
			field = target.Field(fm.index[0])
		} else {
			var ok bool
			field, ok = fieldAt(target, fm.index, fields != nil, cloned)
			if !ok {
				continue
			}
		}
		value, present := fields[fm.name]
		b.push(fm.name)
		b.transform = fm.transform
		if fm.sometimes {
			b.decodeSometimes(field, value, present)
		} else {
			b.decode(field, value)
		}
		b.pop()
	}
	b.transform = prevTransform
}

func (b *binder) decodeSometimes(field reflect.Value, value any, present bool) {
	var childFiles []*Upload
	if len(b.files) > 0 {
		childFiles = b.files[b.pointer()]
	}
	if !present && len(childFiles) == 0 {
		if !b.preserveDefaults {
			field.SetZero()
		}
		return
	}
	if b.preserveDefaults && len(childFiles) == 0 && isBlankString(value) {
		return
	}
	presentField := field.Field(1)
	if b.preserveDefaults && !presentField.Bool() {
		field.Field(0).SetZero()
	}
	presentField.SetBool(true)
	b.decodeItem(field.Field(0), value)
}

func (b *binder) failMissingArraySlots(keys []string, length int) {
	used := make(map[string]bool, length)
	for _, k := range keys {
		used[k] = true
	}
	nextUnused := 0
	for i := len(keys); i < length; i++ {
		key := strconv.Itoa(i)
		if used[key] {
			for used[strconv.Itoa(nextUnused)] {
				nextUnused++
			}
			key = strconv.Itoa(nextUnused)
			nextUnused++
		}
		used[key] = true
		b.push(key)
		b.fail("required")
		b.pop()
	}
}

// fieldAt returns the field of target at index, making the embedded struct
// pointers on the way when allocate is true, or reporting false at a nil one.
//
// With cloned, which QueryInto's defaults pass, an embedded struct pointer is
// copied before the input changes what it points to, since the caller may
// share it. cloned records the pointers that are already copies.
func fieldAt(target reflect.Value, index []int, allocate bool, cloned map[uintptr]bool) (reflect.Value, bool) {
	for i, at := range index {
		if i > 0 && target.Kind() == reflect.Pointer {
			if target.IsNil() {
				if !allocate {
					return reflect.Value{}, false
				}
				target.Set(reflect.New(target.Type().Elem()))
			} else if cloned != nil && !cloned[target.Pointer()] {
				copied := reflect.New(target.Type().Elem())
				copied.Elem().Set(target.Elem())
				target.Set(copied)
			}
			if cloned != nil {
				cloned[target.Pointer()] = true
			}
			target = target.Elem()
		}
		target = target.Field(at)
	}

	return target, true
}

// shaped returns data with an entry at each step of a file's path that the
// text input leaves out, so a list, map, or struct that holds only files,
// such as photos.0.file or docs[a.b], has an item to bind each file into.
//
// It also returns the paths where uploads meet other input: text at an
// upload's path or on the way to it, as with avatar=x beside an avatar
// upload, or uploads beneath another upload, as with photos[0] beside
// photos. Validation sees the uploads there, so the input fits no field.
func shaped(data map[string]any, files map[jsontext.Pointer][]*Upload) (map[string]any, map[jsontext.Pointer]bool) {
	if len(files) == 0 {
		return data, nil
	}
	mixed := map[jsontext.Pointer]bool{}
	var place func(node any, at jsontext.Pointer, steps []string) any
	place = func(node any, at jsontext.Pointer, steps []string) any {
		if len(steps) == 0 {
			if node != nil {
				mixed[at] = true
			}
			return node
		}
		if len(files[at]) > 0 {
			mixed[at] = true
		}

		key, rest := steps[0], steps[1:]
		child := at.AppendToken(key)
		switch current := node.(type) {
		case nil:
			return map[string]any{key: place(nil, child, rest)}
		case map[string]any:
			current[key] = place(current[key], child, rest)
			return current
		case []any:
			if index, ok := parseIndex(key); ok && index < len(current) {
				current[index] = place(current[index], child, rest)
				return current
			}
			fields := make(map[string]any, len(current)+1)
			for i, item := range current {
				fields[strconv.Itoa(i)] = item
			}
			fields[key] = place(nil, child, rest)
			return fields
		default:
			mixed[at] = true
			return node
		}
	}

	data = dot.Clone(data)
	for _, key := range slices.Sorted(maps.Keys(files)) {
		data = place(data, "", slices.Collect(key.Tokens())).(map[string]any)
	}

	return data, mixed
}

// parseIndex parses a canonical non-negative base-10 integer index, rejecting
// leading zeros, signs, and negative numbers.
func parseIndex(s string) (int, bool) {
	n, err := strconv.Atoi(s)

	return n, err == nil && n >= 0 && strconv.Itoa(n) == s
}

// list returns value as a list, with the key of each item in the input. A
// form sends items[0], items[1] as a map keyed by index, which is a list in
// everything but shape, and its keys name the rows the form has.
func list(value any) (keys []string, items []any, ok bool) {
	switch value := value.(type) {
	case []any:
		for i := range value {
			keys = append(keys, strconv.Itoa(i))
		}
		return keys, value, true
	case map[string]any:
		indexes := map[string]int{}
		for key := range value {
			index, ok := parseIndex(key)
			if !ok {
				return nil, nil, false
			}
			keys, indexes[key] = append(keys, key), index
		}
		slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(indexes[a], indexes[b]) })

		for _, key := range keys {
			items = append(items, value[key])
		}
		return keys, items, true
	}

	return nil, nil, false
}
