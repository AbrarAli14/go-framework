package rule_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/numeric"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

// The fixtures in testdata hold the errors that Laravel's PHP framework
// reports for each rule and input, as the request decoder sees the input.
// Each test builds the same rules in Go and compares every field's
// messages.

// fixture is one case of a fixture file.
type fixture map[string]any

func (f fixture) text(key string) string {
	text, _ := f[key].(string)
	return text
}

func (f fixture) list(key string) []any {
	list, _ := f[key].([]any)
	return list
}

func (f fixture) texts(key string) []string {
	var texts []string
	for _, value := range f.list(key) {
		texts = append(texts, value.(string))
	}
	return texts
}

func (f fixture) input() map[string]any {
	input, _ := f["input"].(map[string]any)
	return input
}

func (f fixture) nullable() bool {
	nullable, _ := f["nullable"].(bool)
	return nullable
}

func (f fixture) expected() map[string][]string {
	errors, ok := f["expected_errors"].(map[string]any)
	if !ok {
		errors, _ = f["errors"].(map[string]any)
	}
	expected := map[string][]string{}
	for field, messages := range errors {
		for _, message := range messages.([]any) {
			expected[field] = append(expected[field], message.(string))
		}
	}
	return expected
}

// requestNumbers decodes numbers as a request does: a float64, or an int64
// for a whole number a float64 can't hold exactly. It sets float when a
// number is written as PHP writes a float that it turns into different
// text, such as 1.0, which PHP reads as "1" and a request as 1, or
// 100000000000000.0, which PHP reads as "1.0E+14".
func requestNumbers(float *bool) json.Options {
	return json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, value *any) error {
		if dec.PeekKind() != '0' {
			return errors.ErrUnsupported
		}
		raw, err := dec.ReadValue()
		if err != nil {
			return err
		}
		if integer, err := strconv.ParseInt(string(raw), 10, 64); err == nil && (integer > 1<<53 || integer < -1<<53) {
			*value = integer
			return nil
		}
		number, err := strconv.ParseFloat(string(raw), 64)
		digits := strings.Trim(strings.ReplaceAll(strings.TrimLeft(string(raw), "-"), ".", ""), "0")
		if strings.ContainsAny(string(raw), ".eE") && (strconv.FormatFloat(number, 'f', -1, 64) != string(raw) || len(digits) > 14) {
			*float = true
		}
		*value = number
		return err
	}))
}

// fixtures returns the cases of a fixture file, without those whose input
// has a float that PHP reads differently from a request.
func fixtures(t *testing.T, name string) []fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var values []jsontext.Value
	if err := json.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	var cases []fixture
	for _, value := range values {
		var f fixture
		var parts map[string]jsontext.Value
		var float, ignored bool
		if err := json.Unmarshal(value, &f, requestNumbers(&ignored)); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(value, &parts); err != nil {
			t.Fatal(err)
		}
		var input any
		if err := json.Unmarshal(parts["input"], &input, requestNumbers(&float)); err != nil {
			t.Fatal(err)
		}
		if !float {
			cases = append(cases, f)
		}
	}
	return cases
}

// classic is the Validator and input a fixture describes.
type classic struct {
	field string
	rules validation.Rules
	typ   reflect.Type
}

// check compares each fixture's errors with the errors of the Validator
// that build returns for it. build returns false to skip a case whose rule
// Go can't express.
//
// The rules skip a null field unless they are implicit, as though every
// field were nullable, so a case that sends null for a field that isn't
// nullable is skipped.
func check(t *testing.T, name string, build func(f fixture) (classic, bool)) {
	t.Helper()
	var failures []string
	ran := 0
	for _, f := range fixtures(t, name) {
		c, ok := build(f)
		if !ok {
			continue
		}
		if value, present := f.input()[c.field]; present && value == nil && !f.nullable() {
			continue
		}

		ran++
		target, invalid := bindClassic(c.typ, f.input())
		v := validation.Validator{Rules: c.rules}
		failed, err := v.Validate(context.Background(), validation.Input{Data: f.input(), Target: target, Invalid: invalid})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(f.expected(), errorMap(failed)); diff != "" {
			raw, _ := json.Marshal(f)
			failures = append(failures, fmt.Sprintf("%s (-want +got):\n%s", raw, diff))
		}
	}
	if ran == 0 {
		t.Fatalf("no cases of %s ran", name)
	}
	if len(failures) > 0 {
		t.Errorf("%d of %d cases of %s differ:\n%s", len(failures), ran, name, strings.Join(failures, "\n"))
	}
}

// bindClassic decodes input into a new instance of typ and returns any binding
// mismatches, matching how web.Bind prepares Target for Validator.Validate.
func bindClassic(typ reflect.Type, input map[string]any) (any, map[jsontext.Pointer]validation.Failure) {
	target := reflect.New(typ)
	elem := target.Elem()
	invalid := map[jsontext.Pointer]validation.Failure{}
	for i := range typ.NumField() {
		field := typ.Field(i)
		name := strings.TrimSuffix(field.Tag.Get("json"), ",omitzero")
		value, present := input[name]
		if !present || value == nil {
			continue
		}
		fv := elem.Field(i)
		switch {
		case field.Type == reflect.TypeFor[numeric.Decimal]():
			if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
				continue
			}
			var raw string
			switch value.(type) {
			case string, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, numeric.Decimal:
				raw = (validation.Field{Value: value}).String()
			default:
				invalid[jsontext.Pointer("").AppendToken(name)] = validation.Failure{Rule: "numeric"}
				continue
			}
			if dec, err := numeric.Parse(strings.TrimSpace(raw)); err == nil {
				fv.Set(reflect.ValueOf(dec))
			} else {
				invalid[jsontext.Pointer("").AppendToken(name)] = validation.Failure{Rule: "numeric"}
			}
		case field.Type.Kind() == reflect.Interface:
			fv.Set(reflect.ValueOf(value))
		case field.Type.Kind() == reflect.String:
			if text, ok := value.(string); ok {
				fv.SetString(text)
			} else {
				invalid[jsontext.Pointer("").AppendToken(name)] = validation.Failure{Rule: "string"}
			}
		case field.Type.Kind() == reflect.Float64:
			if text, ok := value.(string); ok && strings.TrimSpace(text) == "" {
				continue
			}
			if n, ok := (validation.Field{Value: value}).Number(); ok {
				fv.SetFloat(n)
			} else {
				invalid[jsontext.Pointer("").AppendToken(name)] = validation.Failure{Rule: "numeric"}
			}
		}
	}

	return target.Interface(), invalid
}

func number(value any) float64 {
	return value.(float64)
}

func integer(value any) int {
	return int(value.(float64))
}

type catalogText struct {
	TestValue string `json:"test_value"`
}

type catalogAny struct {
	TestValue any `json:"test_value"`
	Other     any `json:"other"`
}

func TestCatalogMatchesClassic(t *testing.T) {
	check(t, "catalog", func(f fixture) (classic, bool) {
		args := f.list("args")
		labels := map[string]string{}
		for field, label := range f["labels"].(map[string]any) {
			labels[field] = label.(string)
		}

		switch f.text("rule") {
		case "min_length":
			var s catalogText
			return classic{
				field: "test_value",
				typ:   reflect.TypeFor[catalogText](),
				rules: validation.For(&s, rule.Field(&s.TestValue, rule.String, rule.Min(number(args[0]))).Label(labels["test_value"])),
			}, true
		case "max_length":
			var s catalogText
			return classic{
				field: "test_value",
				typ:   reflect.TypeFor[catalogText](),
				rules: validation.For(&s, rule.Field(&s.TestValue, rule.String, rule.Max(number(args[0]))).Label(labels["test_value"])),
			}, true
		}

		var s catalogAny
		var r validation.Rule
		switch f.text("rule") {
		case "filled":
			r = rule.Filled
		case "present":
			r = rule.Present
		case "missing":
			r = rule.Missing
		case "prohibited":
			r = rule.Prohibited
		case "accepted":
			r = rule.Accepted
		case "declined":
			r = rule.Declined
		case "required":
			r = rule.Required
		case "string":
			r = rule.String
		case "confirmed":
			r = rule.Confirmed
		case "ascii":
			r = rule.ASCII
		case "alpha":
			r = rule.Alpha
		case "alpha_dash":
			r = rule.AlphaDash
		case "alpha_num":
			r = rule.AlphaNum
		case "lowercase":
			r = rule.Lowercase
		case "uppercase":
			r = rule.Uppercase
		case "hex_color":
			r = rule.HexColor
		case "ip":
			r = rule.IP
		case "ipv4":
			r = rule.IPv4
		case "ipv6":
			r = rule.IPv6
		case "mac_address":
			r = rule.MACAddress
		case "json":
			r = rule.JSON
		case "uuid":
			r = rule.UUID
		case "ulid":
			r = rule.ULID
		case "base64":
			r = rule.Base64
		case "digits":
			r = rule.Digits(integer(args[0]))
		case "min_digits":
			r = rule.MinDigits(integer(args[0]))
		case "max_digits":
			r = rule.MaxDigits(integer(args[0]))
		case "digits_between":
			r = rule.DigitsBetween(integer(args[0]), integer(args[1]))
		case "same", "different":
			// A map[string]any has no order, so two objects with the same
			// fields in another order are the same here.
			if _, object := f.input()["test_value"].(map[string]any); object {
				return classic{}, false
			}
			r = rule.Same(&s.Other)
			if f.text("rule") == "different" {
				r = rule.Different(&s.Other)
			}
		case "starts_with":
			r = rule.StartsWith(f.texts("args")...)
		case "ends_with":
			r = rule.EndsWith(f.texts("args")...)
		case "doesnt_start_with":
			r = rule.DoesntStartWith(f.texts("args")...)
		case "doesnt_end_with":
			r = rule.DoesntEndWith(f.texts("args")...)
		case "one_of":
			r = rule.In(f.texts("args")...)
		case "not_one_of":
			r = rule.NotIn(f.texts("args")...)
		case "accepted_if", "declined_if",
			"present_if", "present_unless", "present_with", "present_with_all",
			"missing_if", "missing_unless", "missing_with", "missing_with_all",
			"required_if", "required_unless", "required_if_accepted", "required_if_declined",
			"required_with", "required_with_all", "required_without", "required_without_all",
			"prohibited_if", "prohibited_unless", "prohibited_if_accepted", "prohibited_if_declined", "prohibits":
			// Conditional rules are expressed with rule.When in Go.
			return classic{}, false
		default:
			panic("unknown fixture rule " + f.text("rule"))
		}

		return classic{
			field: "test_value",
			typ:   reflect.TypeFor[catalogAny](),
			rules: validation.For(&s,
				rule.Field(&s.TestValue, r).Label(labels["test_value"]),
				rule.Field(&s.Other).Label(labels["other"]),
			),
		}, true
	})
}

type compareInput struct {
	Maximum numeric.Decimal `json:"maximum"`
	Minimum numeric.Decimal `json:"minimum"`
}

func TestComparisonsMatchClassic(t *testing.T) {
	check(t, "comparisons", func(f fixture) (classic, bool) {
		var s compareInput
		var r validation.Rule
		switch f.text("rule") {
		case "gt":
			r = rule.GT(&s.Minimum)
		case "gte":
			r = rule.GTE(&s.Minimum)
		case "lt":
			r = rule.LT(&s.Minimum)
		case "lte":
			r = rule.LTE(&s.Minimum)
		}
		return classic{
			field: "maximum",
			typ:   reflect.TypeFor[compareInput](),
			rules: validation.For(&s,
				rule.Field(&s.Maximum, r).Label("Maximum price"),
				rule.Field(&s.Minimum).Label("Minimum price"),
			),
		}, true
	})
}

type quantityInput struct {
	Quantity float64 `json:"quantity"`
}

func TestNumericBoundsMatchClassic(t *testing.T) {
	check(t, "numeric", func(f fixture) (classic, bool) {
		args := f.list("args")
		bound := func(i int) (float64, bool) {
			if text, ok := args[i].(string); ok {
				// A bound past float64's precision can't be a Go number.
				n, err := strconv.ParseFloat(text, 64)
				return n, err == nil && strconv.FormatFloat(n, 'f', -1, 64) == text
			}
			return number(args[i]), true
		}
		low, ok := bound(0)
		if !ok {
			return classic{}, false
		}
		var r validation.Rule
		switch f.text("rule") {
		case "min_value":
			r = rule.Min(low)
		case "max_value":
			r = rule.Max(low)
		case "between":
			high, ok := bound(1)
			if !ok {
				return classic{}, false
			}
			r = rule.Between(low, high)
		}
		var s quantityInput
		return classic{
			field: "quantity",
			typ:   reflect.TypeFor[quantityInput](),
			rules: validation.For(&s, rule.Field(&s.Quantity, r).Label("Quantity")),
		}, true
	})
}

type amountInput struct {
	Amount any `json:"amount"`
}

func TestDecimalsMatchClassic(t *testing.T) {
	check(t, "decimals", func(f fixture) (classic, bool) {
		args := f.list("args")
		var r validation.Rule
		switch {
		case f.text("rule") == "multiple_of":
			r = rule.MultipleOf(number(args[0]))
		case len(args) == 1:
			r = rule.Decimal(integer(args[0]))
		default:
			r = rule.DecimalBetween(integer(args[0]), integer(args[1]))
		}
		var s amountInput
		return classic{
			field: "amount",
			typ:   reflect.TypeFor[amountInput](),
			rules: validation.For(&s, rule.Field(&s.Amount, r).Label("Amount")),
		}, true
	})
}

type valueInput struct {
	Value any `json:"value"`
}

func TestMembershipMatchesClassic(t *testing.T) {
	check(t, "membership", func(f fixture) (classic, bool) {
		r := rule.Contains(f.texts("values")...)
		if f.text("rule") == "doesnt_contain" {
			r = rule.DoesntContain(f.texts("values")...)
		}
		var s valueInput
		return classic{
			field: "value",
			typ:   reflect.TypeFor[valueInput](),
			rules: validation.For(&s, rule.Field(&s.Value, r).Label("Values")),
		}, true
	})
}

func TestShapesMatchClassic(t *testing.T) {
	check(t, "shapes", func(f fixture) (classic, bool) {
		var r rule.Check
		switch f.text("rule") {
		case "list":
			// A map has no order, so it can't tell {"1":…,"0":…}, which
			// isn't a list, from {"0":…,"1":…}, which is.
			if object, ok := f.input()["value"].(map[string]any); ok && len(object) > 1 {
				return classic{}, false
			}
			r = rule.List
		case "allowed_keys":
			// A map has no order, so the keys that :unexpected names can't
			// follow the request's order when there are several.
			if object, ok := f.input()["value"].(map[string]any); ok && len(object) > 1 && f.text("message") != "" {
				return classic{}, false
			}
			r = rule.AllowedKeys(f.texts("keys")...)
		case "required_keys":
			r = rule.RequiredKeys(f.texts("keys")...)
		}
		if message := f.text("message"); message != "" {
			r = r.Message(message)
		}
		var s valueInput
		return classic{
			field: "value",
			typ:   reflect.TypeFor[valueInput](),
			rules: validation.For(&s, rule.Field(&s.Value, r).Label("Preferences")),
		}, true
	})
}

func TestPatternsMatchClassic(t *testing.T) {
	check(t, "patterns", func(f fixture) (classic, bool) {
		var r validation.Rule
		switch argument := f["argument"]; f.text("rule") {
		case "uuid":
			r = rule.UUID
			if argument != nil {
				r = rule.UUIDVersion(integer(argument))
			}
		case "regex":
			r = rule.Regex(argument.(string))
		case "not_regex":
			r = rule.NotRegex(argument.(string))
		}
		var s valueInput
		return classic{
			field: "value",
			typ:   reflect.TypeFor[valueInput](),
			rules: validation.For(&s, rule.Field(&s.Value, r).Label("Value")),
		}, true
	})
}

type contactInput struct {
	Contact any `json:"contact"`
}

func TestAddressesMatchClassic(t *testing.T) {
	check(t, "addresses", func(f fixture) (classic, bool) {
		r := rule.Email
		if f.text("rule") == "url" {
			r = rule.URL
			if schemes := f.texts("schemes"); len(schemes) > 0 {
				r = rule.URLSchemes(schemes...)
			}
		}
		var s contactInput
		return classic{
			field: "contact",
			typ:   reflect.TypeFor[contactInput](),
			rules: validation.For(&s, rule.Field(&s.Contact, r).Label("Contact address")),
		}, true
	})
}

type dateInput struct {
	EventDate any `json:"event_date"`
	StartsOn  any `json:"starts_on"`
}

func TestDatesMatchClassic(t *testing.T) {
	check(t, "dates", func(f fixture) (classic, bool) {
		var s dateInput
		var r validation.Rule
		switch f.text("rule") {
		case "date":
			r = rule.Date
		case "after":
			r = rule.After(&s.StartsOn)
		case "after_or_equal":
			r = rule.AfterOrEqual(&s.StartsOn)
		case "before":
			r = rule.Before(&s.StartsOn)
		case "before_or_equal":
			r = rule.BeforeOrEqual(&s.StartsOn)
		}
		return classic{
			field: "event_date",
			typ:   reflect.TypeFor[dateInput](),
			rules: validation.For(&s,
				rule.Field(&s.EventDate, r).Label("Event date"),
				rule.Field(&s.StartsOn).Label("Start date"),
			),
		}, true
	})
}

type dateTimeInput struct {
	EventTime any `json:"event_time"`
	StartsAt  any `json:"starts_at"`
}

func TestDateTimesMatchClassic(t *testing.T) {
	check(t, "datetime", func(f fixture) (classic, bool) {
		var s dateTimeInput
		rules := []validation.Rule{rule.Bail, rule.DateTime}
		switch f.text("rule") {
		case "after":
			rules = append(rules, rule.After(&s.StartsAt))
		case "after_or_equal":
			rules = append(rules, rule.AfterOrEqual(&s.StartsAt))
		case "before":
			rules = append(rules, rule.Before(&s.StartsAt))
		case "before_or_equal":
			rules = append(rules, rule.BeforeOrEqual(&s.StartsAt))
		}
		return classic{
			field: "event_time",
			typ:   reflect.TypeFor[dateTimeInput](),
			rules: validation.For(&s,
				rule.Field(&s.EventTime, rules...).Label("Event time"),
				rule.Field(&s.StartsAt).Label("Start time"),
			),
		}, true
	})
}
