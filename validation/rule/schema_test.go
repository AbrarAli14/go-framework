package rule_test

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.laravel.com/date"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

type badRulesReturnErr struct {
	Name string `json:"name"`
}

func (*badRulesReturnErr) Rules() (validation.Rules, error) { return validation.Rules{}, nil }

type badRulesParam struct {
	Name string `json:"name"`
}

func (*badRulesParam) Rules(_ int) validation.Rules { return validation.Rules{} }

type nestedBadRulesParent struct {
	Child *badRulesParam `json:"child"`
}

type RulesInner struct {
	Code string `json:"code"`
}

func (r *RulesInner) Rules() validation.Rules {
	return validation.For(r, rule.Field(&r.Code, rule.Required))
}

type DupEmbedA struct {
	Inner RulesInner `json:"Other"`
}

type DupEmbedB struct {
	Other string
}

type DiamondSharedRole struct {
	Role string
}

type DiamondLeftEmbed struct {
	DiamondSharedRole
}

type DiamondRightEmbed struct {
	DiamondSharedRole
}

func (r *DiamondRightEmbed) Rules() validation.Rules {
	return validation.For(r, rule.Field(&r.Role, rule.NotIn("admin")))
}

type DiamondPtrLeftEmbed struct {
	*DiamondSharedRole
}

var embeddedRuleCalls int

type EmbeddedAddress struct {
	Street string `json:"street"`
	City   string `json:"city"`
}

func (a *EmbeddedAddress) Rules() validation.Rules {
	embeddedRuleCalls++
	return validation.For(a,
		rule.Field(&a.Street, rule.Required),
		rule.Field(&a.City, rule.Required, rule.Alpha),
	)
}

type EmbeddedContact struct {
	Email string `json:"email"`
}

func (c *EmbeddedContact) Rules() validation.Rules {
	return validation.For(c, rule.Field(&c.Email, rule.Required, rule.Email))
}

type EmbeddedLevel1 struct {
	EmbeddedAddress
	Region string `json:"region"`
}

func (l *EmbeddedLevel1) Rules() validation.Rules {
	return validation.For(l, rule.Field(&l.Region, rule.Required))
}

type customerWithOwnRules struct {
	Name string `json:"name"`
	EmbeddedAddress
}

func (c *customerWithOwnRules) Rules() validation.Rules {
	return validation.For(c, rule.Field(&c.Name, rule.Required))
}

type customerInheritingRules struct {
	Name string `json:"name"`
	EmbeddedAddress
}

type customerTwoEmbeds struct {
	EmbeddedAddress
	EmbeddedContact
}

type customerMultiLevel struct {
	EmbeddedLevel1
}

type customerShadowingCity struct {
	EmbeddedAddress
	City int `json:"city"`
}

func (c *customerShadowingCity) Rules() validation.Rules {
	return validation.For(c, rule.Field(&c.City, rule.Min(10)))
}

type customerPointerEmbed struct {
	Name string `json:"name"`
	*EmbeddedAddress
}

type wrapperPointerEmbed struct {
	Customer customerPointerEmbed `json:"customer"`
}

type unexportedRulesEmbed struct {
	Secret string `json:"secret"`
}

func (u *unexportedRulesEmbed) Rules() validation.Rules {
	return validation.For(u, rule.Field(&u.Secret, rule.Required))
}

type formWithUnexportedRulesEmbed struct {
	unexportedRulesEmbed
	Title string `json:"title"`
}

type formWithUnexportedPtrRulesEmbed struct {
	*unexportedRulesEmbed
	Title string `json:"title"`
}

type formWithJSONIgnoredRulesEmbed struct {
	EmbeddedAddress `json:"-"`
	Title           string `json:"title"`
}

type formWithJSONIgnoredPtrRulesEmbed struct {
	*EmbeddedAddress `json:"-"`
	Title            string `json:"title"`
}

type unexportedRulesInterface interface {
	Rules() validation.Rules
}

type formWithUnexportedRulesInterface struct {
	unexportedRulesInterface
	Title string `json:"title"`
}

type ExportedRulesInterface interface {
	Rules() validation.Rules
}

type BadRulesInterface interface {
	Rules() int
}

type formWithBadRulesInterface struct {
	BadRulesInterface
	Title string `json:"title"`
}

type formWithExportedRulesInterface struct {
	ExportedRulesInterface `json:"-"`
	Title                  string `json:"title"`
}

type WrapperWithRulesInterface struct {
	ExportedRulesInterface `json:"-"`
}

type formWithWrappedRulesInterface struct {
	WrapperWithRulesInterface
	Title string `json:"title"`
	Code  string `json:"code"`
}

func (f *formWithWrappedRulesInterface) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Code, rule.Required))
}

type titleRequiredProvider struct {
	Title string `json:"title"`
}

func (p *titleRequiredProvider) Rules() validation.Rules {
	return validation.For(p, rule.Field(&p.Title, rule.Required))
}

type withIgnoredPolicy struct {
	unexportedRulesInterface `json:"-"`
}

type formWithPtrToIgnoredPolicy struct {
	*WrapperWithRulesInterface
	Name string `json:"name"`
}

type NestedInPtrBase struct {
	Inner RulesInner `json:"inner"`
}

type formWithNestedInPtrBase struct {
	*NestedInPtrBase
	Name string `json:"name"`
}

type customTextStruct struct {
	Inner string `json:"inner"`
}

func (c *customTextStruct) UnmarshalText(b []byte) error {
	c.Inner = string(b)
	return nil
}

type customTextStructWithRules struct {
	Inner string `json:"inner"`
}

func (c *customTextStructWithRules) UnmarshalText(b []byte) error {
	c.Inner = string(b)
	return nil
}

func (c *customTextStructWithRules) Rules() validation.Rules {
	return validation.For(c, rule.Field(&c.Inner, rule.Required))
}

func TestValidatorRunsEveryRulesMethodOrPanics(t *testing.T) {
	t.Run("ambiguous JSON tags and unsupported rules panics", func(t *testing.T) {
		t.Run("unreferenced wildcard or dotted JSON tag on parent or nested struct panics", func(t *testing.T) {
			type starParent struct {
				Billing *address `json:"*"`
			}
			type dotParent struct {
				Billing address `json:"billing.contact"`
			}
			type nestedStar struct {
				Inner *starParent `json:"inner"`
			}

			expectPanic(t, `JSON name "*"`, func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: &starParent{},
					Data:   map[string]any{},
				})
			})
			expectPanic(t, `JSON name "billing.contact"`, func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: &dotParent{},
					Data:   map[string]any{},
				})
			})
			expectPanic(t, `JSON name "*"`, func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: &nestedStar{},
					Data:   map[string]any{},
				})
			})
		})

		t.Run("unsupported Rules signatures panic on root and nested structs", func(t *testing.T) {
			expectPanic(t, "cannot be called here", func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: &badRulesReturnErr{},
				})
			})
			expectPanic(t, "cannot be called here", func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: &nestedBadRulesParent{},
				})
			})
		})
	})

	t.Run("duplicate JSON tags panic in validator", func(t *testing.T) {
		type dupEmbeddedRules struct {
			RulesInner `json:"Item"`
			Item       string
		}
		type dupNamedRules struct {
			Inner RulesInner `json:"Other"`
			Other string
		}
		type dupSiblingEmbeds struct {
			DupEmbedA
			DupEmbedB
		}
		explicitDupTags := reflect.StructOf([]reflect.StructField{
			{Name: "Inner", Type: reflect.TypeFor[RulesInner](), Tag: `json:"item"`},
			{Name: "Other", Type: reflect.TypeFor[string](), Tag: `json:"item"`},
		})

		for _, tc := range []struct {
			typ reflect.Type
			dup string
		}{
			{reflect.TypeFor[dupEmbeddedRules](), "Item"},
			{reflect.TypeFor[dupNamedRules](), "Other"},
			{reflect.TypeFor[dupSiblingEmbeds](), "Other"},
			{explicitDupTags, "item"},
		} {
			want := fmt.Sprintf("multiple fields with JSON name %q", tc.dup)
			expectPanic(t, want, func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: reflect.New(tc.typ).Interface(),
				})
			})
			expectPanic(t, want, func() {
				_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
					Target: reflect.New(tc.typ).Interface(),
					Data:   map[string]any{},
				})
			})
		}
	})

	t.Run("diamond embedding panics instead of dropping embedded rules", func(t *testing.T) {
		type valueDiamondForm struct {
			DiamondLeftEmbed
			DiamondRightEmbed
			Title string `json:"title"`
		}
		type ptrDiamondForm struct {
			DiamondPtrLeftEmbed
			DiamondRightEmbed
			Title string `json:"title"`
		}

		expectPanic(t, `multiple fields with JSON name "Role"`, func() {
			form := valueDiamondForm{}
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Target: &form,
			})
		})
		expectPanic(t, `multiple fields with JSON name "Role"`, func() {
			form := valueDiamondForm{}
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Target: &form,
				Data:   map[string]any{"Role": "admin", "title": "hi"},
			})
		})
		expectPanic(t, `multiple fields with JSON name "Role"`, func() {
			form := ptrDiamondForm{}
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Target: &form,
			})
		})
	})

	t.Run("embedded struct rules run once and respect shadowing", func(t *testing.T) {
		t.Run("embedded Rules run alongside outer Rules", func(t *testing.T) {
			target := &customerWithOwnRules{}
			got := validateTarget(t, target, map[string]any{})
			want := map[string][]string{
				"name":   {"The name field is required."},
				"street": {"The street field is required."},
				"city":   {"The city field is required."},
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})

		t.Run("promoted Rules from embedded struct run exactly once", func(t *testing.T) {
			embeddedRuleCalls = 0
			target := &customerInheritingRules{}
			got := validateTarget(t, target, map[string]any{})
			want := map[string][]string{
				"street": {"The street field is required."},
				"city":   {"The city field is required."},
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
			if embeddedRuleCalls != 1 {
				t.Errorf("EmbeddedAddress.Rules called %d times, want 1", embeddedRuleCalls)
			}

			// Type-only mode also invokes EmbeddedAddress.Rules exactly once.
			embeddedRuleCalls = 0
			got = validateAs(t, reflect.TypeFor[customerInheritingRules](), validation.Rules{}, map[string]any{})
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("type-only errors differ (-want +got):\n%s", diff)
			}
			if embeddedRuleCalls != 1 {
				t.Errorf("type-only EmbeddedAddress.Rules called %d times, want 1", embeddedRuleCalls)
			}
		})

		t.Run("two embedded structs both run their Rules", func(t *testing.T) {
			target := &customerTwoEmbeds{
				EmbeddedAddress: EmbeddedAddress{City: "123"},
				EmbeddedContact: EmbeddedContact{Email: "not-an-email"},
			}
			got := validateTarget(t, target, map[string]any{"city": "123", "email": "not-an-email"})
			want := map[string][]string{
				"street": {"The street field is required."},
				"city":   {"The city field must only contain letters."},
				"email":  {"The email field must be a valid email address."},
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})

		t.Run("multi-level embedding runs Rules at every level", func(t *testing.T) {
			target := &customerMultiLevel{}
			got := validateTarget(t, target, map[string]any{})
			want := map[string][]string{
				"street": {"The street field is required."},
				"city":   {"The city field is required."},
				"region": {"The region field is required."},
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})

		t.Run("outer field shadowing embedded field skips embedded rules for shadowed field", func(t *testing.T) {
			target := &customerShadowingCity{
				EmbeddedAddress: EmbeddedAddress{Street: "Main"},
				City:            20,
			}
			got := validateTarget(t, target, map[string]any{"street": "Main", "city": 20.0})
			if len(got) != 0 {
				t.Errorf("expected shadowed int city=20 to pass without embedded Alpha rule, got %v", got)
			}

			target2 := &customerShadowingCity{City: 5}
			got2 := validateTarget(t, target2, map[string]any{"city": 5.0})
			want2 := map[string][]string{
				"street": {"The street field is required."},
				"city":   {"The city field must be at least 10."},
			}
			if diff := cmp.Diff(want2, got2); diff != "" {
				t.Errorf("errors differ (-want +got):\n%s", diff)
			}
		})

		t.Run("embedded pointer struct runs concrete Rules at root and respects absent nested parent", func(t *testing.T) {
			// Nil concrete pointer embed at root runs its Rules (matching HTTP and type-only validation).
			want := map[string][]string{
				"street": {"The street field is required."},
				"city":   {"The city field is required."},
			}
			got := validateTarget(t, &customerPointerEmbed{Name: "Taylor"}, map[string]any{"name": "Taylor"})
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("root nil pointer embed errors differ (-want +got):\n%s", diff)
			}

			// Non-nil pointer embed runs its Rules.
			got = validateTarget(t, &customerPointerEmbed{Name: "Taylor", EmbeddedAddress: &EmbeddedAddress{}}, map[string]any{"name": "Taylor"})
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("non-nil pointer embed errors differ (-want +got):\n%s", diff)
			}

			// Nested nil pointer embed skips when parent object is absent or null and runs when present,
			// matching both bound Target and type-only modes.
			wantNested := map[string][]string{
				"customer.street": {"The customer.street field is required."},
				"customer.city":   {"The customer.city field is required."},
			}
			for _, mode := range []string{"target", "type"} {
				var gotAbsent, gotPresent map[string][]string
				if mode == "target" {
					gotAbsent = validateTarget(t, &wrapperPointerEmbed{}, map[string]any{})
					gotPresent = validateTarget(t, &wrapperPointerEmbed{}, map[string]any{"customer": map[string]any{}})
				} else {
					gotAbsent = validateAs(t, reflect.TypeFor[wrapperPointerEmbed](), validation.Rules{}, map[string]any{})
					gotPresent = validateAs(t, reflect.TypeFor[wrapperPointerEmbed](), validation.Rules{}, map[string]any{"customer": map[string]any{}})
				}
				if len(gotAbsent) != 0 {
					t.Errorf("%s: absent parent produced unexpected errors: %v", mode, gotAbsent)
				}
				if diff := cmp.Diff(wantNested, gotPresent); diff != "" {
					t.Errorf("%s: present parent errors differ (-want +got):\n%s", mode, diff)
				}
			}
		})
	})

	t.Run("embedded rules unexported JSON ignored and interface never silently skipped", func(t *testing.T) {
		expectPanic(t, "unexported embedded struct", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithUnexportedRulesEmbed{},
			})
		})
		expectPanic(t, "unexported embedded struct", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithUnexportedPtrRulesEmbed{},
			})
		})
		expectPanic(t, `json:"-"`, func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithJSONIgnoredRulesEmbed{},
			})
		})
		expectPanic(t, `json:"-"`, func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithJSONIgnoredPtrRulesEmbed{},
			})
		})
		expectPanic(t, "unexported embedded interface", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithUnexportedRulesInterface{},
			})
		})
		expectPanic(t, "returns int", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithBadRulesInterface{},
			})
		})
		expectPanic(t, "nil interface", func() {
			_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
				Data:   map[string]any{},
				Target: &formWithExportedRulesInterface{},
			})
		})

		got := validateTarget(t, &formWithExportedRulesInterface{
			ExportedRulesInterface: &titleRequiredProvider{},
		}, map[string]any{})
		if diff := cmp.Diff(map[string][]string{"title": {"The title field is required."}}, got); diff != "" {
			t.Errorf("root interface embed errors differ (-want +got):\n%s", diff)
		}

		got = validateTarget(t, &formWithWrappedRulesInterface{
			WrapperWithRulesInterface: WrapperWithRulesInterface{
				ExportedRulesInterface: &titleRequiredProvider{},
			},
		}, map[string]any{})
		want := map[string][]string{
			"code":  {"The code field is required."},
			"title": {"The title field is required."},
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("wrapped interface embed errors differ (-want +got):\n%s", diff)
		}
	})

	t.Run("nil embedded pointer struct rules and interfaces", func(t *testing.T) {
		expectPanic(t, "nil pointer", func() {
			_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
				Target: &formWithPtrToIgnoredPolicy{Name: "Taylor"},
				Data:   map[string]any{"name": "Taylor"},
			})
		})

		got := validateTarget(t, &formWithPtrToIgnoredPolicy{
			WrapperWithRulesInterface: &WrapperWithRulesInterface{ExportedRulesInterface: &titleRequiredProvider{}},
			Name:                      "Taylor",
		}, map[string]any{"name": "Taylor"})
		if diff := cmp.Diff(map[string][]string{"title": {"The title field is required."}}, got); diff != "" {
			t.Errorf("initialized interface embed errors differ (-want +got):\n%s", diff)
		}

		got = validateTarget(t, &formWithNestedInPtrBase{Name: "Taylor"}, map[string]any{"name": "Taylor"})
		if diff := cmp.Diff(map[string][]string{"inner.code": {"The inner.code field is required."}}, got); diff != "" {
			t.Errorf("nested struct in nil pointer embed errors differ (-want +got):\n%s", diff)
		}

		expectPanic(t, "unexported embedded interface", func() {
			_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
				Target: &withIgnoredPolicy{},
				Data:   map[string]any{},
			})
		})
	})

	t.Run("for and schema reject text unmarshaler subfields and rules", func(t *testing.T) {
		t.Run("validation.For panics on date.Date subfield", func(t *testing.T) {
			type form struct {
				Birthday date.Date `json:"birthday"`
			}
			var f form
			expectPanic(t, "scalar field", func() {
				_ = validation.For(&f, rule.Field(&f.Birthday.Year, rule.Min(2000)))
			})
		})

		t.Run("validation.For panics on custom TextUnmarshaler struct subfield", func(t *testing.T) {
			type form struct {
				Custom customTextStruct `json:"custom"`
			}
			var f form
			expectPanic(t, "scalar field", func() {
				_ = validation.For(&f, rule.Field(&f.Custom.Inner, rule.Required))
			})
		})

		for _, tc := range []struct {
			name   string
			target any
		}{
			{name: "direct field", target: &struct{ C customTextStructWithRules }{}},
			{name: "pointer field", target: &struct{ C *customTextStructWithRules }{}},
			{name: "slice field", target: &struct{ C []customTextStructWithRules }{}},
			{name: "sometimes field", target: &struct {
				C validation.Sometimes[customTextStructWithRules]
			}{}},
		} {
			t.Run("checkSchema panics on nested TextUnmarshaler with Rules: "+tc.name, func(t *testing.T) {
				expectPanic(t, "TextUnmarshaler", func() {
					_, _ = (validation.Validator{}).Validate(t.Context(), validation.Input{
						Data:   map[string]any{},
						Target: tc.target,
					})
				})
			})
		}
	})
}
