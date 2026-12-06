package rule

import (
	"cmp"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/internal/scalar"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

var (
	// Numeric requires a finite number or a string that parses as one, useful
	// for fields typed as string or any.
	Numeric = Check{name: "numeric", passes: isNumeric}
	// Integer requires a whole number that fits in an int64 (or uint64 for an
	// unsigned field), or a string representation without leading zeros. For
	// example, 42 and "-7" pass, while "042" fails.
	Integer = Check{name: "integer", passes: func(f validation.Field) bool {
		unsigned := f.Type() != nil && isUnsignedKind(f.Type().Kind())
		switch value := f.Value.(type) {
		case int:
			return !unsigned || value >= 0
		case int8:
			return !unsigned || value >= 0
		case int16:
			return !unsigned || value >= 0
		case int32:
			return !unsigned || value >= 0
		case int64:
			return !unsigned || value >= 0
		case uint:
			return unsigned || uint64(value) <= math.MaxInt64
		case uint8, uint16, uint32:
			return true
		case uint64:
			return unsigned || value <= math.MaxInt64
		case numeric.Decimal:
			return ratFitsInteger(value.String(), unsigned)
		case big.Int:
			return !unsigned || value.Sign() >= 0
		case *big.Int:
			return value != nil && (!unsigned || value.Sign() >= 0)
		case float32:
			return isFloatInteger(f, float64(value), unsigned)
		case float64:
			return isFloatInteger(f, value, unsigned)
		case string:
			return isStringInteger(value, unsigned)
		default:
			if f.Value == nil {
				return false
			}
			rv := reflect.ValueOf(f.Value)
			switch {
			case rv.CanInt():
				return !unsigned || rv.Int() >= 0
			case rv.CanUint():
				return unsigned || rv.Uint() <= math.MaxInt64
			case rv.CanFloat():
				return isFloatInteger(f, rv.Float(), unsigned)
			case rv.Kind() == reflect.String:
				return isStringInteger(rv.String(), unsigned)
			}
		}
		return false
	}}
	// Boolean requires true, false, 1, 0, "1", or "0".
	Boolean = Check{name: "boolean", passes: func(f validation.Field) bool {
		return f.Value != nil && slices.Contains([]string{"true", "false", "1", "0"}, f.String())
	}}
	// List requires an array or an object whose keys are consecutive integers
	// starting at 0.
	List = Check{name: "list", passes: func(f validation.Field) bool {
		if !isList(f) {
			return false
		}
		if rv := reflect.ValueOf(f.Value); rv.Kind() == reflect.Map && rv.Type().Key().Kind() != reflect.String {
			return false
		}
		keys, ok := keysOf(f)
		if !ok {
			return false
		}
		for i, key := range keys {
			if key != strconv.Itoa(i) {
				return false
			}
		}
		return true
	}}
	// Distinct requires each element inside [Each] to be unique within its list
	// or map, such as rule.Field(&f.Tags, rule.Each(rule.Distinct)).
	Distinct = Check{name: "distinct", passes: func(f validation.Field) bool {
		return !f.Repeated()
	}}
)

type numBoundKind uint8

const (
	numBoundInt numBoundKind = iota
	numBoundUint
	numBoundFloat64
	numBoundFloat32
)

func packNumBound[T Number](n T) (uint64, numBoundKind) {
	switch v := any(n).(type) {
	case int:
		return uint64(int64(v)), numBoundInt
	case int64:
		return uint64(v), numBoundInt
	case int32:
		return uint64(int64(v)), numBoundInt
	case int16:
		return uint64(int64(v)), numBoundInt
	case int8:
		return uint64(int64(v)), numBoundInt
	case uint:
		return uint64(v), numBoundUint
	case uint64:
		return v, numBoundUint
	case uint32:
		return uint64(v), numBoundUint
	case uint16:
		return uint64(v), numBoundUint
	case uint8:
		return uint64(v), numBoundUint
	case float64:
		return math.Float64bits(v), numBoundFloat64
	case float32:
		return math.Float64bits(float64(v)), numBoundFloat32
	default:
		rv := reflect.ValueOf(n)
		switch {
		case rv.CanInt():
			return uint64(rv.Int()), numBoundInt
		case rv.CanUint():
			return rv.Uint(), numBoundUint
		default:
			if rv.Type().Bits() == 32 {
				return math.Float64bits(rv.Float()), numBoundFloat32
			}
			return math.Float64bits(rv.Float()), numBoundFloat64
		}
	}
}

func boundFloat64(raw uint64, kind numBoundKind) float64 {
	switch kind {
	case numBoundInt:
		return float64(int64(raw))
	case numBoundUint:
		return float64(raw)
	default:
		return math.Float64frombits(raw)
	}
}

func boundText(raw uint64, kind numBoundKind) string {
	switch kind {
	case numBoundInt:
		return strconv.FormatInt(int64(raw), 10)
	case numBoundUint:
		return strconv.FormatUint(raw, 10)
	case numBoundFloat32:
		return strconv.FormatFloat(math.Float64frombits(raw), 'f', -1, 32)
	default:
		return strconv.FormatFloat(math.Float64frombits(raw), 'f', -1, 64)
	}
}

func numBoundRat(raw uint64, kind numBoundKind) *big.Rat {
	switch kind {
	case numBoundInt:
		return new(big.Rat).SetInt64(int64(raw))
	case numBoundUint:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(raw))
	case numBoundFloat32:
		rat, _ := scalar.ParseRat(strconv.FormatFloat(math.Float64frombits(raw), 'g', -1, 32))
		return rat
	default:
		rat, _ := scalar.ParseRat(strconv.FormatFloat(math.Float64frombits(raw), 'g', -1, 64))
		return rat
	}
}

func boundCmpInt64(v int64, raw uint64, kind numBoundKind) (int, bool) {
	switch kind {
	case numBoundInt:
		return cmp.Compare(v, int64(raw)), true
	case numBoundUint:
		if v < 0 {
			return -1, true
		}
		return cmp.Compare(uint64(v), raw), true
	default:
		return 0, false
	}
}

func boundCmpUint64(v uint64, raw uint64, kind numBoundKind) (int, bool) {
	switch kind {
	case numBoundInt:
		if int64(raw) < 0 {
			return 1, true
		}
		return cmp.Compare(v, raw), true
	case numBoundUint:
		return cmp.Compare(v, raw), true
	default:
		return 0, false
	}
}

func (c Check) checkSize(f validation.Field) bool {
	if f.Kind() == validation.Number {
		if ok, handled := c.cmpFastNumber(f.Value); handled {
			return ok
		}
		val, ok := fieldRat(f)
		return ok && c.cmpRat(val)
	}
	size, ok := f.Size()

	return ok && c.cmpFloat(size)
}

func (c Check) cmpFastNumber(val any) (bool, bool) {
	switch v := val.(type) {
	case int:
		return c.cmpInt64(int64(v))
	case int64:
		return c.cmpInt64(v)
	case int32:
		return c.cmpInt64(int64(v))
	case int16:
		return c.cmpInt64(int64(v))
	case int8:
		return c.cmpInt64(int64(v))
	case uint:
		return c.cmpUint64(uint64(v))
	case uint64:
		return c.cmpUint64(v)
	case uint32:
		return c.cmpUint64(uint64(v))
	case uint16:
		return c.cmpUint64(uint64(v))
	case uint8:
		return c.cmpUint64(uint64(v))
	}

	return false, false
}

func (c Check) cmpInt64(v int64) (bool, bool) {
	return c.within(func(raw uint64, kind numBoundKind) (int, bool) { return boundCmpInt64(v, raw, kind) })
}

func (c Check) cmpUint64(v uint64) (bool, bool) {
	return c.within(func(raw uint64, kind numBoundKind) (int, bool) { return boundCmpUint64(v, raw, kind) })
}

func (c Check) cmpFloat(size float64) bool {
	ok, handled := c.within(func(raw uint64, kind numBoundKind) (int, bool) {
		limit := boundFloat64(raw, kind)
		if math.IsNaN(limit) {
			return 0, false
		}
		return cmp.Compare(size, limit), true
	})

	return ok && handled
}

func (c Check) cmpRat(size *big.Rat) bool {
	ok, handled := c.within(func(raw uint64, kind numBoundKind) (int, bool) {
		limit := numBoundRat(raw, kind)
		if limit == nil {
			return 0, false
		}
		return size.Cmp(limit), true
	})

	return ok && handled
}

// within reports whether a value lies within c's bounds, given order, which
// compares the value with one bound. It also reports whether order could
// compare the value with every bound.
func (c Check) within(order func(raw uint64, kind numBoundKind) (int, bool)) (bool, bool) {
	a, ok := order(c.boundA, c.boundAKind)
	switch c.sizeOp {
	case sizeOpMin:
		return a >= 0, ok
	case sizeOpMax:
		return a <= 0, ok
	case sizeOpEq:
		return a == 0, ok
	case sizeOpBetween:
		b, okB := order(c.boundB, c.boundBKind)
		return a >= 0 && b <= 0, ok && okB
	}

	return false, false
}

func (c Check) sizeReplace() map[string]string {
	switch c.sizeOp {
	case sizeOpMin:
		return map[string]string{"min": boundText(c.boundA, c.boundAKind)}
	case sizeOpMax:
		return map[string]string{"max": boundText(c.boundA, c.boundAKind)}
	case sizeOpEq:
		return map[string]string{"size": boundText(c.boundA, c.boundAKind)}
	case sizeOpBetween:
		return map[string]string{"min": boundText(c.boundA, c.boundAKind), "max": boundText(c.boundB, c.boundBKind)}
	}

	return nil
}

// Min requires a field's size to be at least n: Unicode characters for strings,
// numeric value for numbers, item count for slices and maps, or kilobytes for
// uploaded files.
func Min[T Number](n T) Check {
	a, ak := packNumBound(n)
	return Check{name: "min", sizeOp: sizeOpMin, boundA: a, boundAKind: ak}
}

// Max requires a field's size to be at most n: Unicode characters for strings,
// numeric value for numbers, item count for slices and maps, or kilobytes for
// uploaded files.
func Max[T Number](n T) Check {
	a, ak := packNumBound(n)
	return Check{name: "max", sizeOp: sizeOpMax, boundA: a, boundAKind: ak}
}

// Between requires a field's size to fall between min and max, inclusive.
func Between[T Number](min, max T) Check {
	a, ak := packNumBound(min)
	b, bk := packNumBound(max)
	return Check{name: "between", sizeOp: sizeOpBetween, boundA: a, boundAKind: ak, boundB: b, boundBKind: bk}
}

// Size requires a field's size to equal n exactly.
func Size[T Number](n T) Check {
	a, ak := packNumBound(n)
	return Check{name: "size", sizeOp: sizeOpEq, boundA: a, boundAKind: ak}
}

// GT requires the field's size to be strictly greater than the field pointed to
// by other. Both fields must have the same [validation.Kind].
func GT[F any](other *F) Check {
	return compared("gt", other, func(size, limit float64) bool { return size > limit })
}

// GTE requires the field's size to be greater than or equal to the field
// pointed to by other. Both fields must have the same [validation.Kind].
func GTE[F any](other *F) Check {
	return compared("gte", other, func(size, limit float64) bool { return size >= limit })
}

// LT requires the field's size to be strictly less than the field pointed to by
// other. Both fields must have the same [validation.Kind].
func LT[F any](other *F) Check {
	return compared("lt", other, func(size, limit float64) bool { return size < limit })
}

// LTE requires the field's size to be less than or equal to the field pointed
// to by other. Both fields must have the same [validation.Kind].
func LTE[F any](other *F) Check {
	return compared("lte", other, func(size, limit float64) bool { return size <= limit })
}

var decimalPlaces = regexp.MustCompile(`^[+-]?\d*\.?(\d*)$`)

// Decimal requires a number with exactly places decimal digits as submitted,
// so Decimal(2) accepts "9.99" and rejects "9.9" and "9".
func Decimal(places int) Check {
	return decimal(strconv.Itoa(places), places, places)
}

// DecimalBetween requires a number with between min and max decimal digits,
// inclusive.
func DecimalBetween(min, max int) Check {
	return decimal(strconv.Itoa(min)+"-"+strconv.Itoa(max), min, max)
}

func decimal(places string, min, max int) Check {
	return Check{
		name: "decimal",
		passes: func(f validation.Field) bool {
			if !isNumeric(f) {
				return false
			}
			match := decimalPlaces.FindStringSubmatch(f.NumberText())
			return match != nil && len(match[1]) >= min && len(match[1]) <= max
		},
		replace: fixed(map[string]string{"decimal": places}),
	}
}

// MultipleOf requires a number that is an exact multiple of n using rational
// arithmetic, so 0.3 passes MultipleOf(0.1) and 9007199254740993 fails
// MultipleOf(2).
func MultipleOf[T Number](n T) Check {
	raw, kind := packNumBound(n)
	step, text := numBoundRat(raw, kind), boundText(raw, kind)

	return Check{
		name: "multiple_of",
		passes: func(f validation.Field) bool {
			if step == nil || step.Sign() == 0 {
				return false
			}
			val, ok := fieldRat(f)
			return ok && new(big.Rat).Quo(val, step).IsInt()
		},
		replace: fixed(map[string]string{"value": text}),
	}
}

// Contains requires a list or map field to include every value in values.
//
// On typed collections (such as []int or []bool), values match against the
// bound element values so form strings such as "1" or "on" match 1 or true.
// On untyped fields (such as []any), values are matched as sent by the request.
func Contains[T Scalar](values ...T) Check {
	return contains("contains", values, true)
}

// DoesntContain requires a list or map field to contain none of values.
func DoesntContain[T Scalar](values ...T) Check {
	return contains("doesnt_contain", values, false)
}

func contains[T Scalar](name string, values []T, want bool) Check {
	targets := scalarTargets(values)
	wanted := targetTexts(targets)

	return Check{
		name: name,
		passes: func(f validation.Field) bool {
			if !isList(f) {
				return false
			}
			items := f.Items()
			for _, target := range targets {
				found := slices.ContainsFunc(items, func(item validation.Field) bool {
					return matchesScalar(item, target, false)
				})
				if found != want {
					return false
				}
			}
			return true
		},
		replace: fixed(map[string]string{"values": strings.Join(wanted, ", ")}),
	}
}

// AllowedKeys requires every key in a map or object field to appear in keys,
// such as restricting a settings payload to known options:
//
//	rule.Field(&f.Preferences, rule.AllowedKeys("theme", "locale"))
//
// Custom messages can reference the rejected keys using the :unexpected
// placeholder.
func AllowedKeys(keys ...string) Check {
	return Check{
		name: "allowed_keys",
		passes: func(f validation.Field) bool {
			submitted, ok := keysOf(f)
			return ok && !slices.ContainsFunc(submitted, func(key string) bool { return !slices.Contains(keys, key) })
		},
		replace: func(f validation.Field) map[string]string {
			submitted, _ := keysOf(f)
			unexpected := slices.DeleteFunc(submitted, func(key string) bool { return slices.Contains(keys, key) })
			return map[string]string{"values": strings.Join(keys, ", "), "unexpected": strings.Join(unexpected, ", ")}
		},
	}
}

// RequiredKeys requires a map or object field to contain every key listed in
// keys. It does not require the field itself to be present, so combine it with
// [Required] when needed.
func RequiredKeys(keys ...string) Check {
	return Check{
		name: "required_keys",
		passes: func(f validation.Field) bool {
			submitted, ok := keysOf(f)
			return ok && !slices.ContainsFunc(keys, func(key string) bool { return !slices.Contains(submitted, key) })
		},
		replace: fixed(map[string]string{"values": strings.Join(keys, ", ")}),
	}
}

func keysOf(f validation.Field) ([]string, bool) {
	if !isList(f) {
		return nil, false
	}

	var keys []string
	for _, item := range f.Items() {
		if !item.Present {
			continue
		}
		keys = append(keys, strings.TrimPrefix(item.Path, f.Path+"."))
	}

	return keys, true
}

func decimalOf(f validation.Field) (numeric.Decimal, bool) {
	if bound, ok := f.Bound(); ok {
		dec, ok := bound.(numeric.Decimal)
		return dec, ok
	}
	dec, ok := f.Value.(numeric.Decimal)

	return dec, ok
}

func bigIntOf(f validation.Field) (*big.Int, bool) {
	if bound, ok := f.Bound(); ok {
		switch v := bound.(type) {
		case big.Int:
			return &v, true
		case *big.Int:
			return v, v != nil
		}
		return nil, false
	}
	switch v := f.Value.(type) {
	case big.Int:
		return &v, true
	case *big.Int:
		return v, v != nil
	}

	return nil, false
}

func isNumeric(f validation.Field) bool {
	if _, ok := decimalOf(f); ok {
		return true
	}
	if _, ok := bigIntOf(f); ok {
		return true
	}
	_, ok := f.Number()

	return ok
}

func ratFitsInteger(text string, unsigned bool) bool {
	rat, ok := scalar.ParseRat(text)
	if !ok || !rat.IsInt() {
		return false
	}
	if unsigned {
		return rat.Sign() >= 0 && rat.Num().IsUint64()
	}

	return rat.Num().IsInt64()
}

func isFloatInteger(f validation.Field, v float64, unsigned bool) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	if text := f.NumberText(); text != "" {
		return ratFitsInteger(text, unsigned)
	}
	if v != math.Trunc(v) {
		return false
	}
	if unsigned {
		return v >= 0 && v < float64(uint64(1)<<63)*2
	}

	return v >= math.MinInt64 && v < math.MaxInt64
}

func isStringInteger(value string, unsigned bool) bool {
	text := strings.TrimSpace(value)
	if text == "" {
		return false
	}
	digits := text
	if digits[0] == '+' || digits[0] == '-' {
		digits = digits[1:]
	}
	if digits == "" || (digits != "0" && digits[0] == '0') {
		return false
	}
	if unsigned {
		if text[0] == '-' {
			return digits == "0"
		}
		_, err := strconv.ParseUint(digits, 10, 64)
		return err == nil
	}
	_, err := strconv.ParseInt(text, 10, 64)

	return err == nil
}

func compared(name string, other any, passes func(size, limit float64) bool) Check {
	return Check{
		name:     name,
		otherPtr: other,
		passesRef: func(f validation.Field, otherPath string) bool {
			o := f.Other(otherPath)
			if o.Kind() != f.Kind() {
				return false
			}
			if f.Kind() == validation.Number {
				if da, okA := decimalOf(f); okA {
					if db, okB := decimalOf(o); okB {
						return passes(float64(da.Cmp(db)), 0)
					}
				}
				a, okA := fieldRat(f)
				b, okB := fieldRat(o)
				return okA && okB && passes(float64(a.Cmp(b)), 0)
			}
			size, ok := f.Size()
			limit, otherOK := o.Size()
			if !ok || !otherOK {
				return false
			}
			return passes(size, limit)
		},
		replaceRef: func(f validation.Field, otherPath string) map[string]string {
			o := f.Other(otherPath)
			if dec, ok := decimalOf(o); ok {
				return map[string]string{"value": cmp.Or(strings.TrimSpace(o.NumberText()), dec.String())}
			}
			if bi, ok := bigIntOf(o); ok {
				return map[string]string{"value": cmp.Or(strings.TrimSpace(o.NumberText()), bi.String())}
			}
			if limit, ok := o.Size(); ok {
				// A number reads as the request sent it, such as 1e3.
				if o.Kind() == validation.Number {
					return map[string]string{"value": strings.TrimSpace(o.NumberText())}
				}
				return map[string]string{"value": strconv.FormatFloat(limit, 'f', -1, 64)}
			}
			return map[string]string{"value": o.Label()}
		},
	}
}

// fieldRat reads a field's number as a bounded rational. For bound float32 and
// float64 fields, it uses the rounded float value actually bound to the field
// so inputs that round to the limit (such as 0.99999999999999999 into float64
// or 1e-50 into float32) cannot bypass LT/GT/Max/Min/Between/Size.
func fieldRat(f validation.Field) (*big.Rat, bool) {
	if bound, ok := f.Bound(); ok {
		switch v := bound.(type) {
		case numeric.Decimal:
			return scalar.ParseRat(v.String())
		case big.Int:
			return new(big.Rat).SetInt(&v), true
		case *big.Int:
			if v == nil {
				return nil, false
			}
			return new(big.Rat).SetInt(v), true
		}
		rv := reflect.ValueOf(bound)
		if rv.CanInt() || rv.CanUint() || rv.CanFloat() {
			rat := boundRat(rv)
			return rat, rat != nil
		}
	}

	switch value := f.Value.(type) {
	case nil:
		return nil, false
	case numeric.Decimal:
		return scalar.ParseRat(value.String())
	case big.Int:
		return new(big.Rat).SetInt(&value), true
	case *big.Int:
		if value == nil {
			return nil, false
		}
		return new(big.Rat).SetInt(value), true
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, false
		}
		return scalar.ParseRat(f.NumberText())
	}
	if text, ok := stringValue(f.Value); ok {
		if _, ok := scalar.ParseFloat(text); !ok {
			return nil, false
		}
		return scalar.ParseRat(f.NumberText())
	}
	rat := boundRat(reflect.ValueOf(f.Value))

	return rat, rat != nil
}

func isUnsignedKind(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}

	return false
}

func isList(f validation.Field) bool {
	if f.Value == nil {
		return false
	}
	switch f.Value.(type) {
	case []any, map[string]any:
		return true
	}
	switch reflect.TypeOf(f.Value).Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return true
	}

	return false
}
