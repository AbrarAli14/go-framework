package validation

import (
	"cmp"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/date"
	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/scalar"
	"go.laravel.com/numeric"
)

// Kind classifies a field's value so size rules measure it appropriately:
// character count for [Text], numeric value for [Number], element count for
// [List], and kilobytes for [Upload].
type Kind int

const (
	// Unknown represents a field whose type and value have no size measure, such
	// as a bool.
	Unknown Kind = iota
	// Text represents a string field measured in Unicode characters.
	Text
	// Number represents an integer, float, or [numeric.Decimal] field measured
	// by its numeric value.
	Number
	// List represents a slice, array, or map field measured by its item count.
	List
	// Upload represents an uploaded [File] measured in kilobytes.
	Upload
)

func (k Kind) messageKey() string {
	switch k {
	case Number:
		return "numeric"
	case List:
		return "array"
	case Upload:
		return "file"
	}

	return "string"
}

// Field carries the path, value, and context of a single field being checked
// by a [Rule].
type Field struct {
	// Path is the field's dot-separated path in the input, such as "items.2.sku".
	Path string
	// Value is the field's value: the bound Go value from Input.Target when
	// present and valid, a [File] (or []any of [File]) for uploads, the raw
	// decoded value for any fields, or nil when omitted or null.
	Value any
	// Present reports whether the input included the field, even with a null
	// value. When validating a struct directly without Input.Data, non-Sometimes
	// fields are present and [Sometimes] fields report their Present flag.
	Present bool

	segments   []string
	pointer    jsontext.Pointer
	relPattern string
	stars      []string
	// base holds the exact concrete path segments of the struct instance whose
	// Rules method checks the field (such as ["items", "2"]), or nil for the
	// root form.
	base      []string
	typ       reflect.Type
	transform string
	run       *run
}

// Kind returns the field's [Kind], inferred from the target Go struct field
// type or from f.Value when the target type does not specify one (such as an
// any field).
func (f Field) Kind() Kind {
	if kind := kindOfType(f.typ); kind != Unknown {
		return kind
	}
	if f.Value == nil {
		return Unknown
	}
	if _, ok := f.Value.(File); ok {
		return Upload
	}

	return kindOfType(reflect.TypeOf(f.Value))
}

var (
	stringType          = reflect.TypeFor[string]()
	timeType            = reflect.TypeFor[time.Time]()
	dateType            = reflect.TypeFor[date.Date]()
	decimalType         = reflect.TypeFor[numeric.Decimal]()
	bigIntType          = reflect.TypeFor[big.Int]()
	bigIntPtrType       = reflect.TypeFor[*big.Int]()
	textMarshalerType   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// Type returns the unwrapped target Go type of the field, or nil when
// validating without a struct type or below an interface field.
func (f Field) Type() reflect.Type {
	return f.typ
}

// Bound returns the typed Go value bound into Input.Target for this field when
// Input.Target is set, the field is present and non-null, did not fail binding,
// and has a concrete (non-interface) Go type. Pointers and [Sometimes] wrappers
// are unwrapped.
func (f Field) Bound() (any, bool) {
	if f.run == nil || !f.Present || f.Value == nil {
		return nil, false
	}

	return f.run.boundAt(f.pathSegments(), f.pointer, f.typ)
}

func (r *run) targetValueAt(segments []string) reflect.Value {
	v := r.target
	var dataNode any
	if r.hasData {
		dataNode = r.data
	}
	for _, seg := range segments {
		cur, absentSometimes := unwrapTarget(v)
		if absentSometimes || !cur.IsValid() {
			return reflect.Value{}
		}
		v = targetChild(cur, dataNode, seg)
		if !v.IsValid() {
			return reflect.Value{}
		}
		if r.hasData {
			dataNode, _ = childOf(dataNode, seg)
		}
	}

	return v
}

func (r *run) boundAt(segments []string, ptr jsontext.Pointer, typ reflect.Type) (any, bool) {
	if !r.target.IsValid() || typ == nil || typ.Kind() == reflect.Interface {
		return nil, false
	}
	if ptr == "" && len(segments) > 0 {
		ptr = pointerOf(segments)
	}
	if ptr != "" && r.hasInvalidUnder(ptr) {
		return nil, false
	}

	v := r.targetValueAt(segments)
	cur, absentSometimes := unwrapTarget(v)
	if absentSometimes || !cur.IsValid() || cur.Kind() == reflect.Interface {
		return nil, false
	}

	return cur.Interface(), true
}

func kindOfType(t reflect.Type) Kind {
	if t == nil {
		return Unknown
	}
	if t == decimalType || t == bigIntType || t == bigIntPtrType {
		return Number
	}

	switch t.Kind() {
	case reflect.String:
		return Text
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return Number
	case reflect.Slice, reflect.Array, reflect.Map:
		return List
	}

	return Unknown
}

// String returns the field's value as text: strings verbatim, numbers and
// booleans formatted as text, [encoding.TextMarshaler] values via MarshalText,
// and an empty string for all other types.
func (f Field) String() string {
	switch value := f.Value.(type) {
	case nil:
		return ""
	case string:
		return value
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(value), 'f', -1, 32)
	case int:
		return strconv.FormatInt(int64(value), 10)
	case int8:
		return strconv.FormatInt(int64(value), 10)
	case int16:
		return strconv.FormatInt(int64(value), 10)
	case int32:
		return strconv.FormatInt(int64(value), 10)
	case int64:
		return strconv.FormatInt(value, 10)
	case uint:
		return strconv.FormatUint(uint64(value), 10)
	case uint8:
		return strconv.FormatUint(uint64(value), 10)
	case uint16:
		return strconv.FormatUint(uint64(value), 10)
	case uint32:
		return strconv.FormatUint(uint64(value), 10)
	case uint64:
		return strconv.FormatUint(value, 10)
	case numeric.Decimal:
		return value.String()
	case big.Int:
		return value.String()
	case *big.Int:
		if value != nil {
			return value.String()
		}
		return ""
	case time.Time:
		return value.Format(time.RFC3339Nano)
	case date.Date:
		return value.String()
	case bool:
		return strconv.FormatBool(value)
	}

	rv := reflect.ValueOf(f.Value)
	if tm, ok := textMarshalerOf(rv); ok {
		if text, err := tm.MarshalText(); err == nil {
			return string(text)
		}
	}
	switch {
	case rv.Kind() == reflect.String:
		return rv.String()
	case rv.Kind() == reflect.Bool:
		return strconv.FormatBool(rv.Bool())
	case rv.CanInt():
		return strconv.FormatInt(rv.Int(), 10)
	case rv.CanUint():
		return strconv.FormatUint(rv.Uint(), 10)
	case rv.CanFloat():
		return strconv.FormatFloat(rv.Float(), 'f', -1, rv.Type().Bits())
	}

	return ""
}

// NumberText returns the original spelling of a submitted number when
// available, or [Field.String] otherwise.
func (f Field) NumberText() string {
	if f.run != nil && f.Present && f.Kind() == Number {
		if text, ok := f.run.numbers[f.pointer]; ok {
			return text
		}
		if f.run.hasData {
			if raw, ok := lookupSegments(f.run.data, f.pathSegments()); ok {
				if text, ok := raw.(string); ok {
					return text
				}
			}
		}
	}

	return f.String()
}

// Number parses the field's value as a finite float64 from a numeric value or a
// numeric string such as "42.5". Non-finite floats (NaN, +Inf, -Inf) and
// strings such as "NaN", "Infinity", "1_000", or "0x1p10" return false.
func (f Field) Number() (float64, bool) {
	switch value := f.Value.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return 0, false
		}
		return value, true
	case float32:
		v := float64(value)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case int:
		return float64(value), true
	case int8:
		return float64(value), true
	case int16:
		return float64(value), true
	case int32:
		return float64(value), true
	case int64:
		return float64(value), true
	case uint:
		return float64(value), true
	case uint8:
		return float64(value), true
	case uint16:
		return float64(value), true
	case uint32:
		return float64(value), true
	case uint64:
		return float64(value), true
	case numeric.Decimal:
		return scalar.ParseFloat(value.String())
	case big.Int:
		return scalar.ParseFloat(value.String())
	case *big.Int:
		if value == nil {
			return 0, false
		}
		return scalar.ParseFloat(value.String())
	case string:
		return scalar.ParseFloat(value)
	}

	rv := reflect.ValueOf(f.Value)
	switch {
	case rv.CanInt():
		return float64(rv.Int()), true
	case rv.CanUint():
		return float64(rv.Uint()), true
	case rv.CanFloat():
		v := rv.Float()
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	case rv.Kind() == reflect.String:
		return scalar.ParseFloat(rv.String())
	}

	return 0, false
}

// Size returns the field's size according to its [Kind]: Unicode characters
// for [Text], numeric value for [Number], element count for [List], or
// kilobytes for [Upload]. It returns false when f.Value does not match its
// kind, such as non-numeric text in a number field.
func (f Field) Size() (float64, bool) {
	switch f.Kind() {
	case Text:
		if text, ok := f.Value.(string); ok {
			return float64(utf8.RuneCountInString(text)), true
		}
		if f.Value != nil {
			if rv := reflect.ValueOf(f.Value); rv.Kind() == reflect.String {
				return float64(utf8.RuneCountInString(rv.String())), true
			}
		}
	case Number:
		return f.Number()
	case List:
		switch value := f.Value.(type) {
		case nil:
			return 0, false
		case []any:
			return float64(len(value)), true
		case map[string]any:
			return float64(len(value)), true
		default:
			rv := reflect.ValueOf(value)
			switch rv.Kind() {
			case reflect.Slice, reflect.Array, reflect.Map:
				return float64(rv.Len()), true
			}
		}
	case Upload:
		if file, ok := f.File(); ok {
			return float64(file.Size()) / 1024, true
		}
	}

	return 0, false
}

// File returns the uploaded [File] held by the field and reports whether
// f.Value is a File.
func (f Field) File() (File, bool) {
	file, ok := f.Value.(File)

	return file, ok
}

// Empty reports whether the field is missing, null, whitespace-only text, or
// an empty slice or map. Zero numbers and false booleans are not empty.
func (f Field) Empty() bool {
	switch value := f.Value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(value) == ""
	case []any:
		return len(value) == 0
	case map[string]any:
		return len(value) == 0
	}

	rv := reflect.ValueOf(f.Value)
	switch rv.Kind() {
	case reflect.String:
		return strings.TrimSpace(rv.String()) == ""
	case reflect.Slice, reflect.Map:
		return rv.Len() == 0
	}

	return false
}

// Items returns the child fields of a list or map field in order. For a
// fixed-size array field whose input is a list or index map with fewer items
// than the array's length, Items also includes the unsubmitted slots with
// Present false and Value nil.
func (f Field) Items() []Field {
	place, _ := walk(f.typ, "*")
	baseSegs := f.pathSegments()
	basePtr := f.pointer
	if basePtr == "" && len(baseSegs) > 0 {
		basePtr = pointerOf(baseSegs)
	}
	item := func(key string) Field {
		return Field{
			Path:       f.Path + "." + key,
			segments:   append(baseSegs[:len(baseSegs):len(baseSegs)], key),
			pointer:    basePtr.AppendToken(key),
			relPattern: f.relPattern + ".*",
			stars:      append(f.stars[:len(f.stars):len(f.stars)], key),
			base:       f.base,
			typ:        place.typ,
			run:        f.run,
		}
	}

	if f.run != nil && f.run.hasData {
		dataNode, dataPresent := lookupSegments(f.run.data, baseSegs)
		if dataPresent && dataNode != nil && !isBlank(dataNode) {
			keys := f.arraySlots(dataNode, keysOf(dataNode))
			curTarget, _ := unwrapTarget(f.run.targetValueAt(baseSegs))
			items := make([]Field, len(keys))
			for i, key := range keys {
				childData, present := childOf(dataNode, key)
				items[i] = item(key)
				items[i].Value, items[i].Present, _ = f.run.leafValue(items[i].pointer, childData, itemTarget(curTarget, dataNode, keys, i), present, false)
			}
			return items
		}
	}

	if keys := keysOf(f.Value); keys != nil || isListNode(f.Value) {
		keys = f.arraySlots(f.Value, keys)
		items := make([]Field, len(keys))
		for i, key := range keys {
			items[i] = item(key)
			items[i].Value, items[i].Present = childOf(f.Value, key)
		}
		return items
	}

	if f.Value == nil {
		return nil
	}
	rv := reflect.ValueOf(f.Value)
	keys := targetKeys(rv)
	if len(keys) == 0 {
		return nil
	}
	items := make([]Field, len(keys))
	for i, key := range keys {
		cur, absentSometimes := unwrapTarget(targetChild(rv, nil, key))
		items[i] = item(key)
		items[i].Present = !absentSometimes
		if !absentSometimes && cur.IsValid() {
			items[i].Value = directTargetValue(cur)
		}
	}

	return items
}

// arraySlots returns keys followed by the keys of a fixed-size array field's
// unsubmitted slots, when node is a list or index map shorter than the array.
func (f Field) arraySlots(node any, keys []string) []string {
	if f.typ != nil && f.typ.Kind() == reflect.Array && isListNode(node) && len(keys) < f.typ.Len() && allIndexKeys(keys) {
		return arrayKeys(keys, f.typ.Len())
	}

	return keys
}

// Other looks up a sibling field relative to the struct whose Rules method is
// currently running, such as a field used for comparison. Inside an OrderItem's
// own Rules method at "items.2.price", Other("cost") resolves to "items.2.cost".
func (f Field) Other(path string) Field {
	segments := strings.Split(path, ".")
	concrete := make([]string, 0, len(f.base)+len(segments))
	concrete = append(concrete, f.base...)
	concrete = append(concrete, segments...)
	ptr := pointerOf(concrete)

	other := Field{
		Path:       strings.Join(concrete, "."),
		segments:   concrete,
		pointer:    ptr,
		relPattern: path,
		stars:      f.stars,
		base:       f.base,
		run:        f.run,
	}
	if f.run != nil {
		place, _ := walkSegments(f.run.root, concrete, false)
		other.typ = place.typ
		if !f.run.hasData {
			other.Value, other.Present, _ = f.run.inspectTarget(concrete)
			return other
		}

		dataVal, present := lookupSegments(f.run.data, concrete)
		targetVal := f.run.targetValueAt(concrete)
		other.Value, other.Present, _ = f.run.leafValue(ptr, dataVal, targetVal, present, false)
		fromData := other.Present
		if (!other.Present || other.Value == nil) && f.run.defaultsFromTarget {
			if defVal, ok := f.run.targetDefaultAt(concrete); ok {
				other.Value, other.Present = defVal, true
				fromData = false
			}
		}
		if oc := f.run.omittedCheck; oc != nil {
			oc.called = true
			if fromData || (other.Present && !isBlank(other.Value)) {
				oc.anyFound = true
			}
			if fromData && !slices.Contains(oc.submitted, other.Path) {
				oc.submitted = append(oc.submitted, other.Path)
			}
		}
		if reads := f.run.ruleOtherReads; reads != nil && !slices.Contains(*reads, other.Path) {
			*reads = append(*reads, other.Path)
		}
	}

	return other
}

// Confirmation returns the sibling confirmation field (<name>_confirmation)
// checked by [go.laravel.com/validation/rule.Confirmed]. When the confirmation
// field is not declared on the target struct, it applies this field's
// transform tag so transformed fields match confirmations submitted with the
// original casing.
func (f Field) Confirmation() Field {
	other := f.Other(f.Name() + "_confirmation")
	if f.transform != "" && other.Present && other.typ == nil {
		if f.run != nil {
			key := confirmTransformKey{pointer: other.pointer, transform: f.transform, typ: f.typ}
			if cached, ok := f.run.transformedConfirmations[key]; ok {
				other.Value = cached
				return other
			}
			transformed := transformValueForType(other.Value, f.typ, f.transform)
			if f.run.transformedConfirmations == nil {
				f.run.transformedConfirmations = map[confirmTransformKey]any{}
			}
			f.run.transformedConfirmations[key] = transformed
			other.Value = transformed
		} else {
			other.Value = transformValueForType(other.Value, f.typ, f.transform)
		}
	}

	return other
}

// transformValueForType applies tag only to values whose shape matches t, so
// a mismatched confirmation payload (such as a nested object for a string
// field) is left untouched in O(1).
func transformValueForType(value any, t reflect.Type, tag string) any {
	if value == nil || tag == "" || t == nil {
		return value
	}
	t = unwrap(t)

	switch t.Kind() {
	case reflect.String:
		if text, ok := value.(string); ok {
			return dot.ApplyTransform(text, tag)
		}
		return value
	case reflect.Slice, reflect.Array:
		switch v := value.(type) {
		case []any:
			out := make([]any, len(v))
			for i, item := range v {
				out[i] = transformValueForType(item, t.Elem(), tag)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(v))
			for k, item := range v {
				out[k] = transformValueForType(item, t.Elem(), tag)
			}
			return out
		}
		return value
	case reflect.Map:
		if v, ok := value.(map[string]any); ok && t.Key().Kind() == reflect.String {
			out := make(map[string]any, len(v))
			for k, item := range v {
				out[k] = transformValueForType(item, t.Elem(), tag)
			}
			return out
		}
		return value
	default:
		return value
	}
}

// Input returns the full input map, including uploaded files at their dot
// paths, so a rule can inspect fields outside the current nested struct (such
// as a top-level currency from inside an OrderItem rule).
func (f Field) Input() map[string]any {
	if f.run == nil {
		return nil
	}

	return f.run.data
}

// Name returns the field's path relative to the struct whose Rules method is
// checking it, matching the path format used by [Field.Other]. For example, a
// rule on an OrderItem at "items.2.quantity" sees "quantity".
func (f Field) Name() string {
	return cmp.Or(f.relPattern, f.Path)
}

func (f Field) pathSegments() []string {
	if len(f.segments) > 0 {
		return f.segments
	}
	if f.Path == "" {
		return nil
	}

	return strings.Split(f.Path, ".")
}

// Repeated reports whether another field matched by the same wildcard rule
// holds the same value, such as another entry of a slice validated with
// rule.Each(rule.Distinct). Inside a nested struct's Rules method, comparisons
// stay within that struct instance (so a track's artists compare only against
// that track's artists). Concrete Go types compare by their canonical bound
// values, while untyped any values compare structurally.
func (f Field) Repeated() bool {
	if f.run == nil {
		return false
	}

	var base jsontext.Pointer
	if len(f.base) > 0 {
		base = pointerOf(f.base)
	}
	pattern := f.relPattern

	key := repeatKey{base: base, pattern: pattern}
	if f.run.counts == nil {
		f.run.counts = map[repeatKey]map[any]int{}
	}
	counts, ok := f.run.counts[key]
	if !ok {
		counts = map[any]int{}
		for _, found := range f.run.expand(f.base, pattern) {
			if f.run.hasInvalidUnder(found.pointer) {
				continue
			}
			val := found.value
			if isBlank(val) && f.run.defaultsFromTarget {
				if defVal, ok := f.run.targetDefaultAt(found.segments); ok {
					val = defVal
				}
			}
			counts[f.run.samenessKey(found.segments, val, f.typ)]++
		}
		f.run.counts[key] = counts
	}

	segs := f.pathSegments()
	if f.run.hasInvalidUnder(pointerOf(segs)) {
		return false
	}

	return counts[f.run.samenessKey(segs, f.Value, f.typ)] > 1
}

// hasInvalidUnder reports whether ptr, any ancestor of ptr, or any descendant
// under ptr failed binding, so unbound or partially unbound values are not
// treated as cleanly bound or hashed for distinctness.
func (r *run) hasInvalidUnder(ptr jsontext.Pointer) bool {
	if len(r.invalidInputs) == 0 {
		return false
	}
	if _, invalid := r.invalidInputs[ptr]; invalid {
		return true
	}
	s := string(ptr)
	prefix := s + "/"
	for p := range r.invalidInputs {
		ps := string(p)
		if strings.HasPrefix(ps, prefix) || (ps != "" && strings.HasPrefix(s, ps+"/")) {
			return true
		}
	}

	return false
}

type comparableBound struct {
	typ reflect.Type
	val any
}

// samenessKey returns a comparable key that two values share when Repeated
// counts them as the same. Concrete Go field types compare by their bound
// values on Target; untyped any and plain string fields compare via sameness.
func (r *run) samenessKey(segments []string, value any, typ reflect.Type) any {
	if typ != nil && typ.Kind() != reflect.Interface && typ != stringType {
		ptr := pointerOf(segments)
		if bound, ok := r.boundAt(segments, ptr, typ); ok {
			if key, ok := boundSamenessKey(bound); ok {
				return key
			}
		}
	}
	if value == nil {
		return "="
	}

	return sameness(value)
}

func boundSamenessKey(bound any) (any, bool) {
	if key, ok := canonicalKey(bound); ok {
		return key, true
	}
	rv := reflect.ValueOf(bound)
	if rv.IsValid() && isSafelyComparableType(rv.Type()) {
		return comparableBound{typ: rv.Type(), val: bound}, true
	}

	return nil, false
}

func canonicalKey(bound any) (string, bool) {
	var b strings.Builder
	if !writeCanonicalKey(&b, reflect.ValueOf(bound), map[uintptr]bool{}) {
		return "", false
	}

	return b.String(), true
}

func writeCanonicalKey(b *strings.Builder, rv reflect.Value, seen map[uintptr]bool) bool {
	if !rv.IsValid() {
		b.WriteString("nil;")
		return true
	}

	for {
		switch rv.Kind() {
		case reflect.Pointer:
			if rv.IsNil() {
				b.WriteString("nil;")
				return true
			}
			ptr := rv.Pointer()
			if seen[ptr] {
				b.WriteString("cycle;")
				return true
			}
			seen[ptr] = true
			defer delete(seen, ptr)
			rv = rv.Elem()
			continue
		case reflect.Interface:
			if rv.IsNil() {
				b.WriteString("nil;")
				return true
			}
			rv = rv.Elem()
			continue
		}
		break
	}

	if dot.Sometimes(rv.Type()) {
		if !rv.Field(1).Bool() {
			b.WriteString("absent;")
			return true
		}
		b.WriteString("present(")
		if !writeCanonicalKey(b, rv.Field(0), seen) {
			return false
		}
		b.WriteString(");")
		return true
	}

	if rv.CanInterface() {
		switch v := rv.Interface().(type) {
		case time.Time:
			b.WriteString("T:")
			b.WriteString(v.UTC().Format(time.RFC3339Nano))
			b.WriteByte(';')
			return true
		case numeric.Decimal:
			b.WriteString("N:")
			if rat, ok := scalar.ParseRat(v.String()); ok {
				b.WriteString(rat.RatString())
			} else {
				b.WriteString(v.String())
			}
			b.WriteByte(';')
			return true
		case big.Int:
			b.WriteString("N:")
			b.WriteString(v.String())
			b.WriteString("/1;")
			return true
		}
		if tm, ok := textMarshalerOf(rv); ok {
			if text, err := tm.MarshalText(); err == nil {
				writeTagged(b, 'M', string(text))
				return true
			}
		}
	} else if t := rv.Type(); t == timeType || t == decimalType || t == bigIntType || t.Implements(textMarshalerType) || reflect.PointerTo(t).Implements(textMarshalerType) {
		if rv.IsZero() {
			b.WriteString("zero;")
			return true
		}
		return false
	}

	switch rv.Kind() {
	case reflect.Bool:
		b.WriteString("B:")
		b.WriteString(strconv.FormatBool(rv.Bool()))
		b.WriteByte(';')
	case reflect.String:
		writeTagged(b, 'S', rv.String())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.WriteString("N:")
		b.WriteString(strconv.FormatInt(rv.Int(), 10))
		b.WriteString("/1;")
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString("N:")
		b.WriteString(strconv.FormatUint(rv.Uint(), 10))
		b.WriteString("/1;")
	case reflect.Float32, reflect.Float64:
		text := strconv.FormatFloat(rv.Float(), 'g', -1, rv.Type().Bits())
		if rat, ok := scalar.ParseRat(text); ok {
			b.WriteString("N:")
			b.WriteString(rat.RatString())
			b.WriteByte(';')
		} else {
			writeTagged(b, 'F', text)
		}
	case reflect.Slice:
		if rv.IsNil() {
			b.WriteString("nil;")
			return true
		}
		return writeSequenceKey(b, rv, seen)
	case reflect.Array:
		return writeSequenceKey(b, rv, seen)
	case reflect.Map:
		if rv.IsNil() {
			b.WriteString("nil;")
			return true
		}
		type entry struct {
			key   string
			value reflect.Value
		}
		entries := make([]entry, 0, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			var kb strings.Builder
			if !writeCanonicalKey(&kb, iter.Key(), seen) {
				return false
			}
			entries = append(entries, entry{key: kb.String(), value: iter.Value()})
		}
		slices.SortFunc(entries, func(a, c entry) int { return strings.Compare(a.key, c.key) })
		b.WriteString("D:")
		b.WriteString(strconv.Itoa(len(entries)))
		b.WriteString(":{")
		for _, e := range entries {
			b.WriteString(e.key)
			b.WriteByte('=')
			if !writeCanonicalKey(b, e.value, seen) {
				return false
			}
		}
		b.WriteString("};")
	case reflect.Struct:
		t := rv.Type()
		b.WriteString("O:{")
		for i := range t.NumField() {
			f := t.Field(i)
			if f.Name == "_" {
				continue
			}
			writeTagged(b, 'K', strconv.Itoa(i)+":"+f.Name)
			b.WriteByte('=')
			if !writeCanonicalKey(b, rv.Field(i), seen) {
				return false
			}
		}
		b.WriteString("};")
	default:
		if rv.IsZero() {
			b.WriteString("zero;")
			return true
		}
		return false
	}

	return true
}

// isSafelyComparableType reports whether values of type t can be used as map
// keys without panicking or comparing by pointer/time-location/decimal-scale
// identity.
func isSafelyComparableType(t reflect.Type) bool {
	if t == timeType || t == decimalType {
		return false
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.Chan, reflect.UnsafePointer:
		return true
	case reflect.Array:
		return isSafelyComparableType(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if !isSafelyComparableType(t.Field(i).Type) {
				return false
			}
		}
		return true
	}

	return false
}

func writeSequenceKey(b *strings.Builder, rv reflect.Value, seen map[uintptr]bool) bool {
	b.WriteString("L:")
	b.WriteString(strconv.Itoa(rv.Len()))
	b.WriteString(":[")
	for i := range rv.Len() {
		if !writeCanonicalKey(b, rv.Index(i), seen) {
			return false
		}
	}
	b.WriteString("];")

	return true
}

func writeTagged(b *strings.Builder, tag byte, s string) {
	b.WriteByte(tag)
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	b.WriteString(s)
	b.WriteByte(';')
}

func textMarshalerOf(rv reflect.Value) (encoding.TextMarshaler, bool) {
	if !rv.IsValid() || !rv.CanInterface() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
		return nil, false
	}
	if tm, ok := rv.Interface().(encoding.TextMarshaler); ok {
		return tm, true
	}
	if rv.CanAddr() && rv.Addr().CanInterface() {
		if tm, ok := rv.Addr().Interface().(encoding.TextMarshaler); ok {
			return tm, true
		}
	}
	if reflect.PointerTo(rv.Type()).Implements(textMarshalerType) {
		cp := reflect.New(rv.Type())
		cp.Elem().Set(rv)
		return cp.Interface().(encoding.TextMarshaler), true
	}

	return nil, false
}

// sameness returns a key that two values share when Repeated counts them as
// the same.
func sameness(value any) string {
	switch v := value.(type) {
	case time.Time:
		return "T:" + v.UTC().Format(time.RFC3339Nano) + ";"
	case date.Date:
		return "D:" + v.String() + ";"
	case []any, map[string]any:
		raw, _ := json.Marshal(value, json.Deterministic(true))
		return string(raw)
	}

	return "=" + Field{Value: value}.String()
}

// Label returns the human-readable field name used in error messages: the
// label set on the field (with its :index and :position filled in), or the
// field path converted to lowercase words (so "last_name" and "lastName"
// become "last name").
func (f Field) Label() string {
	var text string
	if f.run != nil {
		text = f.run.labelOf(f.Path, f.pathSegments())
	} else {
		text = defaultLabel(f.Path, f.pathSegments())
	}

	if len(f.stars) == 0 || strings.IndexByte(text, ':') < 0 {
		return text
	}
	if indexVal, posVal, ok := f.positionValues(); ok {
		return replaceMessage(text, "", false, indexVal, posVal, true, nil)
	}

	return text
}

// Fail returns a [*Failure] with the given message template for use in custom
// [Rule] implementations. The message may contain :attribute for the field's
// label.
func (f Field) Fail(message string) error {
	return &Failure{Message: message}
}
