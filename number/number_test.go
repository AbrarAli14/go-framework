package number_test

import (
	"testing"

	"go.laravel.com/number"
)

func TestNumbers(t *testing.T) {
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Format separates thousands", number.Format(1234567), "1,234,567"},
		{"Format rounds halves away from zero", number.Format(1234.5), "1,235"},
		{"Format keeps decimals", number.Format(-1234.5, 2), "-1,234.50"},
		{"Format below a thousand", number.Format(int64(999)), "999"},
		{"Format keeps every signed digit", number.Format(int64(-9007199254740993), 2), "-9,007,199,254,740,993.00"},
		{"Format keeps every unsigned digit", number.Format(^uint64(0)), "18,446,744,073,709,551,615"},
		{"Format rounds to tens beyond uint64", number.Format(^uint64(0), -1), "18,446,744,073,709,551,620"},
		{"Format drops the sign of what rounds to zero", number.Format(-0.004, 2), "0.00"},
		{"Currency drops the sign of what rounds to zero", number.Currency(-0.004, "USD"), "$0.00"},
		{"Currency with a sign", number.Currency(1999.5, "USD"), "$1,999.50"},
		{"Currency below zero", number.Currency(-5, "usd"), "-$5.00"},
		{"Currency without a sign", number.Currency(1999.5, "CHF"), "1,999.50 CHF"},
		{"Currency without a minor unit", number.Currency(1999.5, "JPY"), "¥2,000"},
		{"Currency without a minor unit or a sign", number.Currency(-1500000, "krw"), "-1,500,000 KRW"},
		{"Cents", number.Cents(int64(199950), "EUR"), "€1,999.50"},
		{"Cents keeps every minor unit", number.Cents(int64(-1<<63), "USD"), "-$92,233,720,368,547,758.08"},
		{"Cents without a minor unit", number.Cents(int64(1999), "jpy"), "¥1,999"},
		{"FileSize in bytes", number.FileSize(512), "512 B"},
		{"FileSize in kilobytes", number.FileSize(1536), "1.5 KB"},
		{"FileSize in gigabytes", number.FileSize(int64(5 << 30)), "5 GB"},
		{"FileSize moves up a unit when rounding reaches it", number.FileSize(1<<20 - 1), "1 MB"},
		{"Abbreviate drops the sign of what rounds to zero", number.Abbreviate(-0.04), "0"},
		{"Abbreviate below a thousand", number.Abbreviate(950), "950"},
		{"Abbreviate millions", number.Abbreviate(1_250_000), "1.3M"},
		{"Abbreviate moves up a unit when rounding reaches it", number.Abbreviate(999_999), "1M"},
		{"Abbreviate moves up a unit below zero", number.Abbreviate(-999_950), "-1M"},
		{"Percentage drops the sign of what rounds to zero", number.Percentage(-0.2), "0%"},
		{"Percentage", number.Percentage(87.25), "87%"},
		{"Percentage with decimals", number.Percentage(87.25, 1), "87.3%"},
		{"Ordinal keeps unsigned digits", number.Ordinal(uint64(18446744073709551601)), "18446744073709551601st"},
		{"Ordinal keeps the sign", number.Ordinal(-22), "-22nd"},
	}
	for _, test := range tests {
		if test.got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, test.got, test.want)
		}
	}
}

func TestOrdinals(t *testing.T) {
	for n, want := range map[int]string{1: "1st", 2: "2nd", 3: "3rd", 4: "4th", 11: "11th", 12: "12th", 13: "13th", 22: "22nd", 101: "101st", 111: "111th"} {
		if got := number.Ordinal(n); got != want {
			t.Errorf("Ordinal(%d) = %q, want %q", n, got, want)
		}
	}
}
