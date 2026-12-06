// Package number formats numeric values for human-readable display, including
// thousands separators, currency amounts, file sizes, percentages,
// abbreviations, and ordinals.
//
// Use [Format], [Currency], [Cents], [FileSize], [Abbreviate], [Percentage],
// and [Ordinal] to format any integer or floating-point type:
//
//	number.Format(1234567.891, 2)   // "1,234,567.89"
//	number.Currency(1999.5, "USD")  // "$1,999.50"
//	number.Currency(1999, "JPY")    // "¥1,999"
//	number.FileSize(1536)           // "1.5 KB"
//	number.Abbreviate(1_250_000)    // "1.3M"
//	number.Ordinal(22)              // "22nd"
//
// Output uses English conventions with commas separating thousands and a period
// before fractional digits.
package number

import (
	"math"
	"reflect"
	"strconv"
	"strings"

	"go.laravel.com/numeric"
)

// Number constrains generic formatting functions to any signed integer,
// unsigned integer, or floating-point type.
type Number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64
}

// Format returns n formatted with commas between thousands, rounded half away
// from zero to the given number of decimal places (defaulting to 0). For
// example, Format(1234.5) returns "1,235", and Format(1234.5, 2) returns
// "1,234.50".
func Format[N Number](n N, decimals ...int) string {
	places := 0
	if len(decimals) > 0 {
		places = decimals[0]
	}
	if reflect.ValueOf(n).CanFloat() {
		return grouped(strconv.FormatFloat(round(float64(n), places), 'f', places, 64))
	}
	sign, magnitude := signMagnitude(n)
	var tail string
	if places > 0 {
		tail = "." + strings.Repeat("0", places)
	} else if places < 0 {
		for p := places; p < 0 && magnitude != 0; p++ {
			digit := magnitude % 10
			magnitude /= 10
			if p == -1 && digit >= 5 {
				magnitude++
			}
		}
		if magnitude == 0 {
			return "0"
		}
		tail = strings.Repeat("0", -places)
	}

	return sign + grouped(strconv.FormatUint(magnitude, 10)+tail)
}

func signMagnitude[N Number](integer N) (string, uint64) {
	if integer < 0 {
		return "-", -uint64(integer)
	}
	return "", uint64(integer)
}

func grouped(text string) string {
	sign := ""
	if unsigned, ok := strings.CutPrefix(text, "-"); ok {
		sign, text = "-", unsigned
	}
	whole, fraction, hasFraction := strings.Cut(text, ".")

	var b strings.Builder
	b.WriteString(sign)
	for i, digit := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(digit)
	}
	if hasFraction {
		b.WriteByte('.')
		b.WriteString(fraction)
	}

	return b.String()
}

// symbols maps currency codes to the prefix symbols that Currency writes before
// the amount. Unlisted currencies append their code instead, such as "1,999.50 CHF".
var symbols = map[string]string{"USD": "$", "EUR": "€", "GBP": "£", "JPY": "¥", "CAD": "CA$", "AUD": "A$"}

// zeroDecimal lists currencies with no minor unit, such as JPY, whose amounts
// Currency formats without decimal places.
var zeroDecimal = map[string]bool{
	"BIF": true, "CLP": true, "DJF": true, "GNF": true, "ISK": true, "JPY": true, "KMF": true, "KRW": true,
	"PYG": true, "RWF": true, "UGX": true, "VND": true, "VUV": true, "XAF": true, "XOF": true, "XPF": true,
}

// Currency formats amount as money using the given ISO 4217 currency code.
// Recognized currencies prefix their symbol (such as "$1,999.50" for USD),
// while other currencies append the uppercase code (such as "1,999.50 CHF").
// Currencies without a minor unit, such as JPY, omit decimal places. If your
// amount is stored in minor units such as cents, use [Cents] instead.
func Currency[N Number](amount N, currency string) string {
	currency = strings.ToUpper(currency)
	return money(Format(amount, decimals(currency)), currency)
}

func money(text, currency string) string {
	sign := ""
	if unsigned, ok := strings.CutPrefix(text, "-"); ok {
		sign, text = "-", unsigned
	}
	if symbol, ok := symbols[currency]; ok {
		return sign + symbol + text
	}

	return sign + text + " " + currency
}

// Cents formats an integer amount stored in the currency's smallest unit, such
// as cents. For example, Cents(199950, "USD") returns "$1,999.50". Currencies
// without a minor unit, such as JPY, are treated as whole units, so
// Cents(1999, "JPY") returns "¥1,999".
func Cents[N ~int | ~int32 | ~int64](cents N, currency string) string {
	currency = strings.ToUpper(currency)
	amount := numeric.New(int64(cents), int32(decimals(currency)))
	return money(grouped(amount.String()), currency)
}

func decimals(currency string) int {
	if zeroDecimal[currency] {
		return 0
	}

	return 2
}

// FileSize formats a byte count in the largest binary unit (B, KB, MB, GB, TB,
// or PB) that keeps the value at least 1, rounded to one decimal place. For
// example, FileSize(1536) returns "1.5 KB".
func FileSize[N Number](bytes N) string {
	return scaled(float64(bytes), 1024, []string{" B", " KB", " MB", " GB", " TB", " PB"})
}

// Abbreviate formats a large number with a unit suffix (K, M, B, or T) and up
// to one decimal place. For example, Abbreviate(1_250_000) returns "1.3M", and
// Abbreviate(950) returns "950".
func Abbreviate[N Number](n N) string {
	return scaled(float64(n), 1000, []string{"", "K", "M", "B", "T"})
}

func scaled(n, step float64, units []string) string {
	unit := 0
	for math.Abs(round(n, 1)) >= step && unit < len(units)-1 {
		n /= step
		unit++
	}

	return strconv.FormatFloat(round(n, 1), 'f', -1, 64) + units[unit]
}

// round rounds n to places decimal places, rounding halves away from zero so
// 1234.5 rounds to 1235. Negative values that round to zero return positive 0.
func round(n float64, places int) float64 {
	scale := math.Pow10(places)
	rounded := math.Round(n*scale) / scale
	if rounded == 0 {
		return 0
	}

	return rounded
}

// Percentage formats n as a percentage string, rounded to the given number of
// decimal places (defaulting to 0). For example, Percentage(87.25) returns
// "87%", and Percentage(87.25, 1) returns "87.3%".
func Percentage[N Number](n N, decimals ...int) string {
	return Format(n, decimals...) + "%"
}

// Ordinal formats a whole number with its English ordinal suffix, such as
// "1st", "2nd", "3rd", "4th", "11th", and "22nd".
func Ordinal[N ~int | ~int32 | ~int64 | ~uint | ~uint32 | ~uint64](n N) string {
	sign, magnitude := signMagnitude(n)
	suffix := "th"
	if mod100 := magnitude % 100; mod100 < 11 || mod100 > 13 {
		switch magnitude % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}

	return sign + strconv.FormatUint(magnitude, 10) + suffix
}
