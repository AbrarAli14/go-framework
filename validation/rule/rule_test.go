package rule_test

import (
	"context"
	"encoding"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/scalar"
	"go.laravel.com/laraveltest"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

type item struct {
	SKU      string   `json:"sku"`
	Quantity int      `json:"quantity"`
	Price    float64  `json:"price"`
	Cost     float64  `json:"cost"`
	Tags     []string `json:"tags"`
}

type status int

const (
	draft status = iota
	published
)

func (s status) String() string {
	return [...]string{"Draft", "Published"}[s]
}

type plan int

const (
	basic plan = iota
	pro
)

func (p plan) MarshalText() ([]byte, error) {
	return []byte([...]string{"basic", "pro"}[p]), nil
}

type order struct {
	Name         string            `json:"name"`
	Bio          *string           `json:"bio"`
	Age          int               `json:"age"`
	Agree        bool              `json:"agree"`
	Tags         []string          `json:"tags"`
	Items        []item            `json:"items"`
	Delivery     string            `json:"delivery"`
	Street       string            `json:"street"`
	Password     string            `json:"password"`
	StartsOn     string            `json:"starts_on"`
	EndsOn       string            `json:"ends_on"`
	Email        string            `json:"email"`
	Anything     any               `json:"anything"`
	Minimum      int               `json:"minimum"`
	Maximum      int               `json:"maximum"`
	Confirmation string            `json:"password_confirmation"`
	Status       status            `json:"status"`
	Plan         plan              `json:"plan"`
	FirstName    string            `json:"firstName"`
	Preferences  map[string]string `json:"preferences"`
}

// orderRules builds Rules for an order struct with validation.For.
func orderRules(build func(o *order) []validation.FieldRules) validation.Rules {
	var o order

	return validation.For(&o, build(&o)...)
}

// validate returns each failing field's messages for an order.
func validate(t *testing.T, rules validation.Rules, data map[string]any) map[string][]string {
	t.Helper()

	return validateAs(t, reflect.TypeFor[order](), rules, data)
}

func errorMap(errs validation.Errors) map[string][]string {
	got := map[string][]string{}
	for _, field := range errs {
		got[field.Field] = field.Messages
	}

	return got
}

func expectPanic(t *testing.T, want string, fn func()) {
	t.Helper()
	defer func() {
		value := recover()
		if value == nil || !strings.Contains(fmt.Sprint(value), want) {
			t.Errorf("recovered %v, want panic containing %q", value, want)
		}
	}()
	fn()
}

// validateAs binds data into a new instance of typ and validates it.
func validateAs(t *testing.T, typ reflect.Type, rules validation.Rules, data map[string]any) map[string][]string {
	t.Helper()

	target := bindTestTarget(typ, data)
	return errorMap(mustValidate(t, rules, validation.Input{Data: data, Target: target}))
}

// bindTestTarget populates a fresh struct pointer of typ from data for unit
// tests that exercise rules with raw map inputs.
func bindTestTarget(typ reflect.Type, data map[string]any) any {
	ptr := reflect.New(typ)
	bindTestValue(ptr.Elem(), data)

	return ptr.Interface()
}

var testTextUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()

func bindTestValue(dst reflect.Value, val any) {
	if val == nil {
		return
	}
	if dot.Sometimes(dst.Type()) {
		dst.Field(1).SetBool(true)
		bindTestValue(dst.Field(0), val)
		return
	}
	if dst.Kind() == reflect.Pointer {
		dst.Set(reflect.New(dst.Type().Elem()))
		bindTestValue(dst.Elem(), val)
		return
	}
	if dst.CanAddr() && dst.Addr().Type().Implements(testTextUnmarshaler) {
		if rv := reflect.ValueOf(val); rv.Type().AssignableTo(dst.Type()) {
			dst.Set(rv)
			return
		}
		text := (validation.Field{Value: val}).String()
		_ = dst.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(text))
		return
	}
	switch dst.Kind() {
	case reflect.Interface:
		if dst.NumMethod() == 0 {
			dst.Set(reflect.ValueOf(val))
		}
	case reflect.String:
		if s, ok := val.(string); ok {
			dst.SetString(s)
		}
	case reflect.Bool:
		if b, ok := scalar.ParseBool(val); ok {
			dst.SetBool(b)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if n, ok := scalar.ParseInt(val, ""); ok && !dst.OverflowInt(n) {
			dst.SetInt(n)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if n, neg, ok := scalar.ParseUint(val, ""); !neg && ok && !dst.OverflowUint(n) {
			dst.SetUint(n)
		}
	case reflect.Float32, reflect.Float64:
		if n, ok := (validation.Field{Value: val}).Number(); ok && !dst.OverflowFloat(n) {
			dst.SetFloat(n)
		}
	case reflect.Slice:
		if list, ok := val.([]any); ok {
			s := reflect.MakeSlice(dst.Type(), len(list), len(list))
			for i, item := range list {
				bindTestValue(s.Index(i), item)
			}
			dst.Set(s)
		}
	case reflect.Array:
		if list, ok := val.([]any); ok {
			for i := 0; i < len(list) && i < dst.Len(); i++ {
				bindTestValue(dst.Index(i), list[i])
			}
		}
	case reflect.Map:
		if m, ok := val.(map[string]any); ok && dst.Type().Key().Kind() == reflect.String {
			out := reflect.MakeMapWithSize(dst.Type(), len(m))
			for k, item := range m {
				elem := reflect.New(dst.Type().Elem()).Elem()
				bindTestValue(elem, item)
				out.SetMapIndex(reflect.ValueOf(k).Convert(dst.Type().Key()), elem)
			}
			dst.Set(out)
		}
	case reflect.Struct:
		if rv := reflect.ValueOf(val); rv.Type().AssignableTo(dst.Type()) {
			dst.Set(rv)
			return
		}
		if m, ok := val.(map[string]any); ok {
			for _, f := range dot.Fields(dst.Type()) {
				raw, present := m[f.Name]
				if !present {
					continue
				}
				fv, err := dst.FieldByIndexErr(f.Index)
				if err != nil {
					continue
				}
				bindTestValue(fv, raw)
			}
		}
	}
}

// mustValidate validates in against rules, or the target's own rules when
// rules is empty, and fails the test if validation can't complete.
func mustValidate(t *testing.T, rules validation.Rules, in validation.Input) validation.Errors {
	t.Helper()

	errs, err := validation.Validator{Rules: rules}.Validate(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}

	return errs
}

// validateTarget validates data against a bound struct pointer target.
func validateTarget(t *testing.T, target any, data map[string]any) map[string][]string {
	t.Helper()

	return errorMap(mustValidate(t, validation.Rules{}, validation.Input{Data: data, Target: target}))
}

func TestRules(t *testing.T) {
	for _, test := range []struct {
		name  string
		rules validation.Rules
		data  map[string]any
		want  map[string][]string
	}{
		{
			name: "required fails missing, null, and blank values",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Name, rule.Required),
					rule.Field(&o.Bio, rule.Required),
					rule.Field(&o.Email, rule.Required),
				}
			}),
			data: map[string]any{"bio": nil, "email": "   "},
			want: map[string][]string{
				"name":  {"The name field is required."},
				"bio":   {"The bio field is required."},
				"email": {"The email field is required."},
			},
		},
		{
			name: "required passes zero and false",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Age, rule.Required),
					rule.Field(&o.Agree, rule.Required),
				}
			}),
			data: map[string]any{"age": 0.0, "agree": false},
			want: map[string][]string{},
		},
		{
			name: "other rules skip a missing or null field",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Bio, rule.Max(3)),
					rule.Field(&o.Email, rule.Email),
				}
			}),
			data: map[string]any{"bio": nil},
			want: map[string][]string{},
		},
		{
			name: "max measures text in characters, not bytes",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Name, rule.Max(5))}
			}),
			data: map[string]any{"name": "héllo"},
			want: map[string][]string{},
		},
		{
			name: "max measures a number field by its value, even from a form",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Age, rule.Max(120)),
					rule.Field(&o.Name, rule.Max(2)),
				}
			}),
			data: map[string]any{"age": "150", "name": "150"},
			want: map[string][]string{
				"age":  {"The age field must not be greater than 120."},
				"name": {"The name field must not be greater than 2 characters."},
			},
		},
		{
			name: "min counts a list's items",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Tags, rule.Min(2))}
			}),
			data: map[string]any{"tags": []any{"go"}},
			want: map[string][]string{"tags": {"The tags field must have at least 2 items."}},
		},
		{
			name: "a field of type any is measured by its value",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Anything, rule.Max(3))}
			}),
			data: map[string]any{"anything": 10.0},
			want: map[string][]string{"anything": {"The anything field must not be greater than 3."}},
		},
		{
			name: "each over no items checks nothing",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Tags, rule.Each(rule.Required))}
			}),
			data: map[string]any{},
			want: map[string][]string{},
		},
		{
			name: "every rule that fails reports, until a presence rule fails",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Name, rule.Min(5), rule.Alpha),
					rule.Field(&o.Email, rule.Required, rule.Email),
				}
			}),
			data: map[string]any{"name": "ab1"},
			want: map[string][]string{
				"name":  {"The name field must be at least 5 characters.", "The name field must only contain letters."},
				"email": {"The email field is required."},
			},
		},
		{
			name: "bail stops at the field's first failure",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Name, rule.Bail, rule.Min(5), rule.Alpha)}
			}),
			data: map[string]any{"name": "ab1"},
			want: map[string][]string{"name": {"The name field must be at least 5 characters."}},
		},
		{
			name: "when applies rules only when true, including bail",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Street, rule.When(true, rule.Required)),
					rule.Field(&o.Name, rule.When(false, rule.Bail), rule.Min(5), rule.Alpha),
					rule.Field(&o.Email, rule.When(false, rule.Required)),
				}
			}),
			data: map[string]any{"name": "ab1"},
			want: map[string][]string{
				"street": {"The street field is required."},
				"name":   {"The name field must be at least 5 characters.", "The name field must only contain letters."},
			},
		},
		{
			name: "confirmed compares with the _confirmation field",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Password, rule.Confirmed)}
			}),
			data: map[string]any{"password": "secret", "password_confirmation": "secrets"},
			want: map[string][]string{"password": {"The password field confirmation does not match."}},
		},
		{
			name: "distinct marks every repeated item",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Tags, rule.Each(rule.Distinct))}
			}),
			data: map[string]any{"tags": []any{"go", "php", "go"}},
			want: map[string][]string{
				"tags.0": {"The tags.0 field has a duplicate value."},
				"tags.2": {"The tags.2 field has a duplicate value."},
			},
		},
		{
			name: "in checks every item of a list",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Tags, rule.In("go", "rust"))}
			}),
			data: map[string]any{"tags": []any{"go", "php"}},
			want: map[string][]string{"tags": {"The selected tags is invalid."}},
		},
		{
			name: "in compares a number with its value, not its String method",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Status, rule.In(draft, published))}
			}),
			data: map[string]any{"status": 1.0},
			want: map[string][]string{},
		},
		{
			name: "in compares a value that marshals as text with its text",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Plan, rule.In(basic, pro))}
			}),
			data: map[string]any{"plan": "pro"},
			want: map[string][]string{},
		},
		{
			name: "dates compare with another field's",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.EndsOn, rule.Date, rule.After(&o.StartsOn))}
			}),
			data: map[string]any{"starts_on": "2026-03-01", "ends_on": "2026-02-28"},
			want: map[string][]string{"ends_on": {"The ends on field must be a date after starts on."}},
		},
		{
			name: "date rejects a day that doesn't exist",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.StartsOn, rule.Date)}
			}),
			data: map[string]any{"starts_on": "2026-02-29"},
			want: map[string][]string{"starts_on": {"The starts on field must be a valid date."}},
		},
		{
			name: "gte compares numbers by value",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Maximum, rule.GTE(&o.Minimum))}
			}),
			data: map[string]any{"minimum": "10", "maximum": "9"},
			want: map[string][]string{"maximum": {"The maximum field must be greater than or equal to 10."}},
		},
		{
			name: "email rejects a display name",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Email, rule.Email)}
			}),
			data: map[string]any{"email": "Taylor <taylor@example.com>"},
			want: map[string][]string{"email": {"The email field must be a valid email address."}},
		},
		{
			name: "starts with lists the prefixes",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Name, rule.StartsWith("+1", "+44"))}
			}),
			data: map[string]any{"name": "+33 1"},
			want: map[string][]string{"name": {"The name field must start with one of the following: +1, +44."}},
		},
		{
			name: "decimal counts places",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Anything, rule.Decimal(2))}
			}),
			data: map[string]any{"anything": "9.9"},
			want: map[string][]string{"anything": {"The anything field must have 2 decimal places."}},
		},
		{
			name: "numeric fails text that isn't a finite number",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Anything, rule.Numeric),
					rule.Field(&o.Name, rule.Numeric),
				}
			}),
			data: map[string]any{"anything": "Infinity", "name": "NaN"},
			want: map[string][]string{
				"anything": {"The anything field must be a number."},
				"name":     {"The name field must be a number."},
			},
		},
		{
			name: "integer passes text with white space around a whole number, as Bind does",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Anything, rule.Integer),
					rule.Field(&o.Name, rule.Integer),
					rule.Field(&o.Email, rule.Integer),
				}
			}),
			data: map[string]any{"anything": " 42", "name": "\t42\n", "email": "4 2"},
			want: map[string][]string{"email": {"The email field must be an integer."}},
		},
		{
			name: "integer fails leading zeros and numbers past int64, as PHP's filter_var does",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Anything, rule.Each(rule.Integer))}
			}),
			data: map[string]any{"anything": []any{"0", "-0", "+42", "-7", "042", "00", "-042", 1e20, 42.0}},
			want: map[string][]string{
				"anything.4": {"The anything.4 field must be an integer."},
				"anything.5": {"The anything.5 field must be an integer."},
				"anything.6": {"The anything.6 field must be an integer."},
				"anything.7": {"The anything.7 field must be an integer."},
			},
		},
		{
			name: "a camel case path reads as lowercase words",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.FirstName, rule.Required),
					rule.Field(&o.StartsOn, rule.Required),
				}
			}),
			data: map[string]any{},
			want: map[string][]string{
				"firstName": {"The first name field is required."},
				"starts_on": {"The starts on field is required."},
			},
		},
		{
			name: "allowed keys fails a key it doesn't list",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Preferences, rule.AllowedKeys("theme", "locale"))}
			}),
			data: map[string]any{"preferences": map[string]any{"theme": "dark", "admin": "1"}},
			want: map[string][]string{"preferences": {"The preferences field must only contain the following keys: theme, locale."}},
		},
		{
			name: "required keys fails without every key, and allowed keys passes a subset",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Preferences, rule.AllowedKeys("theme", "locale"), rule.RequiredKeys("theme"))}
			}),
			data: map[string]any{"preferences": map[string]any{"locale": "en"}},
			want: map[string][]string{"preferences": {"The preferences field must contain entries for: theme."}},
		},
		{
			name: "a prohibited rule that fails doesn't stop the field's later rules",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Email, rule.Prohibited, rule.Email),
					rule.Field(&o.Password, rule.Missing, rule.Email),
				}
			}),
			data: map[string]any{"email": "abc", "password": "abc"},
			want: map[string][]string{
				"email":    {"The email field is prohibited.", "The email field must be a valid email address."},
				"password": {"The password field must be missing."},
			},
		},
		{
			name: "a field shows each message once",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{
					rule.Field(&o.Name, rule.Max(3), rule.Max(3)),
					rule.Field(&o.Tags, rule.Each(rule.Max(3), rule.Max(3))),
				}
			}),
			data: map[string]any{"name": "Taylor", "tags": []any{"toolong"}},
			want: map[string][]string{
				"name":   {"The name field must not be greater than 3 characters."},
				"tags.0": {"The tags.0 field must not be greater than 3 characters."},
			},
		},
		{
			name: "accepted passes a checked box",
			rules: orderRules(func(o *order) []validation.FieldRules {
				return []validation.FieldRules{rule.Field(&o.Agree, rule.Accepted)}
			}),
			data: map[string]any{"agree": "on"},
			want: map[string][]string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if diff := cmp.Diff(test.want, validate(t, test.rules, test.data)); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})
	}
}

type orderedItem struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

func (i *orderedItem) Rules() validation.Rules {
	return validation.For(i,
		rule.Field(&i.Quantity, rule.Min(1)),
		rule.Field(&i.SKU, rule.Required),
	)
}

type orderedOrder struct {
	Name  string        `json:"name"`
	Items []orderedItem `json:"items"`
	Email string        `json:"email"`
}

func (o *orderedOrder) Rules() validation.Rules {
	return validation.For(o,
		rule.Field(&o.Email, rule.Required),
		rule.Field(&o.Name, rule.Required),
	)
}

func TestFieldsAreOrderedLikeTheStruct(t *testing.T) {
	items := make([]orderedItem, 11)
	failed := mustValidate(t, validation.Rules{}, validation.Input{
		Target: &orderedOrder{Items: items},
	})

	var paths []string
	for _, field := range failed {
		paths = append(paths, field.Field)
	}
	// items.10 follows items.9, and quantity follows sku as in the struct.
	want := "name,items.0.sku,items.0.quantity,items.1.sku"
	if got := strings.Join(paths[:4], ","); got != want {
		t.Errorf("fields begin %s, want %s", got, want)
	}
	if got := strings.Join(paths[len(paths)-3:], ","); got != "items.10.sku,items.10.quantity,email" {
		t.Errorf("fields end %s", got)
	}
}

type labeledItem struct {
	SKU  string   `json:"sku"`
	Tags []string `json:"tags"`
}

func (i *labeledItem) Rules() validation.Rules {
	return validation.For(i,
		rule.Field(&i.SKU, rule.Required.Message("Item #:position needs a SKU.")),
		rule.Field(&i.Tags, rule.Each(rule.Required.Message("Tag #:position can't be blank.")).Label("tag")),
	)
}

type labeledOrder struct {
	Name  string        `json:"name"`
	Items []labeledItem `json:"items"`
	Email string        `json:"email"`
}

func (o *labeledOrder) Rules() validation.Rules {
	return validation.For(o,
		rule.Field(&o.Name, rule.Required.Message("Tell us your name."), rule.Min(3)),
		rule.Field(&o.Email, rule.Required).Label("email address"),
	)
}

func TestMessagesAndLabelsReplaceTheDefaults(t *testing.T) {
	target := &labeledOrder{
		Items: []labeledItem{{}, {Tags: []string{"", "go"}}},
	}
	failed := mustValidate(t, validation.Rules{}, validation.Input{
		Data:   map[string]any{"items": []any{map[string]any{}, map[string]any{"tags": []any{nil, "go"}}}},
		Target: target,
	})

	want := validation.Errors{
		{Field: "name", Messages: []string{"Tell us your name."}},
		{Field: "items.0.sku", Messages: []string{"Item #1 needs a SKU."}},
		{Field: "items.1.sku", Messages: []string{"Item #2 needs a SKU."}},
		{Field: "items.1.tags.0", Messages: []string{"Tag #1 can't be blank."}},
		{Field: "email", Messages: []string{"The email address field is required."}},
	}
	if diff := cmp.Diff(want, failed); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type importedUser struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (u *importedUser) Rules() validation.Rules {
	return validation.For(u,
		rule.Field(&u.Name, rule.Required.Message("Every row needs a name.")),
		rule.Field(&u.Email, rule.Required).Label("email address"),
	)
}

func TestAValidatorReadsTheRulesOfItsTarget(t *testing.T) {
	in := validation.Input{Target: &importedUser{}}

	failed := mustValidate(t, validation.Rules{}, in)
	want := validation.Errors{
		{Field: "name", Messages: []string{"Every row needs a name."}},
		{Field: "email", Messages: []string{"The email address field is required."}},
	}
	if diff := cmp.Diff(want, failed); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}

	// Explicit Validator.Rules replaces the target's own Rules.
	var u importedUser
	failed = mustValidate(t, validation.For(&u, rule.Field(&u.Email, rule.Required).Label("work email")), in)
	want = validation.Errors{{Field: "email", Messages: []string{"The work email field is required."}}}
	if diff := cmp.Diff(want, failed); diff != "" {
		t.Errorf("errors with the validator's own rules differ (-want +got):\n%s", diff)
	}
}

func TestValidateHelperChecksStructsDirectly(t *testing.T) {
	t.Run("runs Rules method on target", func(t *testing.T) {
		var u importedUser
		failed, err := validation.Validate(t.Context(), &u)
		if err != nil {
			t.Fatalf("Validate returned unexpected error: %v", err)
		}
		want := validation.Errors{
			{Field: "name", Messages: []string{"Every row needs a name."}},
			{Field: "email", Messages: []string{"The email address field is required."}},
		}
		if diff := cmp.Diff(want, failed); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}

		valid := importedUser{Name: "Taylor", Email: "taylor@laravel.com"}
		failed, err = validation.Validate(t.Context(), &valid)
		if err != nil {
			t.Fatalf("Validate returned unexpected error: %v", err)
		}
		if len(failed) != 0 {
			t.Errorf("valid struct failed with %v", failed)
		}
	})

	t.Run("validates ad-hoc struct with inline rules", func(t *testing.T) {
		type row struct {
			Name     string `json:"name"`
			Email    string `json:"email"`
			Confirm  string `json:"confirm"`
			Internal string `json:"internal"`
		}

		r := row{
			Name:    "",
			Email:   "not-an-email",
			Confirm: "other@example.com",
		}
		failed, err := validation.Validate(t.Context(), &r,
			rule.Field(&r.Name, rule.Required),
			rule.Field(&r.Email, rule.Required, rule.Email),
			rule.Field(&r.Confirm, rule.Same(&r.Email)),
		)
		if err != nil {
			t.Fatalf("Validate returned unexpected error: %v", err)
		}
		want := validation.Errors{
			{Field: "name", Messages: []string{"The name field is required."}},
			{Field: "email", Messages: []string{"The email field must be a valid email address."}},
			{Field: "confirm", Messages: []string{"The confirm field must match email."}},
		}
		if diff := cmp.Diff(want, failed); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("inline rules replace root Rules while nested Rules still run", func(t *testing.T) {
		type batch struct {
			Title string       `json:"title"`
			Owner importedUser `json:"owner"`
		}

		var u importedUser
		failed, err := validation.Validate(t.Context(), &u,
			rule.Field(&u.Email, rule.Required).Label("work email"),
		)
		if err != nil {
			t.Fatalf("Validate returned unexpected error: %v", err)
		}
		want := validation.Errors{{Field: "email", Messages: []string{"The work email field is required."}}}
		if diff := cmp.Diff(want, failed); diff != "" {
			t.Errorf("override errors differ (-want +got):\n%s", diff)
		}

		var b batch
		failed, err = validation.Validate(t.Context(), &b,
			rule.Field(&b.Title, rule.Required),
		)
		if err != nil {
			t.Fatalf("Validate returned unexpected error: %v", err)
		}
		want = validation.Errors{
			{Field: "title", Messages: []string{"The title field is required."}},
			{Field: "owner.name", Messages: []string{"Every row needs a name."}},
			{Field: "owner.email", Messages: []string{"The email address field is required."}},
		}
		if diff := cmp.Diff(want, failed); diff != "" {
			t.Errorf("nested errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("propagates non-failure rule errors", func(t *testing.T) {
		broken := errors.New("db offline")
		var o order
		o.Name = "x"
		_, err := validation.Validate(t.Context(), &o,
			rule.Field(&o.Name, rule.Func(func(context.Context, validation.Field) error { return broken })),
		)
		if !errors.Is(err, broken) {
			t.Errorf("got error %v, want %v", err, broken)
		}
	})

	t.Run("panics on nil or non-struct target", func(t *testing.T) {
		expectPanic(t, "validation: Validate requires a non-nil pointer to a struct", func() {
			var u *importedUser
			_, _ = validation.Validate(t.Context(), u)
		})
		expectPanic(t, "validation: Validate requires a pointer to a struct", func() {
			n := 42
			_, _ = validation.Validate(t.Context(), &n)
		})
		expectPanic(t, "validation: Validate requires a pointer to a struct", func() {
			var x any = importedUser{}
			_, _ = validation.Validate(t.Context(), &x)
		})
	})
}

func TestAllowedKeysNamesTheUnexpectedKeys(t *testing.T) {
	o := order{Preferences: map[string]string{"theme": "dark", "admin": "1", "root": "1"}}
	failed := mustValidate(t, validation.For(&o, rule.Field(&o.Preferences, rule.AllowedKeys("theme").Message("Unknown :attribute: :unexpected."))), validation.Input{
		Target: &o,
	})

	if got := failed.Messages("preferences"); !slices.Equal(got, []string{"Unknown preferences: admin, root."}) {
		t.Errorf("messages are %q", got)
	}
}

func TestURLRejectsMalformedHosts(t *testing.T) {
	type form struct {
		Link string `json:"link"`
	}
	for _, raw := range []string{
		"http://:80",
		"http://:",
		"http://user@:",
		"https://user:pass@:443/path",
		"http://...",
		"http://foo..bar",
		"http://-example.com",
		"http://example-.com",
		"http://.",
	} {
		f := &form{Link: raw}
		errs := mustValidate(t, validation.For(f, rule.Field(&f.Link, rule.URL)), validation.Input{
			Data:   map[string]any{"link": raw},
			Target: f,
		})
		if len(errs.Messages("link")) == 0 {
			t.Errorf("rule.URL accepted malformed URL %q", raw)
		}
	}
}

func TestCustomRulesAndRuleMessageWrapper(t *testing.T) {
	reserved := rule.Func(func(_ context.Context, field validation.Field) error {
		if field.String() == "admin" {
			return field.Fail("The :attribute is reserved.")
		}
		return nil
	})
	broken := errors.New("the coupon service is down")
	failing := rule.Func(func(context.Context, validation.Field) error { return broken })

	got := validate(t, orderRules(func(o *order) []validation.FieldRules {
		return []validation.FieldRules{
			rule.Field(&o.Name, reserved),
			rule.Field(&o.Email, rule.Message(reserved, "Pick a different :attribute.")),
		}
	}), map[string]any{"name": "admin", "email": "admin"})
	want := map[string][]string{
		"name":  {"The name is reserved."},
		"email": {"Pick a different email."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}

	o := order{Name: "x"}
	_, err := validation.Validator{
		Rules: validation.For(&o, rule.Field(&o.Name, failing)),
	}.Validate(t.Context(), validation.Input{Target: &o})
	if !errors.Is(err, broken) {
		t.Errorf("a rule's own error came back as %v, want it wrapped", err)
	}

	t.Run("wraps When and Each while keeping labels", func(t *testing.T) {
		type form struct {
			Name  string   `json:"name"`
			Note  string   `json:"note"`
			Tags  []string `json:"tags"`
			Codes []string `json:"codes"`
		}
		f := &form{}
		rules := validation.For(f,
			rule.Field(&f.Name, rule.Message(rule.When(true, rule.Required), "custom required")),
			rule.Field(&f.Note, rule.Message(rule.When(false, rule.Required), "should not run")),
			rule.Field(&f.Tags, rule.Message(rule.Each(rule.Required).Label("tag"), "Provide :attribute.")),
			rule.Field(&f.Codes, rule.Message(rule.When(true, rule.Each(rule.Min(3))), "Each code needs 3 chars.")),
		)
		errs := mustValidate(t, rules, validation.Input{
			Data:   map[string]any{"tags": []any{""}, "codes": []any{"ab"}},
			Target: f,
		})
		want := map[string][]string{
			"name":    {"custom required"},
			"tags.0":  {"Provide tag."},
			"codes.0": {"Each code needs 3 chars."},
		}
		if diff := cmp.Diff(want, errorMap(errs)); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}

		expectPanic(t, "rule.When must be used directly inside validation.For", func() {
			_ = rule.When(true, rule.Required).Validate(t.Context(), validation.Field{Path: "name"})
		})
	})
}

type plainRules struct {
	Body string `json:"body"`
}

func (plainRules) Rules() map[string][]validation.Rule { return nil }

func TestForAndFormMethodPanics(t *testing.T) {
	t.Run("nil or non-struct Input.Target panics", func(t *testing.T) {
		expectPanic(t, "Input.Target must be a non-nil pointer to a struct", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{})
		})
		expectPanic(t, "Input.Target must be a non-nil pointer to a struct", func() {
			var nilStruct *directTargetItem
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{Target: nilStruct})
		})
		expectPanic(t, "Input.Target must be a non-nil pointer to a struct", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{Target: directTargetItem{}})
		})
		expectPanic(t, "Input.Target must be a non-nil pointer to a struct", func() {
			n := 42
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{Target: &n})
		})
		expectPanic(t, "can only be used as a direct struct field", func() {
			type badSometimes struct {
				Items []validation.Sometimes[int] `json:"items"`
			}
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{Target: &badSometimes{}})
		})
	})

	t.Run("wrong Rules return type panics", func(t *testing.T) {
		expectPanic(t, "func (*rule_test.plainRules) Rules() validation.Rules", func() {
			_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{Target: &plainRules{}})
		})
	})

	t.Run("nil target panics", func(t *testing.T) {
		expectPanic(t, "non-nil pointer to a struct", func() {
			var o *order
			_ = validation.For(o)
		})
	})

	t.Run("non-struct target panics", func(t *testing.T) {
		expectPanic(t, "pointer to a struct", func() {
			x := 42
			_ = validation.For(&x)
		})
	})

	t.Run("pointer to another variable panics", func(t *testing.T) {
		expectPanic(t, "does not point to a field", func() {
			var o order
			other := "hello"
			_ = validation.For(&o, rule.Field(&other, rule.Required))
		})
	})

	t.Run("pointer to unexported or skipped field panics", func(t *testing.T) {
		type secret struct {
			hidden  string
			Skipped string `json:"-"`
		}
		expectPanic(t, "unexported or json:\"-\" field", func() {
			var s secret
			_ = validation.For(&s, rule.Field(&s.hidden, rule.Required))
		})
		expectPanic(t, "unexported or json:\"-\" field", func() {
			var s secret
			_ = validation.For(&s, rule.Field(&s.Skipped, rule.Required))
		})
	})

	t.Run("pointer reaching through a non-nil pointer struct panics", func(t *testing.T) {
		expectPanic(t, "through pointer field", func() {
			s := shipment{Billing: &address{Country: "US"}}
			_ = validation.For(&s, rule.Field(&s.Note, rule.Same(&s.Billing.Country)))
		})
	})

	t.Run("literal path syntax in a JSON tag panics", func(t *testing.T) {
		type contact struct {
			Email string `json:"email"`
		}
		var form struct {
			Contact contact `json:"billing.contact"`
			Name    string  `json:"name"`
			Heading string  `json:"*"`
		}
		expectPanic(t, `JSON name "billing.contact"`, func() {
			_ = validation.For(&form, rule.Field(&form.Name, rule.Same(&form.Contact.Email)))
		})
		expectPanic(t, `JSON name "*"`, func() {
			_ = validation.For(&form, rule.Field(&form.Heading, rule.Max(20)))
		})
	})

	t.Run("rule.Each on a scalar field panics", func(t *testing.T) {
		expectPanic(t, "requires a slice, array, or map field", func() {
			var o order
			_ = validation.For(&o, rule.Field(&o.Name, rule.Each(rule.Required)))
		})
	})

	t.Run("ambiguous zero-sized fields panic", func(t *testing.T) {
		type flags struct {
			A struct{} `json:"a"`
			B struct{} `json:"b"`
		}
		expectPanic(t, "ambiguous", func() {
			var f flags
			_ = validation.For(&f, rule.Field(&f.A, rule.Required))
		})
	})
}

func TestDistinctChecksALongListQuickly(t *testing.T) {
	tags := make([]any, 20_000)
	for i := range tags {
		tags[i] = strconv.Itoa(i)
	}
	tags[len(tags)-1] = "0"

	done := make(chan map[string][]string, 1)
	go func() {
		done <- validate(t, orderRules(func(o *order) []validation.FieldRules {
			return []validation.FieldRules{rule.Field(&o.Tags, rule.Each(rule.Distinct))}
		}), map[string]any{"tags": tags})
	}()

	select {
	case got := <-done:
		want := map[string][]string{
			"tags.0":     {"The tags.0 field has a duplicate value."},
			"tags.19999": {"The tags.19999 field has a duplicate value."},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Distinct took over 10 seconds for 20,000 items")
	}
}

func TestTodayRulesCompareWithTheApplicationsDateInUTC(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{})
	// 23:30 in Chicago is already the 16th in UTC.
	client.TravelTo(time.Date(2026, 3, 15, 23, 30, 0, 0, time.FixedZone("CST", -6*60*60)))

	type schedule struct {
		Later   string `json:"later"`
		From    string `json:"from"`
		Earlier string `json:"earlier"`
		Until   string `json:"until"`
		UntilAt string `json:"until_at"`
		Text    string `json:"text"`
	}
	var s schedule
	rules := validation.For(&s,
		rule.Field(&s.Later, rule.AfterToday),
		rule.Field(&s.From, rule.TodayOrAfter),
		rule.Field(&s.Earlier, rule.BeforeToday),
		rule.Field(&s.Until, rule.TodayOrBefore),
		rule.Field(&s.UntilAt, rule.TodayOrBefore),
		rule.Field(&s.Text, rule.Date, rule.AfterToday),
	)
	s = schedule{
		Later:   "2026-03-16",
		From:    "2026-03-16",
		Earlier: "2026-03-16",
		Until:   "2026-03-17",
		UntilAt: "2026-03-16T01:00:00+02:00",
		Text:    "tomorrow",
	}
	failed, err := validation.Validator{Rules: rules}.Validate(client.Context(), validation.Input{Target: &s})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"later":   {"The later field must be a date after today."},
		"earlier": {"The earlier field must be a date before today."},
		"until":   {"The until field must be a date before or equal to today."},
		"text":    {"The text field must be a valid date.", "The text field must be a date after today."},
	}
	if diff := cmp.Diff(want, errorMap(failed)); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}

	s = schedule{Later: "2026-03-17", From: "2026-03-15", Earlier: "2026-03-15", Until: "2026-03-16"}
	failed, _ = validation.Validator{Rules: rules}.Validate(client.Context(), validation.Input{Target: &s})
	if want := []string{"The from field must be a date after or equal to today."}; !slices.Equal(failed.Messages("from"), want) || len(failed) != 1 {
		t.Errorf("errors = %v, want only from to fail", failed)
	}
}

func TestDateComparisonsNeedTwoValuesOfOneKind(t *testing.T) {
	type rangeInput struct {
		StartsOn string `json:"starts_on"`
		StartsAt string `json:"starts_at"`
		EndsOn   string `json:"ends_on"`
		EndsAt   string `json:"ends_at"`
		LocalAt  string `json:"local_at"`
		Bad      any    `json:"bad"`
	}
	var s rangeInput
	got := validateAs(t, reflect.TypeFor[rangeInput](), validation.For(&s,
		rule.Field(&s.EndsOn, rule.After(&s.StartsOn)),
		rule.Field(&s.EndsAt, rule.AfterOrEqual(&s.StartsOn)),
		rule.Field(&s.LocalAt, rule.After(&s.StartsAt)),
		rule.Field(&s.Bad, rule.Before(&s.StartsOn)),
	), map[string]any{
		"starts_on": "2026-03-01",
		"starts_at": "2026-03-01T09:00:00-05:00",
		"ends_on":   "2026-03-02",
		"ends_at":   "2026-03-02T00:00:00Z",
		"local_at":  "2026-03-01T14:30:00Z",
		"bad":       20260228.0,
	})
	want := map[string][]string{
		"ends_at": {"The ends at field must be a date after or equal to starts on."},
		"bad":     {"The bad field must be a date before starts on."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

func TestDateComparisonRulesAcceptFixedDateAndTimeValues(t *testing.T) {
	minDate := date.Date{Year: 2026, Month: time.May, Day: 1}
	maxDate := date.Date{Year: 2026, Month: time.May, Day: 10}
	cutoff := time.Date(2026, time.May, 1, 9, 0, 0, 0, time.UTC)

	type input struct {
		AfterDate         date.Date `json:"after_date"`
		AfterOrEqualDate  date.Date `json:"after_or_equal_date"`
		BeforeDate        date.Date `json:"before_date"`
		BeforeOrEqualDate date.Date `json:"before_or_equal_date"`
		EqualDate         date.Date `json:"equal_date"`
		AfterTime         time.Time `json:"after_time"`
		BeforeTime        time.Time `json:"before_time"`
		EqualTime         time.Time `json:"equal_time"`
		Mismatch          time.Time `json:"mismatch"`
	}
	var s input
	rules := validation.For(&s,
		rule.Field(&s.AfterDate, rule.After(minDate)),
		rule.Field(&s.AfterOrEqualDate, rule.AfterOrEqual(minDate)),
		rule.Field(&s.BeforeDate, rule.Before(maxDate)),
		rule.Field(&s.BeforeOrEqualDate, rule.BeforeOrEqual(maxDate)),
		rule.Field(&s.EqualDate, rule.DateEquals(minDate)),
		rule.Field(&s.AfterTime, rule.After(cutoff)),
		rule.Field(&s.BeforeTime, rule.Before(cutoff)),
		rule.Field(&s.EqualTime, rule.DateEquals(cutoff)),
		rule.Field(&s.Mismatch, rule.After(minDate)),
	)

	// Passing values at exact boundaries.
	passGot := validateAs(t, reflect.TypeFor[input](), rules, map[string]any{
		"after_date":           "2026-05-02",
		"after_or_equal_date":  "2026-05-01",
		"before_date":          "2026-05-09",
		"before_or_equal_date": "2026-05-10",
		"equal_date":           "2026-05-01",
		"after_time":           "2026-05-01T09:00:01Z",
		"before_time":          "2026-05-01T08:59:59Z",
		"equal_time":           "2026-05-01T04:00:00-05:00",
		"mismatch":             "2026-05-02T00:00:00Z",
	})
	wantPass := map[string][]string{
		"mismatch": {"The mismatch field must be a date after 2026-05-01."},
	}
	if diff := cmp.Diff(wantPass, passGot); diff != "" {
		t.Errorf("boundary pass errors differ (-want +got):\n%s", diff)
	}

	// Failing values on the wrong side of each boundary.
	failGot := validateAs(t, reflect.TypeFor[input](), rules, map[string]any{
		"after_date":           "2026-05-01",
		"after_or_equal_date":  "2026-04-30",
		"before_date":          "2026-05-10",
		"before_or_equal_date": "2026-05-11",
		"equal_date":           "2026-05-02",
		"after_time":           "2026-05-01T09:00:00Z",
		"before_time":          "2026-05-01T09:00:00Z",
		"equal_time":           "2026-05-01T10:00:00Z",
	})
	wantFail := map[string][]string{
		"after_date":           {"The after date field must be a date after 2026-05-01."},
		"after_or_equal_date":  {"The after or equal date field must be a date after or equal to 2026-05-01."},
		"before_date":          {"The before date field must be a date before 2026-05-10."},
		"before_or_equal_date": {"The before or equal date field must be a date before or equal to 2026-05-10."},
		"equal_date":           {"The equal date field must be a date equal to 2026-05-01."},
		"after_time":           {"The after time field must be a date after 2026-05-01T09:00:00Z."},
		"before_time":          {"The before time field must be a date before 2026-05-01T09:00:00Z."},
		"equal_time":           {"The equal time field must be a date equal to 2026-05-01T09:00:00Z."},
	}
	if diff := cmp.Diff(wantFail, failGot); diff != "" {
		t.Errorf("boundary fail errors differ (-want +got):\n%s", diff)
	}

	// Invalid targets panic immediately at rule construction.
	for _, bad := range []any{nil, (*date.Date)(nil), date.Date{}, time.Time{}, "2026-05-01"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("rule.After(%#v) did not panic", bad)
				}
			}()
			_ = rule.After(bad)
		}()
	}
}

func TestDecimalAndMultipleOfReadTheNumberExactly(t *testing.T) {
	type numInput struct {
		Exact    any `json:"exact"`
		Range    any `json:"range"`
		Tenths   any `json:"tenths"`
		Pairs    any `json:"pairs"`
		Tiny     any `json:"tiny"`
		Floating any `json:"floating"`
	}
	var s numInput
	got := validateAs(t, reflect.TypeFor[numInput](), validation.For(&s,
		rule.Field(&s.Exact, rule.Decimal(2)),
		rule.Field(&s.Range, rule.DecimalBetween(1, 3)),
		rule.Field(&s.Tenths, rule.MultipleOf(0.1)),
		rule.Field(&s.Pairs, rule.MultipleOf(2)),
		rule.Field(&s.Tiny, rule.MultipleOf(0.3)),
		rule.Field(&s.Floating, rule.MultipleOf(0.3)),
	), map[string]any{
		"exact":    "12.5",
		"range":    "12.5000",
		"tenths":   "0.3",
		"pairs":    "9007199254740993.00",
		"tiny":     "1e-100",
		"floating": 0.9,
	})
	want := map[string][]string{
		"exact": {"The exact field must have 2 decimal places."},
		"range": {"The range field must have 1-3 decimal places."},
		"pairs": {"The pairs field must be a multiple of 2."},
		"tiny":  {"The tiny field must be a multiple of 0.3."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type shipment struct {
	Shipping address   `json:"shipping"`
	Billing  *address  `json:"billing"`
	Lines    []line    `json:"lines"`
	Account  account   `json:"account"`
	Note     string    `json:"note"`
	Country  string    `json:"country"`
	Gifts    []*line   `json:"gifts"`
	Extra    *shipment `json:"extra"`
}

func (s *shipment) Rules() validation.Rules {
	return validation.For(s,
		rule.Field(&s.Note, rule.Required),
		rule.Field(&s.Shipping.Street, rule.Max(5)),
	)
}

type address struct {
	Street     string `json:"street"`
	Country    string `json:"country"`
	PostalCode string `json:"postal_code"`
}

func (a *address) Rules() validation.Rules {
	return validation.For(a,
		rule.Field(&a.Street, rule.Required, rule.Alpha),
		rule.Field(&a.PostalCode, rule.When(a.Country == "US", rule.Required)).Label("ZIP code"),
	)
}

type line struct {
	Quantity int     `json:"quantity"`
	Price    float64 `json:"price"`
	Cost     float64 `json:"cost"`
}

func (l *line) Rules() validation.Rules {
	return validation.For(l,
		rule.Field(&l.Quantity, rule.Between(1, 99).Message("Order from :min to :max.")),
		rule.Field(&l.Price, rule.GT(&l.Cost)),
	)
}

type account struct {
	Password     string `json:"password"`
	Confirmation string `json:"password_confirmation"`
}

func (a *account) Rules() validation.Rules {
	return validation.For(a, rule.Field(&a.Password, rule.Confirmed.Message("The passwords don't match.")))
}

func TestNestedStructsCheckTheirFieldsWithTheirOwnRules(t *testing.T) {
	first := &shipment{
		Country:  "US",
		Shipping: address{Country: "CA", Street: "Long Street"},
		Lines:    []line{{Quantity: 0, Price: 5, Cost: 8}, {Quantity: 2, Price: 9, Cost: 3}},
		Account:  account{Password: "secret", Confirmation: "secret"},
		Gifts:    []*line{nil, {Quantity: 100}},
	}
	got := validateTarget(t, first, map[string]any{
		"country":  "US",
		"shipping": map[string]any{"country": "CA", "street": "Long Street"},
		"lines": []any{
			map[string]any{"quantity": 0.0, "price": 5.0, "cost": 8.0},
			map[string]any{"quantity": 2.0, "price": 9.0, "cost": 3.0},
		},
		"account": map[string]any{"password": "secret", "password_confirmation": "secret"},
		"gifts":   []any{nil, map[string]any{"quantity": 100.0}},
	})
	want := map[string][]string{
		"shipping.street":  {"The shipping.street field must not be greater than 5 characters.", "The shipping.street field must only contain letters."},
		"lines.0.quantity": {"Order from 1 to 99."},
		"lines.0.price":    {"The lines.0.price field must be greater than 8."},
		"note":             {"The note field is required."},
		"gifts.1.quantity": {"Order from 1 to 99."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}

	second := &shipment{
		Note:     "Leave at the door.",
		Shipping: address{Country: "US"},
		Billing:  &address{Street: "Main", Country: "US"},
		Account:  account{Password: "secret"},
	}
	got = validateTarget(t, second, map[string]any{
		"note":     "Leave at the door.",
		"shipping": map[string]any{"country": "US"},
		"billing":  map[string]any{"street": "Main", "country": "US"},
		"account":  map[string]any{"password": "secret"},
	})
	want = map[string][]string{
		"shipping.street":      {"The shipping.street field is required."},
		"shipping.postal_code": {"The ZIP code field is required."},
		"billing.postal_code":  {"The ZIP code field is required."},
		"account.password":     {"The passwords don't match."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type invoice struct {
	Currency string        `json:"currency"`
	Lines    []invoiceLine `json:"lines"`
}

func (i *invoice) Rules() validation.Rules {
	return validation.For(i, rule.Field(&i.Currency, rule.Required))
}

type invoiceLine struct {
	Currency string `json:"currency"`
}

func (l *invoiceLine) Rules() validation.Rules {
	return validation.For(l, rule.Field(&l.Currency, rule.Func(func(_ context.Context, f validation.Field) error {
		if f.Input()["currency"] != f.Value {
			return f.Fail("The :attribute must be " + f.Input()["currency"].(string) + ".")
		}
		return nil
	})))
}

func TestANestedStructsRuleMayReadTheWholeInput(t *testing.T) {
	target := &invoice{
		Currency: "USD",
		Lines:    []invoiceLine{{Currency: "USD"}, {Currency: "EUR"}},
	}
	got := validateTarget(t, target, map[string]any{
		"currency": "USD",
		"lines":    []any{map[string]any{"currency": "USD"}, map[string]any{"currency": "EUR"}},
	})
	want := map[string][]string{"lines.1.currency": {"The lines.1.currency must be USD."}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type menu struct {
	Items []menuItem `json:"items"`
}

func (m *menu) Rules() validation.Rules {
	return validation.For(m, rule.Field(&m.Items, rule.Required))
}

type menuItem struct {
	Title    string     `json:"title"`
	Children []menuItem `json:"children"`
}

func (m *menuItem) Rules() validation.Rules {
	return validation.For(m, rule.Field(&m.Title, rule.Required))
}

func TestANestedStructsRulesApplyAtEveryDepthOfATree(t *testing.T) {
	got := validateAs(t, reflect.TypeFor[menu](), validation.Rules{}, map[string]any{"items": []any{
		map[string]any{"title": "Docs", "children": []any{
			map[string]any{"children": []any{map[string]any{}}},
		}},
	}})
	want := map[string][]string{
		"items.0.children.0.title":            {"The items.0.children.0.title field is required."},
		"items.0.children.0.children.0.title": {"The items.0.children.0.children.0.title field is required."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type playlist struct {
	Tracks []track `json:"tracks"`
}

func (p *playlist) Rules() validation.Rules {
	return validation.For(p, rule.Field(&p.Tracks, rule.Required))
}

type track struct {
	Artists []string `json:"artists"`
}

func (tr *track) Rules() validation.Rules {
	return validation.For(tr, rule.Field(&tr.Artists, rule.Each(rule.Distinct)))
}

func TestDistinctInANestedStructsRulesComparesWithinTheStruct(t *testing.T) {
	target := &playlist{
		Tracks: []track{{Artists: []string{"Taylor"}}, {Artists: []string{"Taylor", "Jess", "Jess"}}},
	}
	got := validateTarget(t, target, map[string]any{"tracks": []any{
		map[string]any{"artists": []any{"Taylor"}},
		map[string]any{"artists": []any{"Taylor", "Jess", "Jess"}},
	}})
	want := map[string][]string{
		"tracks.1.artists.1": {"The tracks.1.artists.1 field has a duplicate value."},
		"tracks.1.artists.2": {"The tracks.1.artists.2 field has a duplicate value."},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("errors differ (-want +got):\n%s", diff)
	}
}

type stubFile struct {
	name        string
	size        int64
	contentType string
	extension   string
}

func (f stubFile) Name() string                 { return f.name }
func (f stubFile) Size() int64                  { return f.size }
func (f stubFile) ContentType() string          { return f.contentType }
func (f stubFile) Extension() string            { return f.extension }
func (f stubFile) Open() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("")), nil }

func TestMimesAcceptsExtensionsAndMIMETypes(t *testing.T) {
	pdf := stubFile{name: "resume.pdf", size: 1024, contentType: "application/pdf", extension: "pdf"}
	jpg := stubFile{name: "photo.jpg", size: 1024, contentType: "image/jpeg", extension: "jpg"}
	mp4 := stubFile{name: "clip.mp4", size: 1024, contentType: "video/mp4", extension: "mp4"}
	png := stubFile{name: "logo.png", size: 1024, contentType: "image/png", extension: "png"}
	unknown := stubFile{name: "blob", size: 1024, contentType: "", extension: ""}

	type uploadForm struct {
		Attachment validation.File `json:"attachment"`
	}

	for _, test := range []struct {
		name  string
		types []string
		file  validation.File
		want  map[string][]string
	}{
		{
			name:  "matches extension in a mixed list",
			types: []string{"pdf", "video/*"},
			file:  pdf,
			want:  map[string][]string{},
		},
		{
			name:  "matches wildcard family in a mixed list",
			types: []string{"pdf", "video/*"},
			file:  mp4,
			want:  map[string][]string{},
		},
		{
			name:  "matches exact MIME type case-insensitively",
			types: []string{"APPLICATION/PDF"},
			file:  pdf,
			want:  map[string][]string{},
		},
		{
			name:  "matches wildcard family case-insensitively",
			types: []string{"VIDEO/*"},
			file:  mp4,
			want:  map[string][]string{},
		},
		{
			name:  "normalizes jpeg and leading dot",
			types: []string{".JPEG"},
			file:  jpg,
			want:  map[string][]string{},
		},
		{
			name:  "rejects non-matching file with mimes message",
			types: []string{"pdf", "video/*"},
			file:  png,
			want: map[string][]string{
				"attachment": {"The attachment field must be a file of type: pdf, video/*."},
			},
		},
		{
			name:  "rejects unknown file even when list has empty or bare wildcard entries",
			types: []string{"", ".", "/*"},
			file:  unknown,
			want: map[string][]string{
				"attachment": {"The attachment field must be a file of type: , ., /*."},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var f uploadForm
			failed := mustValidate(t, validation.For(&f, rule.Field(&f.Attachment, rule.Mimes(test.types...))), validation.Input{
				Target: &f,
				Files:  map[jsontext.Pointer][]validation.File{"/attachment": {test.file}},
			})

			if diff := cmp.Diff(test.want, errorMap(failed)); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})
	}
}

func TestExtensionsMatchesFilenameExtensions(t *testing.T) {
	csv := stubFile{name: "report.csv", size: 1024, contentType: "text/csv", extension: "csv"}
	upperCSV := stubFile{name: "REPORT.CSV", size: 1024, contentType: "text/csv", extension: "csv"}
	png := stubFile{name: "logo.png", size: 1024, contentType: "image/png", extension: "png"}
	noExt := stubFile{name: "blob", size: 1024, contentType: "", extension: ""}

	type uploadForm struct {
		Attachment validation.File `json:"attachment"`
	}

	for _, test := range []struct {
		name       string
		extensions []string
		file       validation.File
		want       map[string][]string
	}{
		{
			name:       "matches extension without dot",
			extensions: []string{"csv", "tsv"},
			file:       csv,
			want:       map[string][]string{},
		},
		{
			name:       "matches leading dot case-insensitively",
			extensions: []string{".CSV"},
			file:       csv,
			want:       map[string][]string{},
		},
		{
			name:       "matches uppercase filename extension",
			extensions: []string{".csv"},
			file:       upperCSV,
			want:       map[string][]string{},
		},
		{
			name:       "rejects non-matching extension",
			extensions: []string{"csv"},
			file:       png,
			want: map[string][]string{
				"attachment": {"The attachment field must have one of the following extensions: csv."},
			},
		},
		{
			name:       "rejects file without extension even when list has empty or dot entries",
			extensions: []string{"", "."},
			file:       noExt,
			want: map[string][]string{
				"attachment": {"The attachment field must have one of the following extensions: , .."},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var f uploadForm
			failed := mustValidate(t, validation.For(&f, rule.Field(&f.Attachment, rule.Extensions(test.extensions...))), validation.Input{
				Target: &f,
				Files:  map[jsontext.Pointer][]validation.File{"/attachment": {test.file}},
			})

			if diff := cmp.Diff(test.want, errorMap(failed)); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})
	}
}

type mapMember struct {
	Role                 string                       `json:"role"`
	InviteCode           string                       `json:"invite_code"`
	Password             string                       `json:"password"`
	PasswordConfirmation string                       `json:"password_confirmation"`
	Nickname             validation.Sometimes[string] `json:"nickname"`
}

func (m *mapMember) Rules() validation.Rules {
	return validation.For(m,
		rule.Field(&m.Role, rule.Required, rule.In("member", "admin").Message("Pick member or admin.")),
		rule.Field(&m.InviteCode, rule.When(m.Role == "admin", rule.Required)).Label("invite code"),
		rule.Field(&m.Password, rule.Confirmed),
		rule.Field(&m.Nickname, rule.Min(3)),
	)
}

type mapMembersForm struct {
	Users map[string]*mapMember `json:"users"`
}

type mapTracksForm struct {
	Tracks map[string]track `json:"tracks"`
}

func TestMapKeysWithDotsAsterisksAndEmptyStrings(t *testing.T) {
	t.Run("pointer struct, When, Confirmed, Sometimes, labels, and messages survive dots in map keys", func(t *testing.T) {
		target := &mapMembersForm{
			Users: map[string]*mapMember{
				"a": {Role: "member"},
				"a.b": {
					Role:                 "admin",
					Password:             "secret123",
					PasswordConfirmation: "different",
					Nickname:             validation.Sometimes[string]{Value: "ab", Present: true},
				},
				"c.d": {Role: "superadmin"},
				"":    {Role: "admin"},
			},
		}
		got := validateTarget(t, target, map[string]any{
			"users": map[string]any{
				"a": map[string]any{
					"role":        "member",
					"invite_code": "",
				},
				"a.b": map[string]any{
					"role":                  "admin",
					"invite_code":           "",
					"password":              "secret123",
					"password_confirmation": "different",
					"nickname":              "ab",
				},
				"c.d": map[string]any{
					"role": "superadmin",
				},
				"": map[string]any{
					"role":        "admin",
					"invite_code": "",
				},
			},
		})
		want := map[string][]string{
			"users..invite_code":    {"The invite code field is required."},
			"users.a.b.invite_code": {"The invite code field is required."},
			"users.a.b.password":    {"The users.a.b.password field confirmation does not match."},
			"users.a.b.nickname":    {"The users.a.b.nickname field must be at least 3 characters."},
			"users.c.d.role":        {"Pick member or admin."},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("distinct in nested struct survives dots and literal asterisk map keys", func(t *testing.T) {
		target := &mapTracksForm{
			Tracks: map[string]track{
				"a.b":   {Artists: []string{"Taylor", "Taylor"}},
				"*":     {Artists: []string{"Jess"}},
				"other": {Artists: []string{"Jess"}},
			},
		}
		got := validateTarget(t, target, map[string]any{
			"tracks": map[string]any{
				"a.b":   map[string]any{"artists": []any{"Taylor", "Taylor"}},
				"*":     map[string]any{"artists": []any{"Jess"}},
				"other": map[string]any{"artists": []any{"Jess"}},
			},
		})
		want := map[string][]string{
			"tracks.a.b.artists.0": {"The tracks.a.b.artists.0 field has a duplicate value."},
			"tracks.a.b.artists.1": {"The tracks.a.b.artists.1 field has a duplicate value."},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}
	})
}

func TestLargeFailingWildcardListOrdersAndFormatsInLinearTime(t *testing.T) {
	const count = 5000
	type bulk struct {
		Tags []int `json:"tags"`
	}

	b := bulk{Tags: make([]int, count)}
	failed := mustValidate(t, validation.For(&b,
		rule.Field(&b.Tags, rule.Each(rule.Min(1).Message(":Attribute must be at least :min.")).Label("tag #:position")),
	), validation.Input{
		Target: &b,
	})
	if len(failed) != count {
		t.Fatalf("got %d failed fields, want %d", len(failed), count)
	}
	if failed[0].Field != "tags.0" || failed[0].Messages[0] != "Tag #1 must be at least 1." {
		t.Fatalf("first error = %+v", failed[0])
	}
	if failed[count-1].Field != "tags.4999" || failed[count-1].Messages[0] != "Tag #5000 must be at least 1." {
		t.Fatalf("last error = %+v", failed[count-1])
	}
}

func TestDirectStructTimeDateAndPresenceValidation(t *testing.T) {
	utc := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	plus2 := time.Date(2026, time.January, 2, 5, 4, 5, 0, time.FixedZone("EET", 2*3600))
	later := time.Date(2026, time.January, 2, 4, 0, 0, 0, time.UTC)
	day1 := date.Date{Year: 2026, Month: time.January, Day: 2}
	day2 := date.Date{Year: 2026, Month: time.January, Day: 3}

	type scheduleForm struct {
		At       time.Time   `json:"at"`
		OtherAt  time.Time   `json:"other_at"`
		SameAt   time.Time   `json:"same_at"`
		Slots    []time.Time `json:"slots"`
		Day      date.Date   `json:"day"`
		OtherDay date.Date   `json:"other_day"`
		Days     []date.Date `json:"days"`
		AnyAt    any         `json:"any_at"`
		AnyOther any         `json:"any_other"`
		AnySlots []any       `json:"any_slots"`
		AnyDay   any         `json:"any_day"`
		AnyDays  []any       `json:"any_days"`
	}
	var f scheduleForm
	rules := validation.For(&f,
		rule.Field(&f.At, rule.NotIn("2026-01-02T03:04:05Z"), rule.Different(&f.OtherAt)),
		rule.Field(&f.SameAt, rule.Same(&f.OtherAt)),
		rule.Field(&f.Slots, rule.Each(rule.Distinct)),
		rule.Field(&f.Day, rule.NotIn("2026-01-02"), rule.Different(&f.OtherDay)),
		rule.Field(&f.Days, rule.Each(rule.Distinct)),
		rule.Field(&f.AnyAt, rule.NotIn("2026-01-02T03:04:05Z"), rule.Different(&f.AnyOther)),
		rule.Field(&f.AnySlots, rule.Each(rule.Distinct)),
		rule.Field(&f.AnyDay, rule.NotIn("2026-01-02")),
		rule.Field(&f.AnyDays, rule.Each(rule.Distinct)),
	)

	// Matching native time.Time (even in a different *time.Location) and date.Date
	// must fail NotIn, Different, and Distinct, while passing Same.
	matching := scheduleForm{
		At:       plus2,
		OtherAt:  utc,
		SameAt:   plus2,
		Slots:    []time.Time{utc, plus2},
		Day:      day1,
		OtherDay: day1,
		Days:     []date.Date{day1, day1},
		AnyAt:    plus2,
		AnyOther: utc,
		AnySlots: []any{utc, plus2},
		AnyDay:   day1,
		AnyDays:  []any{day1, day1},
	}
	errs := mustValidate(t, rules, validation.Input{Target: &matching})
	for _, field := range []string{"at", "slots.0", "slots.1", "day", "days.0", "days.1", "any_at", "any_slots.0", "any_slots.1", "any_day", "any_days.0", "any_days.1"} {
		if len(errs.Messages(field)) == 0 {
			t.Errorf("expected validation failure on %q, got %v", field, errs)
		}
	}
	if len(errs.Messages("at")) < 2 || len(errs.Messages("day")) < 2 || len(errs.Messages("any_at")) < 2 {
		t.Errorf("expected both NotIn and Different failures, got %v", errs)
	}
	if len(errs.Messages("same_at")) != 0 {
		t.Errorf("Same on equal instants in different locations failed: %v", errs.Messages("same_at"))
	}

	// Distinct native time.Time and date.Date values must pass NotIn, Different, and Distinct.
	distinct := scheduleForm{
		At:       later,
		OtherAt:  utc,
		SameAt:   plus2,
		Slots:    []time.Time{utc, later},
		Day:      day2,
		OtherDay: day1,
		Days:     []date.Date{day1, day2},
		AnyAt:    later,
		AnyOther: utc,
		AnySlots: []any{utc, later},
		AnyDay:   day2,
		AnyDays:  []any{day1, day2},
	}
	if errs, err := (validation.Validator{Rules: rules}).Validate(t.Context(), validation.Input{Target: &distinct}); err != nil || len(errs) != 0 {
		t.Errorf("distinct native time.Time/date.Date values returned unexpected errors: err=%v errs=%v", err, errs)
	}

	// Direct-struct validation (Data == nil): presence, blankness, zero time/date, nil/empty slices, Sometimes[T].
	type csvRow struct {
		Name      string                       `json:"name"`
		Email     string                       `json:"email"`
		Age       int                          `json:"age"`
		Active    bool                         `json:"active"`
		Note      *string                      `json:"note"`
		Tags      []string                     `json:"tags"`
		Empty     []string                     `json:"empty"`
		At        time.Time                    `json:"at"`
		Day       date.Date                    `json:"day"`
		OptSkip   validation.Sometimes[string] `json:"opt_skip"`
		OptBlank  validation.Sometimes[string] `json:"opt_blank"`
		OptVal    validation.Sometimes[string] `json:"opt_val"`
		Forbidden string                       `json:"forbidden"`
		Blocked   string                       `json:"blocked"`
	}
	row := csvRow{
		Name:      "   ",
		Email:     "not-an-email",
		Age:       0,
		Active:    false,
		Note:      nil,
		Tags:      nil,
		Empty:     []string{},
		OptSkip:   validation.Sometimes[string]{Present: false},
		OptBlank:  validation.Sometimes[string]{Value: "", Present: true},
		OptVal:    validation.Sometimes[string]{Value: "ab", Present: true},
		Forbidden: "",
		Blocked:   "present",
	}
	rowRules := validation.For(&row,
		rule.Field(&row.Name, rule.Required, rule.Min(3)),
		rule.Field(&row.Email, rule.Required, rule.Email),
		rule.Field(&row.Age, rule.Required, rule.Present, rule.Filled, rule.Min(1)),
		rule.Field(&row.Active, rule.Required, rule.Declined),
		rule.Field(&row.Note, rule.Required, rule.Email),
		rule.Field(&row.Tags, rule.Required, rule.Min(1)),
		rule.Field(&row.Empty, rule.Required, rule.Min(1)),
		rule.Field(&row.At, rule.Required, rule.DateTime),
		rule.Field(&row.Day, rule.Required, rule.Date),
		rule.Field(&row.OptSkip, rule.Required, rule.Min(5)),
		rule.Field(&row.OptBlank, rule.Required),
		rule.Field(&row.OptVal, rule.Required, rule.Min(5)),
		rule.Field(&row.Forbidden, rule.Prohibited),
		rule.Field(&row.Blocked, rule.Prohibited),
	)
	errs = mustValidate(t, rowRules, validation.Input{Target: &row})
	wantRow := map[string][]string{
		"name":      {"The name field is required."},
		"email":     {"The email field must be a valid email address."},
		"age":       {"The age field must be at least 1."},
		"note":      {"The note field is required."},
		"tags":      {"The tags field is required."},
		"empty":     {"The empty field is required."},
		"at":        {"The at field is required."},
		"day":       {"The day field is required."},
		"opt_blank": {"The opt blank field is required."},
		"opt_val":   {"The opt val field must be at least 5 characters."},
		"blocked":   {"The blocked field is prohibited."},
	}
	if diff := cmp.Diff(wantRow, errorMap(errs)); diff != "" {
		t.Errorf("direct-struct validation errors differ (-want +got):\n%s", diff)
	}

	// Optional zero time/date/nil slice skip non-implicit rules while non-nil empty slice fails Min(1).
	optRow := csvRow{Tags: nil, Empty: []string{}}
	optRules := validation.For(&optRow,
		rule.Field(&optRow.Tags, rule.Min(1)),
		rule.Field(&optRow.Empty, rule.Min(1)),
		rule.Field(&optRow.At, rule.DateTime),
		rule.Field(&optRow.Day, rule.Date),
	)
	errs = mustValidate(t, optRules, validation.Input{Target: &optRow})
	if len(errs) != 1 || len(errs.Messages("empty")) != 1 {
		t.Errorf("expected only non-nil empty slice to fail Min(1), got %v", errs)
	}
}
