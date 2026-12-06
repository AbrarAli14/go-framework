// Package numeric provides [Decimal], an arbitrary-precision decimal type for
// prices, balances, and other exact amounts where float64 rounding is
// unacceptable.
//
// Construct values with [Parse], [MustParse], [FromInt], or [New]:
//
//	price, err := numeric.Parse("19.99")
//	total := price.Mul(numeric.FromInt(3)) // 59.97
//
// [Decimal] scans from and writes to SQL NUMERIC and DECIMAL columns, decodes
// from form fields and JSON, and encodes to JSON as a string so clients retain
// every digit.
package numeric

import (
	"bytes"
	"database/sql/driver"
	"encoding/json/v2"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// maxExponent limits the exponent and effective scale accepted by [Parse] so
// inputs such as 1e999999999 or millions of fractional digits cannot allocate
// huge integers. maxDigits limits the total significant digits accepted.
const (
	maxExponent = 1000
	maxDigits   = 1000
)

// Decimal is an exact decimal number with a fixed scale, which is the number of
// digits after the decimal point (for example, 19.990 has a scale of 3). The
// zero value represents 0.
//
// Decimal values are immutable, so arithmetic methods return a new Decimal and
// values are safe to share across goroutines. Compare values with [Decimal.Cmp]
// or [Decimal.Equal] rather than ==, because equal numbers such as 1.5 and 1.50
// may have different scales.
type Decimal struct {
	// unscaled is the number times 10 to the power of scale. Nil is zero.
	unscaled *big.Int
	scale    int32
}

// Parse parses a decimal string such as "19.99", "-0.5", or "1.5e3". It
// preserves trailing fractional zeros, so "19.90" has a scale of 2. Parse
// returns an error if s is not a valid decimal, exceeds 1000 significant
// digits, or has an exponent or effective scale outside -1000 to 1000.
func Parse(s string) (Decimal, error) {
	text := s
	exponent := 0
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		e, err := strconv.Atoi(text[i+1:])
		if err != nil || e > maxExponent || e < -maxExponent {
			return Decimal{}, syntaxError(s)
		}
		text, exponent = text[:i], e
	}

	sign := ""
	if text != "" && (text[0] == '-' || text[0] == '+') {
		sign, text = text[:1], text[1:]
	}
	whole, fraction, _ := strings.Cut(text, ".")
	if len(whole)+len(fraction) == 0 || !allDigits(whole) || !allDigits(fraction) {
		return Decimal{}, syntaxError(s)
	}

	whole = strings.TrimLeft(whole, "0")
	scale := len(fraction) - exponent
	if scale > maxExponent || scale < -maxExponent {
		return Decimal{}, syntaxError(s)
	}

	fracTrim := strings.TrimRight(fraction, "0")
	if whole == "" && fracTrim == "" {
		if scale < 0 {
			scale = 0
		}
		return Decimal{new(big.Int), int32(scale)}, nil
	}

	// shift is the power of ten of the last significant digit.
	digits := whole + fracTrim
	significant := strings.TrimRight(digits, "0")
	shift := exponent - len(fracTrim) + len(digits) - len(significant)
	if len(strings.TrimLeft(significant, "0")) > maxDigits || shift > maxExponent || shift < -maxExponent {
		return Decimal{}, syntaxError(s)
	}

	unscaled, _ := new(big.Int).SetString(sign+whole+fraction, 10)
	if scale < 0 {
		unscaled.Mul(unscaled, pow10(-scale))
		scale = 0
	}

	return Decimal{unscaled, int32(scale)}, nil
}

func allDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func syntaxError(s string) error {
	return fmt.Errorf("numeric: %q isn't a decimal number, such as 19.99", s)
}

// MustParse parses s like [Parse] and panics if s is not a valid decimal
// number. Use it for constant values written directly in source code.
func MustParse(s string) Decimal {
	d, err := Parse(s)
	if err != nil {
		panic(err)
	}

	return d
}

// FromInt returns n as a [Decimal] with a scale of 0.
func FromInt(n int64) Decimal {
	return Decimal{big.NewInt(n), 0}
}

// New returns unscaled divided by 10 to the power of scale. For example,
// New(1999, 2) returns 19.99, which is convenient for amounts stored in cents.
// A negative scale is treated as 0.
func New(unscaled int64, scale int32) Decimal {
	return Decimal{big.NewInt(unscaled), max(scale, 0)}
}

var ten = big.NewInt(10)

func pow10(n int) *big.Int {
	return new(big.Int).Exp(ten, big.NewInt(int64(n)), nil)
}

func (d Decimal) int() *big.Int {
	if d.unscaled == nil {
		return new(big.Int)
	}

	return d.unscaled
}

// rescaled returns d's unscaled value at a scale at least d's own.
func (d Decimal) rescaled(scale int32) *big.Int {
	if scale == d.scale {
		return d.int()
	}

	return new(big.Int).Mul(d.int(), pow10(int(scale-d.scale)))
}

// Scale returns the number of digits after the decimal point in d.
func (d Decimal) Scale() int {
	return int(d.scale)
}

// Add returns the exact sum d + other, using the larger of their two scales.
func (d Decimal) Add(other Decimal) Decimal {
	scale := max(d.scale, other.scale)

	return Decimal{new(big.Int).Add(d.rescaled(scale), other.rescaled(scale)), scale}
}

// Sub returns the exact difference d - other, using the larger of their two
// scales.
func (d Decimal) Sub(other Decimal) Decimal {
	scale := max(d.scale, other.scale)

	return Decimal{new(big.Int).Sub(d.rescaled(scale), other.rescaled(scale)), scale}
}

// Mul returns the exact product d * other, with a scale equal to the sum of
// their scales.
func (d Decimal) Mul(other Decimal) Decimal {
	return Decimal{new(big.Int).Mul(d.int(), other.int()), d.scale + other.scale}
}

// Div returns d divided by other, rounded half away from zero to places digits
// after the decimal point. Div panics if other is zero, so check any divisor
// coming from untrusted input before calling it.
func (d Decimal) Div(other Decimal, places int) Decimal {
	if other.IsZero() {
		panic("numeric: division by zero")
	}
	places = max(places, 0)
	numerator, denominator := new(big.Int).Set(d.int()), new(big.Int).Set(other.int())
	if shift := places - int(d.scale) + int(other.scale); shift >= 0 {
		numerator.Mul(numerator, pow10(shift))
	} else {
		denominator.Mul(denominator, pow10(-shift))
	}

	return Decimal{divRound(numerator, denominator), int32(places)}
}

// divRound returns n / d rounded half away from zero.
func divRound(n, d *big.Int) *big.Int {
	quotient, remainder := new(big.Int).QuoRem(n, d, new(big.Int))
	twice := new(big.Int).Abs(remainder)
	twice.Lsh(twice, 1)
	if twice.CmpAbs(d) >= 0 {
		quotient.Add(quotient, big.NewInt(int64(n.Sign()*d.Sign())))
	}

	return quotient
}

// Round returns d rounded half away from zero to places digits after the
// decimal point. If d has fewer fractional digits than places, Round pads it
// with trailing zeros. For example, Round(2) turns 1.005 into 1.01 and 1.5 into
// 1.50.
func (d Decimal) Round(places int) Decimal {
	places = max(places, 0)
	if int32(places) >= d.scale {
		return Decimal{d.rescaled(int32(places)), int32(places)}
	}

	return Decimal{divRound(d.int(), pow10(int(d.scale)-places)), int32(places)}
}

// Neg returns the negated value -d with the same scale.
func (d Decimal) Neg() Decimal {
	return Decimal{new(big.Int).Neg(d.int()), d.scale}
}

// Abs returns the absolute value of d with the same scale.
func (d Decimal) Abs() Decimal {
	return Decimal{new(big.Int).Abs(d.int()), d.scale}
}

// Sign returns -1 if d is negative, 0 if d is zero, and 1 if d is positive.
func (d Decimal) Sign() int {
	return d.int().Sign()
}

// IsZero reports whether d equals zero, regardless of its scale.
func (d Decimal) IsZero() bool {
	return d.Sign() == 0
}

// Cmp compares d and other numerically, ignoring scale, and returns -1 if d is
// less than other, 0 if they are equal, and 1 if d is greater. For example,
// 1.5 and 1.50 compare equal.
func (d Decimal) Cmp(other Decimal) int {
	scale := max(d.scale, other.scale)

	return d.rescaled(scale).Cmp(other.rescaled(scale))
}

// Equal reports whether d and other represent the same numeric value,
// regardless of scale.
func (d Decimal) Equal(other Decimal) bool {
	return d.Cmp(other) == 0
}

// Float64 returns the nearest float64 representation of d.
func (d Decimal) Float64() float64 {
	f, _ := strconv.ParseFloat(d.String(), 64)

	return f
}

// String formats d with all of its fractional digits (such as "19.90") and
// without scientific notation.
func (d Decimal) String() string {
	digits := new(big.Int).Abs(d.int()).String()
	sign := ""
	if d.Sign() < 0 {
		sign = "-"
	}
	if d.scale == 0 {
		return sign + digits
	}
	if pad := int(d.scale) + 1 - len(digits); pad > 0 {
		digits = strings.Repeat("0", pad) + digits
	}
	point := len(digits) - int(d.scale)

	return sign + digits[:point] + "." + digits[point:]
}

// GoString formats d as a Go expression such as numeric.MustParse("19.90") so
// %#v output, test failures, and debug dumps display the exact value.
func (d Decimal) GoString() string {
	return `numeric.MustParse("` + d.String() + `")`
}

// MarshalText encodes d as UTF-8 text matching [Decimal.String].
func (d Decimal) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

// UnmarshalText parses a decimal string using [Parse], such as when decoding a
// form field. It returns an error if text is not a valid decimal.
func (d *Decimal) UnmarshalText(text []byte) error {
	parsed, err := Parse(string(text))
	if err != nil {
		return err
	}
	*d = parsed

	return nil
}

// MarshalJSON encodes d as a JSON string such as "19.99" so clients that parse
// JSON numbers as floating-point values preserve every digit.
func (d Decimal) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// UnmarshalJSON decodes a JSON string or number such as "19.99" or 19.99 into
// d. A JSON null leaves d unchanged. UnmarshalJSON returns an error if data is
// not a valid decimal.
func (d *Decimal) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if string(data) == "null" {
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		data = []byte(text)
	}

	return d.UnmarshalText(data)
}

// Value implements [driver.Valuer] by returning d formatted as text, which
// databases convert to their exact decimal column types.
func (d Decimal) Value() (driver.Value, error) {
	return d.String(), nil
}

// Scan implements [database/sql.Scanner], reading text or bytes from NUMERIC
// and DECIMAL columns as well as integer or floating-point values returned by
// SQLite. Floating-point values keep the shortest decimal representation that
// parses back to the same float. Scan returns an error for NULL values or
// unsupported types; scan nullable columns into a *Decimal instead.
func (d *Decimal) Scan(src any) error {
	switch src := src.(type) {
	case string:
		return d.UnmarshalText([]byte(src))
	case []byte:
		return d.UnmarshalText(src)
	case int64:
		*d = FromInt(src)
		return nil
	case float64:
		return d.UnmarshalText([]byte(strconv.FormatFloat(src, 'f', -1, 64)))
	case nil:
		return fmt.Errorf("numeric: the column is NULL, which a Decimal can't hold: scan it into a *numeric.Decimal")
	}

	return fmt.Errorf("numeric: a Decimal can't hold the column's %T", src)
}
