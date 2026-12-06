package rule_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

func TestRulesCheckEveryItem(t *testing.T) {
	t.Run("fixed array field items expands unsubmitted slots", func(t *testing.T) {
		type form struct {
			Codes [3]int  `json:"codes"`
			Ptrs  [3]*int `json:"ptrs"`
		}
		one := 1
		f := form{Codes: [3]int{1, 0, 0}, Ptrs: [3]*int{&one, nil, nil}}
		rules := validation.For(&f,
			rule.Field(&f.Codes, rule.In(1, 2), rule.RequiredKeys("0", "1")),
			rule.Field(&f.Ptrs, rule.In(1, 2)),
		)

		errs := mustValidate(t, rules, validation.Input{
			Data: map[string]any{
				"codes": []any{1},
				"ptrs":  []any{1},
			},
			Target: &f,
		})
		if got := errs.Messages("codes"); len(got) != 2 {
			t.Fatalf("expected codes to fail both In and RequiredKeys, got %v", got)
		}
		if got := errs.Messages("ptrs"); len(got) != 1 {
			t.Fatalf("expected ptrs to fail In on unsubmitted slots, got %v", got)
		}
	})

	t.Run("fixed size array expands when omitted or null", func(t *testing.T) {
		type fixedArrayForm struct {
			Items [2]RulesInner `json:"items"`
		}
		type ptrArrayForm struct {
			Items *[2]RulesInner `json:"items"`
		}
		type sometimesArrayForm struct {
			Items validation.Sometimes[[2]RulesInner] `json:"items"`
		}
		type sometimesPtrArrayForm struct {
			Items validation.Sometimes[*[2]RulesInner] `json:"items"`
		}

		wantBoth := map[string][]string{
			"items.0.code": {"The items.0.code field is required."},
			"items.1.code": {"The items.1.code field is required."},
		}

		for _, data := range []map[string]any{{}, {"items": nil}} {
			gotTarget := validateTarget(t, &fixedArrayForm{}, data)
			if diff := cmp.Diff(wantBoth, gotTarget); diff != "" {
				t.Errorf("fixedArrayForm(%v) differs (-want +got):\n%s", data, diff)
			}
		}

		for _, data := range []map[string]any{{}, {"items": nil}} {
			if got := validateTarget(t, &ptrArrayForm{}, data); len(got) != 0 {
				t.Errorf("ptrArrayForm(%v) produced unexpected errors: %v", data, got)
			}
		}

		if got := validateTarget(t, &sometimesArrayForm{}, map[string]any{}); len(got) != 0 {
			t.Errorf("omitted sometimesArrayForm produced unexpected errors: %v", got)
		}
		if got := validateTarget(t, &sometimesArrayForm{Items: validation.Sometimes[[2]RulesInner]{Present: true}}, map[string]any{"items": nil}); cmp.Diff(wantBoth, got) != "" {
			t.Errorf("present sometimesArrayForm differs (-want +got):\n%s", cmp.Diff(wantBoth, got))
		}

		if got := validateTarget(t, &sometimesPtrArrayForm{Items: validation.Sometimes[*[2]RulesInner]{Present: true}}, map[string]any{"items": nil}); len(got) != 0 {
			t.Errorf("null sometimesPtrArrayForm produced unexpected errors: %v", got)
		}
	})

	t.Run("invalid ancestor skips child each rules", func(t *testing.T) {
		type form struct {
			Items []int `json:"items"`
		}
		var f form
		rules := validation.For(&f,
			rule.Field(&f.Items, rule.Each(rule.Min(10))),
		)
		errs := mustValidate(t, rules, validation.Input{
			Data:    map[string]any{"items": map[string]any{"a": 1, "b": 2}},
			Target:  &f,
			Invalid: map[jsontext.Pointer]validation.Failure{"/items": {Rule: "list"}},
		})
		want := map[string][]string{
			"items": {"The items field must be a list."},
		}
		if diff := cmp.Diff(want, errorMap(errs)); diff != "" {
			t.Errorf("errors differ (-want +got):\n%s", diff)
		}
	})
}
