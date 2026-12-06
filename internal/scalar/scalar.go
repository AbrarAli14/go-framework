// Package scalar parses and coerces scalar request values consistently across
// binding, validation, rules, and database lookups.
package scalar

import (
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
)

// [ParseRat] bounds exponents, decimal shifts, and significant digits so
// compact or huge inputs such as "1e1000000000" or millions of fractional
// digits cannot allocate gigabytes of memory. The exponent bound matches
// numeric.Parse and covers the full float64 range ([-324, 308]).
const (
	maxExponent = 1000
	maxDigits   = 1000
)

var ten = big.NewInt(10)

// IsNil reports whether v is nil or a typed nil pointer.
func IsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// ParseBool coerces a scalar request value to bool. Empty strings are rejected
// so blank input cannot silently bind false while skipping non-implicit rules.
func ParseBool(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case float64:
		return v == 1, v == 0 || v == 1
	case float32:
		return v == 1, v == 0 || v == 1
	case int:
		return v == 1, v == 0 || v == 1
	case int8:
		return v == 1, v == 0 || v == 1
	case int16:
		return v == 1, v == 0 || v == 1
	case int32:
		return v == 1, v == 0 || v == 1
	case int64:
		return v == 1, v == 0 || v == 1
	case uint:
		return v == 1, v == 0 || v == 1
	case uint8:
		return v == 1, v == 0 || v == 1
	case uint16:
		return v == 1, v == 0 || v == 1
	case uint32:
		return v == 1, v == 0 || v == 1
	case uint64:
		return v == 1, v == 0 || v == 1
	case string:
		switch strings.ToLower(v) {
		case "1", "true", "on", "yes":
			return true, true
		case "0", "false", "off", "no":
			return false, true
		}
	}

	return false, false
}

// ParseFloat parses s as a finite decimal or scientific-notation float64,
// rejecting Go-only syntax such as underscores ("1_000") and hexadecimal
// floats ("0x1p10"), as well as NaN and Infinity.
func ParseFloat(s string) (float64, bool) {
	trimmed := strings.TrimSpace(s)
	if _, _, _, _, ok := splitDecimal(trimmed); !ok {
		return 0, false
	}
	n, err := strconv.ParseFloat(trimmed, 64)

	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// ParseRat parses s as an exact rational decimal or scientific-notation number
// with exponent bounded to [-1000, 1000]. Fractions ("1/2"), underscores, and
// hexadecimal literals are rejected.
func ParseRat(s string) (*big.Rat, bool) {
	sign, whole, frac, expStr, ok := splitDecimal(strings.TrimSpace(s))
	if !ok {
		return nil, false
	}

	exp := 0
	if expStr != "" {
		e, err := strconv.Atoi(expStr)
		if err != nil || e > maxExponent || e < -maxExponent {
			return nil, false
		}
		exp = e
	}

	whole = strings.TrimLeft(whole, "0")
	frac = strings.TrimRight(frac, "0")
	if whole == "" && frac == "" {
		return new(big.Rat), true
	}

	var sig string
	var shift int
	switch {
	case frac == "":
		sig = strings.TrimRight(whole, "0")
		shift = exp + (len(whole) - len(sig))
	case whole == "":
		sig = strings.TrimLeft(frac, "0")
		shift = exp - len(frac)
	default:
		sig = whole + frac
		shift = exp - len(frac)
	}
	if len(sig) > maxDigits || shift > maxExponent || shift < -maxExponent {
		return nil, false
	}

	num, ok := new(big.Int).SetString(sign+sig, 10)
	if !ok {
		return nil, false
	}
	switch {
	case shift > 0:
		num.Mul(num, pow10(shift))
		return new(big.Rat).SetInt(num), true
	case shift == 0:
		return new(big.Rat).SetInt(num), true
	default:
		return new(big.Rat).SetFrac(num, pow10(-shift)), true
	}
}

// ParseInt parses value as an exact int64, consulting numberText when value is
// a JSON float64 so integers beyond 2^53 keep full precision.
func ParseInt(value any, numberText string) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		if uint64(v) <= math.MaxInt64 {
			return int64(v), true
		}
		return 0, false
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		if v <= math.MaxInt64 {
			return int64(v), true
		}
		return 0, false
	case float32:
		return ParseInt(float64(v), "")
	case float64:
		if numberText != "" {
			rat, ok := ParseRat(numberText)
			if !ok || !rat.IsInt() || !rat.Num().IsInt64() {
				return 0, false
			}
			return rat.Num().Int64(), true
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) || v < math.MinInt64 || v >= math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}

	return 0, false
}

// ParseUint parses value as an exact uint64, reporting negative integers
// separately so callers can fail them with min:0 instead of integer.
func ParseUint(value any, numberText string) (val uint64, negative, ok bool) {
	switch v := value.(type) {
	case uint:
		return uint64(v), false, true
	case uint8:
		return uint64(v), false, true
	case uint16:
		return uint64(v), false, true
	case uint32:
		return uint64(v), false, true
	case uint64:
		return v, false, true
	case int:
		return signedToUint(v)
	case int8:
		return signedToUint(v)
	case int16:
		return signedToUint(v)
	case int32:
		return signedToUint(v)
	case int64:
		return signedToUint(v)
	case float32:
		return ParseUint(float64(v), "")
	case float64:
		if numberText != "" {
			rat, parsed := ParseRat(numberText)
			if !parsed || !rat.IsInt() {
				return 0, false, false
			}
			if rat.Sign() < 0 {
				return 0, true, false
			}
			if !rat.Num().IsUint64() {
				return 0, false, false
			}
			return rat.Num().Uint64(), false, true
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) {
			return 0, false, false
		}
		if v < 0 {
			return 0, true, false
		}
		if v >= float64(uint64(1)<<63)*2 {
			return 0, false, false
		}
		return uint64(v), false, true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, false, false
		}
		if trimmed[0] == '-' {
			rest := trimmed[1:]
			if len(rest) == 0 || !allDigits(rest) {
				return 0, false, false
			}
			if strings.TrimLeft(rest, "0") == "" {
				return 0, false, true
			}
			return 0, true, false
		}
		if trimmed[0] == '+' {
			if len(trimmed) < 2 || trimmed[1] < '0' || trimmed[1] > '9' {
				return 0, false, false
			}
			trimmed = trimmed[1:]
		}
		n, err := strconv.ParseUint(trimmed, 10, 64)
		return n, false, err == nil
	}

	return 0, false, false
}

func signedToUint[T int | int8 | int16 | int32 | int64](v T) (val uint64, negative, ok bool) {
	if v < 0 {
		return 0, true, false
	}

	return uint64(v), false, true
}

func splitDecimal(s string) (sign, whole, frac, exp string, ok bool) {
	if s == "" {
		return "", "", "", "", false
	}
	body := s
	if i := strings.IndexAny(body, "eE"); i >= 0 {
		exp = body[i+1:]
		if !validSignedDigits(exp) {
			return "", "", "", "", false
		}
		body = body[:i]
	}
	if body != "" && (body[0] == '+' || body[0] == '-') {
		sign, body = body[:1], body[1:]
	}
	whole, frac, _ = strings.Cut(body, ".")
	if len(whole)+len(frac) == 0 || !allDigits(whole) || !allDigits(frac) {
		return "", "", "", "", false
	}

	return sign, whole, frac, exp, true
}

func validSignedDigits(s string) bool {
	if s != "" && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}

	return len(s) > 0 && allDigits(s)
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(ten, big.NewInt(int64(n)), nil)
}
