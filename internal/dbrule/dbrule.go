// Package dbrule extracts database-comparable scalar values from validation
// fields for Unique and Exists rules across validation/rule and model.
package dbrule

import (
	"database/sql"
	"database/sql/driver"
	"encoding"
	"math"
	"reflect"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

var (
	scannerType         = reflect.TypeFor[sql.Scanner]()
	textMarshalerType   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// QueryValue returns the scalar value to compare against a database column for
// f, reading f's bound Go value on Input.Target for concrete field types and
// f.Value for untyped any fields. Lists, objects, uploads, non-finite floats,
// and uint64 values exceeding math.MaxInt64 (which database/sql rejects) return
// false.
func QueryValue(f validation.Field) (any, bool) {
	value, ok := f.Bound()
	if ok {
		ok = isScalar(value)
	} else if typ := f.Type(); typ == nil || typ.Kind() == reflect.Interface {
		value = f.Value
		switch value.(type) {
		case string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, bool, numeric.Decimal, time.Time, date.Date:
			ok = true
		}
	}
	if !ok || isUnsupportedUint(value) || isNonFiniteFloat(value) {
		return nil, false
	}

	return value, true
}

func isNonFiniteFloat(value any) bool {
	rv := reflect.ValueOf(value)
	if !rv.IsValid() || !rv.CanFloat() {
		return false
	}
	fv := rv.Float()

	return math.IsNaN(fv) || math.IsInf(fv, 0)
}

func isUnsupportedUint(value any) bool {
	if _, ok := value.(driver.Valuer); ok {
		return false
	}
	rv := reflect.ValueOf(value)

	return rv.IsValid() && rv.CanUint() && rv.Uint() > math.MaxInt64
}

func isScalar(value any) bool {
	if value == nil {
		return false
	}
	switch value.(type) {
	case time.Time, driver.Valuer:
		return true
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}

	t := rv.Type()

	return t.Implements(textMarshalerType) &&
		reflect.PointerTo(t).Implements(textUnmarshalerType) &&
		!reflect.PointerTo(t).Implements(scannerType)
}
