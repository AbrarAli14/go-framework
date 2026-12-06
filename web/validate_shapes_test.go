package web_test

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"testing"
	"time"

	"go.laravel.com/middleware"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

type arrayAndBoundsForm struct {
	Codes    [2]int                                    `json:"codes"`
	Items    [2]storeOrderItem                         `json:"items"`
	Signed   int64                                     `json:"signed"`
	Unsigned uint64                                    `json:"unsigned"`
	Addr     validation.Sometimes[editProfileAddress]  `json:"addr"`
	OptAddr  validation.Sometimes[*editProfileAddress] `json:"opt_addr"`
	List     []editProfileAddress                      `json:"list"`
}

func (f *arrayAndBoundsForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Codes, rule.Each(rule.Min(1))),
		rule.Field(&f.Unsigned, rule.Max(uint64(math.MaxUint64))),
	)
}

type sparseArrayItem struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

func (f *sparseArrayItem) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required),
		rule.Field(&f.Role, rule.Required),
	)
}

type sparseArrayForm struct {
	Items [2]sparseArrayItem `json:"items"`
}

type fixedArrayRulesForm struct {
	Codes [3]int  `json:"codes"`
	Ptrs  [3]*int `json:"ptrs"`
	Pairs [2]struct {
		A int `json:"a"`
	} `json:"pairs"`
}

func (f *fixedArrayRulesForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Codes,
			rule.DoesntContain(0),
			rule.In(10, 20, 30),
			rule.Each(rule.Required, rule.Min(10), rule.NotIn(0), rule.Distinct),
		),
		rule.Field(&f.Ptrs, rule.Each(rule.Required)),
		rule.Field(&f.Pairs, rule.Each(rule.Distinct)),
	)
}

type fixedPtrArrayInForm struct {
	Codes [3]*int `json:"codes"`
}

func (f *fixedPtrArrayInForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Codes, rule.In(1, 2)),
	)
}

type listShapeForm struct {
	Tags   []string  `json:"tags"`
	Fixed  [2]string `json:"fixed"`
	Fixed3 [3]string `json:"fixed3"`
}

func (f *listShapeForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags, rule.List),
		rule.Field(&f.Fixed, rule.List),
		rule.Field(&f.Fixed3, rule.List),
	)
}

type invalidAncestorEachForm struct {
	Items []int  `json:"items"`
	Fixed [2]int `json:"fixed"`
}

func (f *invalidAncestorEachForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Items, rule.Each(rule.Min(10))),
		rule.Field(&f.Fixed, rule.Each(rule.Min(10))),
	)
}

type validateIntoClearForm struct {
	Title  string                        `json:"title"`
	Count  int                           `json:"count"`
	Note   *string                       `json:"note"`
	Tags   []string                      `json:"tags"`
	Meta   map[string]string             `json:"meta"`
	Codes  [2]int                        `json:"codes"`
	At     time.Time                     `json:"at"`
	Opt    validation.Sometimes[*string] `json:"opt"`
	secret string
}

func (f *validateIntoClearForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Title, rule.Max(50)),
	)
}

type nullItemMessagesForm struct {
	Tags  []string                  `json:"tags"`
	IDs   []int64                   `json:"ids"`
	Codes [2]int                    `json:"codes"`
	Age   validation.Sometimes[int] `json:"age"`
}

func (f *nullItemMessagesForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags,
			rule.Each(
				rule.Required.Message("Tag #:position can't be blank."),
				rule.Distinct.Message("Tag #:position is listed twice."),
			).Label("tag").Invalid("Tag #:position must be text."),
		),
		rule.Field(&f.IDs,
			rule.Each(rule.Min(1)).Invalid("ID #:position must be a number."),
		),
		rule.Field(&f.Codes,
			rule.Each(
				rule.Required.Message("Code #:position is required."),
				rule.Min(1),
			).Invalid("Code #:position must be a number."),
		),
		rule.Field(&f.Age,
			rule.Required.Message("Please provide an age."),
			rule.Min(1),
		).Invalid("Age must be a whole number."),
	)
}

// TestValidateChecksEveryItemItBinds checks that lists, fixed-size arrays, nulls, and uploads bind only items the rules checked.
func TestValidateChecksEveryItemItBinds(t *testing.T) {
	t.Run("bind arrays exact integers uint64 and null value structs", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[arrayAndBoundsForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"codes":    form.Codes,
				"signed":   form.Signed,
				"unsigned": fmt.Sprint(form.Unsigned),
				"opt_pres": form.OptAddr.Present,
				"opt_nil":  form.OptAddr.Value == nil,
			})
		}).WithHeader("Accept", "application/json")

		// Fixed-size arrays bind, enforce length cap, validate elements, and run nested struct Rules.
		c.PostBody("/", "application/json", []byte(`{
			"codes": [10, 20],
			"items": [{"quantity": 1}, {"quantity": 2}],
			"signed": 9007199254740993.0,
			"unsigned": 18446744073709551615,
			"opt_addr": null
		}`)).AssertOK().AssertJSON(map[string]any{
			"codes":    []int{10, 20},
			"signed":   int64(9007199254740993),
			"unsigned": "18446744073709551615",
			"opt_pres": true,
			"opt_nil":  true,
		})

		// Excess array items, int64 overflow (2^63 must not clamp on ARM64), uint64 overflow,
		// and null in Sometimes[Struct] / []Struct all fail validation.
		c.PostBody("/", "application/json", []byte(`{
			"codes": [1, 2, 3],
			"items": [{"quantity": 1}, {"quantity": 0}],
			"signed": 9223372036854775808,
			"unsigned": 18446744073709551616,
			"addr": null,
			"list": [null]
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"codes":            {"The codes field must not have more than 2 items."},
				"items.1.quantity": {"The quantity of item #2 field must be at least 1."},
				"signed":           {"The signed field must be an integer."},
				"unsigned":         {"The unsigned field must be an integer."},
				"addr":             {"The addr field is required."},
				"list.0":           {"The list.0 field is required."},
			})

		// Fractional float past 2^53 fails int64; negative fails uint64 with min:0.
		c.PostBody("/", "application/json", []byte(`{
			"codes": "not-an-array",
			"items": [{"quantity": 1}, {"quantity": 1}],
			"signed": 9007199254740993.5,
			"unsigned": -1
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors.codes", []string{"The codes field must be a list."}).
			AssertJSONPath("errors.signed", []string{"The signed field must be an integer."}).
			AssertJSONPath("errors.unsigned", []string{"The unsigned field must be at least 0."})
	})

	t.Run("sparse form index on fixed size array validates unpopulated slot", func(t *testing.T) {
		c := validateClient[sparseArrayForm](t)

		c.Post("/", url.Values{
			"items[1][name]": {"ok"},
			"items[1][role]": {"user"},
		}).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("items.0.name", "items.0.role")
	})

	t.Run("fixed size array unsubmitted slots cannot bypass rules or keep stale data", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form := fixedArrayRulesForm{Codes: [3]int{99, 98, 97}}
			err := r.ValidateInto(&form)
			if err != nil {
				// Verify trailing slots were zeroed rather than keeping stale values.
				if form.Codes[1] != 0 || form.Codes[2] != 0 {
					t.Errorf("stale trailing array slots left behind: %v", form.Codes)
				}
				return web.Fail(err)
			}
			return web.JSON(form.Codes)
		}).WithHeader("Accept", "application/json")

		// Short array on [3]int, [3]*int, and [2]Pair (whose unsubmitted zero Pair duplicates {a:0}) all fail.
		assertRequests(t, c, []requestCase{
			{body: map[string]any{
				"codes": []any{20},
				"ptrs":  []any{20},
				"pairs": []any{map[string]any{"a": 0}},
			}, status: http.StatusUnprocessableEntity, invalid: []string{"codes.1", "codes.2", "ptrs.1", "ptrs.2", "pairs.0"}},
			{body: map[string]any{
				"codes": []any{10, 20, 30},
				"ptrs":  []any{1, 2, 3},
				"pairs": []any{map[string]any{"a": 1}, map[string]any{"a": 2}},
			}, status: http.StatusOK, want: []int{10, 20, 30}},
		})
	})

	t.Run("fixed array rule in rejects unsubmitted slots", func(t *testing.T) {
		c := validateClient[fixedPtrArrayInForm](t)

		// Submitting only 1 item into [3]*int leaves 2 unsubmitted nil slots, which must fail rule.In.
		assertRequests(t, c, []requestCase{
			{body: map[string]any{"codes": []any{1}}, status: http.StatusUnprocessableEntity, invalid: []string{"codes"}},
			{body: map[string]any{"codes": []any{1, 2, 1}}, status: http.StatusNoContent},
		})
	})

	t.Run("rule list rejects sparse maps on slices and arrays", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[listShapeForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(form)
		}).WithHeader("Accept", "application/json")

		// Sparse numeric index maps in form encoding and JSON must fail rule.List on []T and [N]T.
		c.Post("/", url.Values{"tags[0]": {"a"}, "tags[2]": {"b"}}).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors.tags", []string{"The tags field must be a list."})
		assertRequests(t, c, []requestCase{
			{body: map[string]any{"tags": map[string]any{"0": "a", "2": "b"}}, status: http.StatusUnprocessableEntity, path: "errors.tags", want: []string{"The tags field must be a list."}},
			{body: map[string]any{"fixed": map[string]any{"0": "a", "2": "b"}}, status: http.StatusUnprocessableEntity, path: "errors.fixed", want: []string{"The fixed field must be a list."}},
			{body: map[string]any{"fixed3": map[string]any{"0": "a", "2": "b"}}, status: http.StatusUnprocessableEntity, path: "errors.fixed3", want: []string{"The fixed3 field must be a list."}},
			// Genuine lists pass in JSON, form encoding, and direct struct validation.
			{body: map[string]any{
				"tags":   []string{"a", "b"},
				"fixed":  []string{"x", "y"},
				"fixed3": []string{"p", "q", "r"},
			}, status: http.StatusOK},
		})
		c.Post("/", url.Values{
			"tags[0]":  {"a"},
			"tags[1]":  {"b"},
			"fixed[0]": {"x"},
			"fixed[1]": {"y"},
		}).AssertOK()

		direct := listShapeForm{
			Tags:   []string{"a", "b"},
			Fixed:  [2]string{"x", "y"},
			Fixed3: [3]string{"p", "q", "r"},
		}
		errs, err := (validation.Validator{}).Validate(t.Context(), validation.Input{Target: &direct})
		if err != nil || len(errs) != 0 {
			t.Fatalf("expected direct Target slices/arrays to pass rule.List, got errs=%v err=%v", errs, err)
		}
	})

	t.Run("invalid ancestor skips child each rules in HTTP", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[invalidAncestorEachForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(form)
		}).WithHeader("Accept", "application/json")

		c.PostJSON("/", map[string]any{
			"items": map[string]any{"a": 1},
			"fixed": []int{1, 2, 3},
		}).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"items": {"The items field must be a list."},
				"fixed": {"The fixed field must not have more than 2 items."},
			})
	})

	t.Run("multipart nested numeric upload conflicts fail deterministically", func(t *testing.T) {
		type docsForm struct {
			Docs []*web.Upload `json:"docs"`
		}
		c := client(t, func(r *web.Request) *web.Response {
			form, err := r.Validate[docsForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]int{"count": len(form.Docs)})
		}).WithHeader("Accept", "application/json")

		// Nested numeric paths docs[0] + docs[0][0] must deterministically return 422.
		for range 100 {
			c.Upload("/", nil,
				webtest.File{Field: "docs[0]", Name: "a.txt", Content: []byte("a")},
				webtest.File{Field: "docs[0][0]", Name: "b.txt", Content: []byte("b")},
			).AssertStatus(http.StatusUnprocessableEntity).
				AssertJSONPath("errors.docs", []string{"The docs field must be a file."})
		}

		// Direct upload beside indexed child (docs + docs[0]) also fails deterministically.
		c.Upload("/", nil,
			webtest.File{Field: "docs", Name: "a.txt", Content: []byte("a")},
			webtest.File{Field: "docs[0]", Name: "b.txt", Content: []byte("b")},
		).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors.docs", []string{"The docs field must be a file."})

		// Normal indexed uploads docs[0] + docs[1] continue to succeed.
		c.Upload("/", nil,
			webtest.File{Field: "docs[0]", Name: "a.txt", Content: []byte("a")},
			webtest.File{Field: "docs[1]", Name: "b.txt", Content: []byte("b")},
		).AssertOK().AssertJSON(map[string]any{"count": 2})
	})

	t.Run("validate into zeroes pre populated exported fields on null and keeps unexported", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			note := "stale-note"
			optNote := "stale-opt"
			form := validateIntoClearForm{
				Title:  "stale-title",
				Count:  42,
				Note:   &note,
				Tags:   []string{"a"},
				Meta:   map[string]string{"k": "v"},
				Codes:  [2]int{1, 2},
				At:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				Opt:    validation.Sometimes[*string]{Value: &optNote, Present: true},
				secret: "keep-me",
			}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"title":       form.Title,
				"count":       form.Count,
				"note_nil":    form.Note == nil,
				"tags_nil":    form.Tags == nil,
				"meta_nil":    form.Meta == nil,
				"codes":       form.Codes,
				"at_zero":     form.At.IsZero(),
				"opt_present": form.Opt.Present,
				"opt_nil":     form.Opt.Value == nil,
				"secret":      form.secret,
			})
		}).WithHeader("Accept", "application/json")

		// Explicit JSON nulls must clear every pre-populated exported field while preserving unexported fields.
		c.PostBody("/", "application/json", []byte(`{
			"title": null,
			"count": null,
			"note": null,
			"tags": null,
			"meta": null,
			"codes": null,
			"at": null,
			"opt": null
		}`)).AssertOK().AssertJSON(map[string]any{
			"title":       "",
			"count":       0,
			"note_nil":    true,
			"tags_nil":    true,
			"meta_nil":    true,
			"codes":       []int{0, 0},
			"at_zero":     true,
			"opt_present": true,
			"opt_nil":     true,
			"secret":      "keep-me",
		})

		// Omitted fields in ValidateInto also clear pre-populated exported fields.
		c.PostBody("/", "application/json", []byte(`{}`)).AssertOK().AssertJSON(map[string]any{
			"title":       "",
			"count":       0,
			"note_nil":    true,
			"tags_nil":    true,
			"meta_nil":    true,
			"codes":       []int{0, 0},
			"at_zero":     true,
			"opt_present": false,
			"opt_nil":     true,
			"secret":      "keep-me",
		})

		// QueryInto with explicit nil on Sometimes[*string] clears the pointer value.
		type queryOptForm struct {
			Opt validation.Sometimes[*string] `json:"opt"`
		}
		cQuery := client(t, web.Handler(func(r *web.Request) *web.Response {
			old := "stale"
			q := queryOptForm{Opt: validation.Sometimes[*string]{Value: &old, Present: true}}
			if err := r.QueryInto(&q); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"present": q.Opt.Present,
				"is_nil":  q.Opt.Value == nil,
			})
		}).Through(middleware.ConvertEmptyStrings{})).WithHeader("Accept", "application/json")

		cQuery.Get("/?opt=").AssertOK().AssertJSON(map[string]any{
			"present": true,
			"is_nil":  true,
		})
	})

	t.Run("null value items honor Required.Message and do not trigger Invalid", func(t *testing.T) {
		c := client(t, web.Handler(func(r *web.Request) *web.Response {
			form, err := r.Validate[nullItemMessagesForm]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(form)
		}).Through(middleware.ConvertEmptyStrings{})).WithHeader("Accept", "application/json")

		// Blank string (converted to null) and explicit null honor Required.Message,
		// keep the required floor when Required is omitted (ids.0), and never trigger Invalid.
		c.PostBody("/", "application/json", []byte(`{
			"tags": ["a", "", "a"],
			"ids": [null],
			"codes": [10],
			"age": null
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"tags.0":  {"Tag #1 is listed twice."},
				"tags.1":  {"Tag #2 can't be blank."},
				"tags.2":  {"Tag #3 is listed twice."},
				"ids.0":   {"The ids.0 field is required."},
				"codes.1": {"Code #2 is required."},
				"age":     {"Please provide an age."},
			})

		// Explicit JSON null in []string also honors Required.Message rather than Invalid.
		c.PostBody("/", "application/json", []byte(`{
			"tags": ["a", null],
			"ids": [1],
			"codes": [10, 20]
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"tags.1": {"Tag #2 can't be blank."},
			})

		// Real type mismatches still use Invalid.
		c.PostBody("/", "application/json", []byte(`{
			"tags": ["a", 123],
			"ids": ["bad"],
			"codes": [10, "bad"],
			"age": "abc"
		}`)).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"tags.1":  {"Tag #2 must be text."},
				"ids.0":   {"ID #1 must be a number."},
				"codes.1": {"Code #2 must be a number."},
				"age":     {"Age must be a whole number."},
			})
	})
}
