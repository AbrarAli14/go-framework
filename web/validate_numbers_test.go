package web_test

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.laravel.com/numeric"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type transferForm struct {
	FromAccountID int64           `json:"from_account_id"`
	ToAccountID   int64           `json:"to_account_id"`
	AccountIDs    []int64         `json:"account_ids"`
	Flags         []bool          `json:"flags"`
	Admin         bool            `json:"admin"`
	BlockedID     int64           `json:"blocked_id"`
	StartsAt      time.Time       `json:"starts_at"`
	EndsAt        time.Time       `json:"ends_at"`
	Amount        numeric.Decimal `json:"amount"`
	Limit         int64           `json:"limit"`
}

func (f *transferForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.ToAccountID, rule.Different(&f.FromAccountID)),
		rule.Field(&f.AccountIDs, rule.DoesntContain(int64(1)), rule.Each(rule.Distinct)),
		rule.Field(&f.Flags, rule.DoesntContain(true), rule.Each(rule.Distinct)),
		rule.Field(&f.Admin, rule.NotIn(true)),
		rule.Field(&f.BlockedID, rule.NotIn(int64(1))),
		rule.Field(&f.EndsAt, rule.Different(&f.StartsAt)),
		rule.Field(&f.Amount, rule.Max(100)),
		rule.Field(&f.Limit, rule.Max(int64(9007199254740992))),
	)
}

type strictBoolForm struct {
	Opt   validation.Sometimes[bool] `json:"opt"`
	Ptr   *bool                      `json:"ptr"`
	Flags []bool                     `json:"flags"`
	Plain bool                       `json:"plain"`
}

func (f *strictBoolForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Opt, rule.In(true)),
		rule.Field(&f.Ptr, rule.NotIn(false)),
		rule.Field(&f.Flags, rule.Each(rule.Boolean)),
		rule.Field(&f.Plain, rule.Func(func(_ context.Context, field validation.Field) error {
			return field.Fail("must not bypass")
		})),
	)
}

type floatPrecisionForm struct {
	Cap    float64 `json:"cap"`
	Amount float64 `json:"amount"`
	Zero   float32 `json:"zero"`
	Rate   float32 `json:"rate"`
	Limit  float32 `json:"limit"`
	Score  float32 `json:"score"`
}

func (f *floatPrecisionForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Amount, rule.LT(&f.Cap)),
		rule.Field(&f.Rate, rule.GT(&f.Zero)),
		rule.Field(&f.Score, rule.LT(&f.Limit), rule.Max(float32(0.9999999))),
	)
}

type rateFloat32 float32
type amountFloat64 float64

type fractionalFloatIntegerForm struct {
	Raw32  float32       `json:"raw32"`
	Rate   rateFloat32   `json:"rate"`
	Amount amountFloat64 `json:"amount"`
}

func (f *fractionalFloatIntegerForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Raw32, rule.Integer),
		rule.Field(&f.Rate, rule.Integer),
		rule.Field(&f.Amount, rule.Integer),
	)
}

type uint64PrecisionForm struct {
	MaxCheck uint64          `json:"max_check"`
	InCheck  uint64          `json:"in_check"`
	Signed   int64           `json:"signed"`
	ExactDec numeric.Decimal `json:"exact_dec"`
}

func (f *uint64PrecisionForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.MaxCheck, rule.Max(uint64(9223372036854775808))),
		rule.Field(&f.InCheck, rule.In(uint64(9223372036854775808))),
	)
}

type numberTextRulesForm struct {
	Amount  numeric.Decimal `json:"amount"`
	ID      uint64          `json:"id"`
	Big     big.Int         `json:"big"`
	FloatIn float64         `json:"float_in"`
	Items   []int           `json:"items"`
}

func (f *numberTextRulesForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Amount,
			rule.Integer,
			rule.Digits(2),
			rule.AlphaNum,
			rule.NotRegex(`\.`),
			rule.EndsWith("0"),
			rule.DoesntEndWith("1"),
		),
		rule.Field(&f.ID, rule.Integer, rule.EndsWith("000"), rule.DoesntEndWith("5")),
		rule.Field(&f.Big, rule.Max(uint64(18446744073709551615))),
		rule.Field(&f.Items, rule.Each(rule.Distinct)),
	)
}

type bigIntHTTPForm struct {
	Big big.Int `json:"big"`
}

func (f *bigIntHTTPForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Big, rule.Max(uint64(18446744073709551615))),
	)
}

type largeDecimalForm struct {
	Amount numeric.Decimal `json:"amount"`
	Limit  numeric.Decimal `json:"limit"`
}

func (f *largeDecimalForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Amount, rule.Required, rule.Min(0), rule.LT(&f.Limit)),
		rule.Field(&f.Limit, rule.Required, rule.GT(&f.Amount)),
	)
}

// TestValidateChecksNumbersExactly checks that rules see the exact number a field binds, past float64 precision and without coercing text.
func TestValidateChecksNumbersExactly(t *testing.T) {
	t.Run("validate rejects coercion and precision bypass payloads", func(t *testing.T) {
		c := validateClient[transferForm](t)

		c.PostBody("/", "application/json", []byte(`{
			"from_account_id": 42,
			"to_account_id": "042",
			"account_ids": ["1", "01", "+1"],
			"flags": ["yes", "on", "TRUE"],
			"admin": "yes",
			"blocked_id": "+1",
			"starts_at": "2026-01-01T13:00:00+01:00",
			"ends_at": "2026-01-01T12:00:00Z",
			"amount": 100.00000000000000001,
			"limit": 9007199254740993
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid(
				"to_account_id",
				"account_ids", "account_ids.0", "account_ids.1", "account_ids.2",
				"flags", "flags.0", "flags.1", "flags.2",
				"admin",
				"blocked_id",
				"ends_at",
				"amount",
				"limit",
			)

		c.PostBody("/", "application/json", []byte(`{
			"from_account_id": 42,
			"to_account_id": "43",
			"account_ids": ["2", "3"],
			"flags": ["no"],
			"admin": "no",
			"blocked_id": "2",
			"starts_at": "2026-01-01T12:00:00Z",
			"ends_at": "2026-01-01T13:00:00Z",
			"amount": 100.00,
			"limit": 9007199254740992
		}`)).AssertNoContent()
	})

	t.Run("empty string does not coerce to bool false", func(t *testing.T) {
		c := validateClient[strictBoolForm](t)

		c.PostJSON("/", map[string]any{
			"opt":   "",
			"ptr":   "",
			"flags": []any{""},
			"plain": "",
		}).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"opt":     {"The opt field must be true or false."},
				"ptr":     {"The ptr field must be true or false."},
				"flags.0": {"The flags.0 field must be true or false."},
				"plain":   {"The plain field must be true or false."},
			})
	})

	t.Run("float64 and float32 rounding cannot bypass numeric comparisons", func(t *testing.T) {
		c := validateClient[floatPrecisionForm](t)

		c.PostBody("/", "application/json", []byte(`{
			"cap": 1,
			"amount": 0.99999999999999999,
			"zero": 0,
			"rate": 1e-50,
			"limit": 1,
			"score": 0.99999999
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("amount", "rate", "score")

		c.PostBody("/", "application/json", []byte(`{
			"cap": 1,
			"amount": 0.5,
			"zero": 0,
			"rate": 0.25,
			"limit": 1,
			"score": 0.5
		}`)).AssertNoContent()
	})

	t.Run("rule integer rejects fractional float32 and defined floats", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[fractionalFloatIntegerForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(form)
		}).WithHeader("Accept", "application/json")

		// Non-integer fractional floats that round to integers in float32/float64 must fail rule.Integer.
		c.PostBody("/", "application/json", []byte(`{
			"raw32": 16777216.5,
			"rate": 16777216.5,
			"amount": 9007199254740992.5
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("raw32", "rate", "amount")

		c.PostBody("/", "application/json", []byte(`{
			"raw32": 16777216,
			"rate": 42,
			"amount": 9007199254740992
		}`)).AssertOK()
	})

	t.Run("JSON uint64 exact precision and int64 underflow", func(t *testing.T) {
		// BindInto preserves exact uint64 values whose shortest-round-trip float64 string equals their text.
		cBind := client(t, func(r *web.Request) *web.Response {
			var payload struct {
				A   uint64          `json:"a"`
				B   uint64          `json:"b"`
				Dec numeric.Decimal `json:"dec"`
			}
			if err := r.BindInto(&payload); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]string{
				"a":   fmt.Sprint(payload.A),
				"b":   fmt.Sprint(payload.B),
				"dec": payload.Dec.String(),
			})
		}).WithHeader("Accept", "application/json")

		cBind.PostBody("/", "application/json", []byte(`{
			"a": 9223372036854776000,
			"b": 18446744073709550000,
			"dec": -9223372036854776000
		}`)).AssertOK().AssertJSON(map[string]string{
			"a":   "9223372036854776000",
			"b":   "18446744073709550000",
			"dec": "-9223372036854776000",
		})

		// Validate rejects 9223372036854776000 against Max(2^63) and In(2^63), and rejects -9223372036854776000 for int64.
		cVal := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[uint64PrecisionForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]string{
				"max_check": fmt.Sprint(form.MaxCheck),
				"in_check":  fmt.Sprint(form.InCheck),
				"signed":    fmt.Sprint(form.Signed),
				"exact_dec": form.ExactDec.String(),
			})
		}).WithHeader("Accept", "application/json")

		cVal.PostBody("/", "application/json", []byte(`{
			"max_check": 9223372036854776000,
			"in_check": 9223372036854776000,
			"signed": -9223372036854776000
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"max_check": {"The max check field must not be greater than 9223372036854775808."},
				"in_check":  {"The selected in check is invalid."},
				"signed":    {"The signed field must be an integer."},
			})

		// Exact boundary values (2^63 for uint64, -2^63 for int64) pass and preserve exact values.
		cVal.PostBody("/", "application/json", []byte(`{
			"max_check": 9223372036854775808,
			"in_check": 9223372036854775808,
			"signed": -9223372036854775808,
			"exact_dec": 9223372036854776000
		}`)).AssertOK().AssertJSON(map[string]string{
			"max_check": "9223372036854775808",
			"in_check":  "9223372036854775808",
			"signed":    "-9223372036854775808",
			"exact_dec": "9223372036854776000",
		})
	})

	t.Run("number text precision big int unmarshaler and bounded exponents", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[numberTextRulesForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"big": form.Big.String()})
		}).WithHeader("Accept", "application/json")

		// Decimal precision beyond float64 must fail Integer/Digits/AlphaNum/NotRegex/EndsWith/DoesntEndWith;
		// uint64 must use exact digits; Go-only underscore float must fail binding; huge exponent must not OOM.
		c.PostBody("/", "application/json", []byte(`{
			"amount": 10.000000000000000001,
			"id": 18446744073709551615,
			"big": 18446744073709551615,
			"float_in": "1_000",
			"items": ["1e1000000000", 1]
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("amount", "id", "float_in", "items.0")

		c.PostBody("/", "application/json", []byte(`{
			"float_in": "0x1p10"
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("float_in")
	})

	t.Run("big int validation in HTTP", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[bigIntHTTPForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"big": form.Big.String()})
		}).WithHeader("Accept", "application/json")

		c.PostBody("/", "application/json", []byte(`{"big": 1}`)).
			AssertOK().
			AssertJSON(map[string]any{"big": "1"})
		c.PostBody("/", "application/json", []byte(`{"big": 18446744073709551615}`)).
			AssertOK().
			AssertJSON(map[string]any{"big": "18446744073709551615"})
		c.PostBody("/", "application/json", []byte(`{"big": "18446744073709551616"}`)).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors.big", []string{"The big field must not be greater than 18446744073709551615."})
	})

	t.Run("large numeric decimal validation end to end", func(t *testing.T) {
		c := validateClient[largeDecimalForm](t)

		// 1e400 < 1e500 exceeds float64 range (~1.8e308) and must pass.
		assertRequests(t, c, []requestCase{
			{body: map[string]any{
				"amount": "1e400",
				"limit":  "1e500",
			}, status: http.StatusNoContent},
			{body: map[string]any{
				"amount": "1e500",
				"limit":  "1e400",
			}, status: http.StatusUnprocessableEntity, invalid: []string{"amount", "limit"}},
		})
	})

	t.Run("huge decimal mantissa rejected quickly in validate", func(t *testing.T) {
		type hugeForm struct {
			Amount numeric.Decimal `json:"amount"`
		}
		c := validateClient[hugeForm](t)

		huge := "0." + strings.Repeat("5", 500_000)
		start := time.Now()
		c.PostJSON("/", map[string]any{"amount": huge}).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("amount")
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("validating huge decimal took %v, want fast rejection", elapsed)
		}
	})
}
