package web_test

import (
	"context"
	"math/big"
	"net/http"
	"testing"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/middleware"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type bigLimit struct {
	Limit big.Int `json:"limit"`
}

func (f *bigLimit) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Limit, rule.Max(1000)))
}

type queryBlankDefaultForm struct {
	Mode   string                       `json:"mode"`
	Status *string                      `json:"status"`
	Role   validation.Sometimes[string] `json:"role"`
	Secret string                       `json:"secret"`
}

func (f *queryBlankDefaultForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Mode, rule.In("strict", "relaxed")),
		rule.Field(&f.Secret, rule.When(f.Mode == "strict", rule.Required)),
	)
}

type queryFloat32DecimalForm struct {
	Step float32 `json:"step"`
	Page int     `json:"page"`
}

func (f *queryFloat32DecimalForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Step, rule.Decimal(1), rule.MultipleOf(0.1)),
		rule.Field(&f.Page, rule.Min(1)),
	)
}

type nestedQueryRangeDiff struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

func (r *nestedQueryRangeDiff) Rules() validation.Rules {
	return validation.For(r,
		rule.Field(&r.Max, rule.Different(&r.Min)),
	)
}

type nestedQueryRangeGTE struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

func (r *nestedQueryRangeGTE) Rules() validation.Rules {
	return validation.For(r,
		rule.Field(&r.Max, rule.GTE(&r.Min)),
	)
}

type nestedQuerySearch struct {
	Range nestedQueryRangeDiff `json:"range"`
	Limit int                  `json:"limit"`
}

func (s *nestedQuerySearch) Rules() validation.Rules {
	return validation.For(s,
		rule.Field(&s.Limit, rule.Required, rule.Different(&s.Range.Min)),
	)
}

type nestedQuerySearchGTE struct {
	Range nestedQueryRangeGTE `json:"range"`
}

type nestedQueryPtrSearch struct {
	Range *nestedQueryRangeGTE `json:"range"`
}

type NestedEmbedPaging struct {
	Page    int `json:"page"`
	PerPage int `json:"per_page"`
}

func (p *NestedEmbedPaging) Rules() validation.Rules {
	return validation.For(p,
		rule.Field(&p.Page, rule.Min(1), rule.Max(100), rule.Different(&p.PerPage)),
		rule.Field(&p.PerPage, rule.Min(1), rule.Max(100)),
	)
}

type nestedEmbedFilter struct {
	*NestedEmbedPaging
	Sort string `json:"sort"`
}

type nestedEmbedSearch struct {
	Filter nestedEmbedFilter `json:"filter"`
}

type queryRequiredDateRange struct {
	Start date.Date `json:"start"`
	End   date.Date `json:"end"`
}

func (d *queryRequiredDateRange) Rules() validation.Rules {
	return validation.For(d,
		rule.Field(&d.Start, rule.Required),
		rule.Field(&d.End, rule.Required, rule.AfterOrEqual(&d.Start)),
	)
}

type queryPtrNestedRequiredForm struct {
	Page  int                     `json:"page"`
	Range *queryRequiredDateRange `json:"range"`
}

type queryPtrNestedPartialForm struct {
	Page  int                          `json:"page"`
	Range *queryDateRangeRequiredStart `json:"range"`
}

type queryPtrNestedStrictParentForm struct {
	Range *queryRequiredDateRange `json:"range"`
}

func (f *queryPtrNestedStrictParentForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Range, rule.Required),
	)
}

type queryArrayRequiredStructForm struct {
	Page   int                       `json:"page"`
	Ranges [2]queryRequiredDateRange `json:"ranges"`
	Tags   [2]string                 `json:"tags"`
}

func (f *queryArrayRequiredStructForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags, rule.Each(rule.Required, rule.Min(1))),
	)
}

type queryArrayZeroElementForm struct {
	Codes [2]int `json:"codes"`
}

func (f *queryArrayZeroElementForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Codes, rule.Each(rule.Min(1))),
	)
}

type queryArrayStrictParentForm struct {
	Ranges [2]queryRequiredDateRange `json:"ranges"`
}

func (f *queryArrayStrictParentForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Ranges, rule.Required),
	)
}

type queryArrayRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

func (rg *queryArrayRange) Rules() validation.Rules {
	return validation.For(rg,
		rule.Field(&rg.Max, rule.Different(&rg.Min), rule.Func(func(_ context.Context, field validation.Field) error {
			raw, ok := field.Input()["cap"]
			if !ok {
				return nil
			}
			capField := validation.Field{Value: raw}
			limit, ok := capField.Number()
			if !ok {
				return nil
			}
			val, ok := field.Number()
			if ok && val > limit {
				return field.Fail("The :attribute exceeds cap.")
			}
			return nil
		})),
	)
}

type queryArrayStructForm struct {
	Cap    int                `json:"cap"`
	Ranges [2]queryArrayRange `json:"ranges"`
}

type queryArrayPtrStructForm struct {
	Cap    int                 `json:"cap"`
	Ranges [2]*queryArrayRange `json:"ranges"`
}

// TestQueryIntoKeepsDefaults checks that QueryInto restores each default, of every field shape, that a missing, blank, or rejected parameter leaves in place.
func TestQueryIntoKeepsDefaults(t *testing.T) {
	t.Run("keeps a text unmarshaler default when its value fails", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			var filters bigLimit
			filters.Limit.SetInt64(7)
			if err := r.QueryInto(&filters); err != nil {
				return web.Fail(err)
			}

			return web.JSON(map[string]string{"limit": filters.Limit.String()})
		})

		// big.Int's UnmarshalText reuses the digits of the value it replaces, so
		// decoding in place used to overwrite the default QueryInto restores.
		assertRequests(t, c, []requestCase{
			{query: "/?limit=100000", status: http.StatusOK, want: map[string]any{"limit": "7"}},
			{query: "/?limit=abc", status: http.StatusOK, want: map[string]any{"limit": "7"}},
			{query: "/?limit=999", status: http.StatusOK, want: map[string]any{"limit": "999"}},
		})
	})

	t.Run("preserves string defaults when blank without convert empty strings", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			active := "active"
			f := queryBlankDefaultForm{
				Mode:   "strict",
				Status: &active,
				Role:   validation.Sometimes[string]{Value: "user", Present: true},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"mode":         f.Mode,
				"status":       *f.Status,
				"role":         f.Role.Value,
				"role_present": f.Role.Present,
				"secret":       f.Secret,
			})
		}).WithHeader("Accept", "application/json")

		// Without ConvertEmptyStrings, ?mode= must NOT wipe Mode:"strict", so
		// rule.When(f.Mode == "strict", rule.Required) still rejects missing secret.
		assertRequests(t, c, []requestCase{
			{query: "/?mode=", status: http.StatusBadRequest, path: "errors.secret", want: []string{"The secret field is required."}},
			{query: "/?mode=%20%20", status: http.StatusBadRequest, path: "errors.secret", want: []string{"The secret field is required."}},
			// Blank ?secret= on a Required string field also fails with 400.
			{query: "/?mode=&secret=", status: http.StatusBadRequest, path: "errors.secret", want: []string{"The secret field is required."}},
			// Blank ?mode=, ?status=, ?role= preserve defaults when secret is provided.
			{query: "/?mode=&status=&role=&secret=ok", status: http.StatusOK, want: map[string]any{
				"mode":         "strict",
				"status":       "active",
				"role":         "user",
				"role_present": true,
				"secret":       "ok",
			}},
			// Explicit non-blank values still overwrite defaults cleanly.
			{query: "/?mode=relaxed&status=paused&role=admin", status: http.StatusOK, want: map[string]any{
				"mode":         "relaxed",
				"status":       "paused",
				"role":         "admin",
				"role_present": true,
				"secret":       "",
			}},
		})
	})

	t.Run("preserves float32 default precision for decimal rule", func(t *testing.T) {
		c := queryClient(t, func() queryFloat32DecimalForm {
			return queryFloat32DecimalForm{Step: float32(0.1), Page: 1}
		})

		assertRequests(t, c, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"step": float32(0.1), "page": 1}},
			{query: "/?page=2", status: http.StatusOK, want: map[string]any{"step": float32(0.1), "page": 2}},
			{query: "/?step=0.25&page=3", status: http.StatusOK, want: map[string]any{"step": float32(0.1), "page": 3}},
			{query: "/?step=0.5&page=4", status: http.StatusOK, want: map[string]any{"step": float32(0.5), "page": 4}},
		})
	})

	t.Run("preserves nested struct defaults when partially sent", func(t *testing.T) {
		// ?range[max]=10 with Different(&r.Min) when Min defaults to 10 resets range.
		cDiff := queryClient(t, func() nestedQuerySearch {
			return nestedQuerySearch{Range: nestedQueryRangeDiff{Min: 10, Max: 20}, Limit: 5}
		})

		assertRequests(t, cDiff, []requestCase{
			{query: "/?range[max]=10&limit=5", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 20},
				"limit": 5,
			}},
			// ?range[max]=30&limit=10 with Different(&s.Range.Min) fails 400.
			{query: "/?range[max]=30&limit=10", status: http.StatusBadRequest, path: "errors.limit", want: []string{"The limit field and range.min must be different."}},
		})

		// ?range[max]=25 with GTE(&r.Min) passes with Min=10, Max=25; ?range[max]=5 resets.
		cGTE := queryClient(t, func() nestedQuerySearchGTE {
			return nestedQuerySearchGTE{Range: nestedQueryRangeGTE{Min: 10, Max: 20}}
		})

		assertRequests(t, cGTE, []requestCase{
			{query: "/?range[max]=25", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 25},
			}},
			{query: "/?range[max]=5", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 20},
			}},
		})

		// Nested pointer-to-struct default is also preserved without mutating saved snapshot.
		cPtr := queryClient(t, func() nestedQueryPtrSearch {
			return nestedQueryPtrSearch{Range: &nestedQueryRangeGTE{Min: 10, Max: 20}}
		})

		assertRequests(t, cPtr, []requestCase{
			{query: "/?range[max]=25", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 25},
			}},
			{query: "/?range[max]=5", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 20},
			}},
		})
	})

	t.Run("preserves defaults for nested embedded pointer struct", func(t *testing.T) {
		origPaging := &NestedEmbedPaging{Page: 1, PerPage: 20}
		c := client(t, func(r *web.Request) *web.Response {
			s := nestedEmbedSearch{
				Filter: nestedEmbedFilter{
					NestedEmbedPaging: origPaging,
					Sort:              "asc",
				},
			}
			if err := r.QueryInto(&s); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"page":     s.Filter.Page,
				"per_page": s.Filter.PerPage,
				"sort":     s.Filter.Sort,
			})
		}).WithHeader("Accept", "application/json")

		// Failing nested embedded pointer field drops filter and restores untouched defaults.
		c.Get("/?filter[page]=999999").AssertOK().AssertJSON(map[string]any{
			"page":     1,
			"per_page": 20,
			"sort":     "asc",
		})
		if origPaging.Page != 1 {
			t.Fatalf("caller's shared *NestedEmbedPaging was mutated to Page=%d, want 1", origPaging.Page)
		}

		// Cross-field Different(&p.PerPage) sees preserved default PerPage=20 and drops filter.
		c.Get("/?filter[page]=20").AssertOK().AssertJSON(map[string]any{
			"page":     1,
			"per_page": 20,
			"sort":     "asc",
		})
		if origPaging.Page != 1 {
			t.Fatalf("caller's shared *NestedEmbedPaging was mutated to Page=%d, want 1", origPaging.Page)
		}

		// Valid query updates page while keeping defaults and leaving caller's original pointer untouched.
		c.Get("/?filter[page]=5").AssertOK().AssertJSON(map[string]any{
			"page":     5,
			"per_page": 20,
			"sort":     "asc",
		})
		if origPaging.Page != 1 {
			t.Fatalf("caller's shared *NestedEmbedPaging was mutated to Page=%d, want 1", origPaging.Page)
		}
	})

	t.Run("preserves defaults for sometimes struct", func(t *testing.T) {
		type valueForm struct {
			Range validation.Sometimes[nestedQueryRangeDiff] `json:"range"`
		}
		cVal := client(t, func(r *web.Request) *web.Response {
			f := valueForm{
				Range: validation.Sometimes[nestedQueryRangeDiff]{
					Value:   nestedQueryRangeDiff{Min: 50, Max: 100},
					Present: true,
				},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"present": f.Range.Present,
				"min":     f.Range.Value.Min,
				"max":     f.Range.Value.Max,
			})
		}).WithHeader("Accept", "application/json")

		// ?range[max]=50 collides with preserved default Min=50 via Different(&rg.Min) and reverts to default.
		assertRequests(t, cVal, []requestCase{
			{query: "/?range[max]=50", status: http.StatusOK, want: map[string]any{
				"present": true,
				"min":     50,
				"max":     100,
			}},
			// ?range[max]=75 differs from preserved default Min=50 and succeeds.
			{query: "/?range[max]=75", status: http.StatusOK, want: map[string]any{
				"present": true,
				"min":     50,
				"max":     75,
			}},
		})

		// Same behavior for Sometimes[*nestedQueryRangeDiff].
		type ptrForm struct {
			Range validation.Sometimes[*nestedQueryRangeDiff] `json:"range"`
		}
		origRange := &nestedQueryRangeDiff{Min: 50, Max: 100}
		cPtr := client(t, func(r *web.Request) *web.Response {
			f := ptrForm{
				Range: validation.Sometimes[*nestedQueryRangeDiff]{
					Value:   origRange,
					Present: true,
				},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"present": f.Range.Present,
				"min":     f.Range.Value.Min,
				"max":     f.Range.Value.Max,
			})
		}).WithHeader("Accept", "application/json")

		assertRequests(t, cPtr, []requestCase{
			{query: "/?range[max]=50", status: http.StatusOK, want: map[string]any{
				"present": true,
				"min":     50,
				"max":     100,
			}},
			{query: "/?range[max]=75", status: http.StatusOK, want: map[string]any{
				"present": true,
				"min":     50,
				"max":     75,
			}},
		})
		if origRange.Max != 100 {
			t.Fatalf("caller's shared *nestedQueryRangeDiff was mutated to Max=%d, want 100", origRange.Max)
		}

		// An absent Sometimes (Present: false) does not leak stale struct values as defaults.
		cAbsent := client(t, func(r *web.Request) *web.Response {
			f := valueForm{
				Range: validation.Sometimes[nestedQueryRangeDiff]{
					Value:   nestedQueryRangeDiff{Min: 50, Max: 100},
					Present: false,
				},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"present": f.Range.Present,
				"min":     f.Range.Value.Min,
				"max":     f.Range.Value.Max,
			})
		}).WithHeader("Accept", "application/json")

		cAbsent.Get("/?range[max]=50").AssertOK().AssertJSON(map[string]any{
			"present": true,
			"min":     0,
			"max":     50,
		})
	})

	t.Run("allows omitted pointer nested struct defaults with required", func(t *testing.T) {
		jan1 := date.Date{Year: 2026, Month: time.January, Day: 1}
		jan31 := date.Date{Year: 2026, Month: time.January, Day: 31}

		c := client(t, func(r *web.Request) *web.Response {
			f := queryPtrNestedRequiredForm{
				Page:  1,
				Range: &queryRequiredDateRange{Start: jan1, End: jan31},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"page":  f.Page,
				"start": f.Range.Start.String(),
				"end":   f.Range.End.String(),
			})
		}).WithHeader("Accept", "application/json")

		// Omitted *NestedStruct default skips inner Required on GET / and GET /?page=2.
		assertRequests(t, c, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"page": 1, "start": "2026-01-01", "end": "2026-01-31"}},
			{query: "/?page=2", status: http.StatusOK, want: map[string]any{
				"page": 2, "start": "2026-01-01", "end": "2026-01-31",
			}},
			// Submitting complete valid range updates it.
			{query: "/?range[start]=2026-01-10&range[end]=2026-01-20", status: http.StatusOK, want: map[string]any{
				"page": 1, "start": "2026-01-10", "end": "2026-01-20",
			}},
			// Submitting incomplete range triggers inner Required on end, drops range, restores defaults.
			{query: "/?range[start]=2026-01-10", status: http.StatusOK, want: map[string]any{
				"page": 1, "start": "2026-01-01", "end": "2026-01-31",
			}},
		})

		// When End is optional (not Required), partial ?range[start]=... keeps default End and checks AfterOrEqual.
		cPartial := client(t, func(r *web.Request) *web.Response {
			f := queryPtrNestedPartialForm{
				Page:  1,
				Range: &queryDateRangeRequiredStart{Start: jan1, End: jan31},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"page":  f.Page,
				"start": f.Range.Start.String(),
				"end":   f.Range.End.String(),
			})
		}).WithHeader("Accept", "application/json")

		assertRequests(t, cPartial, []requestCase{
			{query: "/?range[start]=2026-01-10", status: http.StatusOK, want: map[string]any{
				"page": 1, "start": "2026-01-10", "end": "2026-01-31",
			}},
			{query: "/?range[start]=2026-02-10", status: http.StatusOK, want: map[string]any{
				"page": 1, "start": "2026-01-01", "end": "2026-01-31",
			}},
		})

		// Empty non-nil *NestedStruct with no other defaults also succeeds on GET /.
		cEmpty := client(t, func(r *web.Request) *web.Response {
			f := queryPtrNestedRequiredForm{Range: &queryRequiredDateRange{}}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"non_nil": f.Range != nil})
		}).WithHeader("Accept", "application/json")
		cEmpty.Get("/").AssertOK().AssertJSON(map[string]any{"non_nil": true})

		// Explicit rule.Required on the pointer field itself still fails 400 when omitted.
		cStrict := client(t, func(r *web.Request) *web.Response {
			f := queryPtrNestedStrictParentForm{Range: &queryRequiredDateRange{Start: jan1, End: jan31}}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")
		cStrict.Get("/").
			AssertStatus(http.StatusBadRequest).
			AssertJSONPath("errors.range", []string{"The range field is required."})

		// Regular Validate / ValidateInto without Defaults keeps exact existing behavior.
		cPost := client(t, func(r *web.Request) *web.Response {
			f := queryPtrNestedRequiredForm{Range: &queryRequiredDateRange{Start: jan1, End: jan31}}
			if err := r.ValidateInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"nil_range": f.Range == nil})
		}).WithHeader("Accept", "application/json")
		assertRequests(t, cPost, []requestCase{
			{body: map[string]any{}, status: http.StatusOK, want: map[string]any{"nil_range": true}},
			{body: map[string]any{"range": map[string]any{"start": "2026-01-10"}}, status: http.StatusUnprocessableEntity, invalid: []string{"range.end"}},
		})
	})

	t.Run("omitted fixed size array defaults", func(t *testing.T) {
		jan1 := date.Date{Year: 2026, Month: time.January, Day: 1}
		jan31 := date.Date{Year: 2026, Month: time.January, Day: 31}

		c := client(t, func(r *web.Request) *web.Response {
			f := queryArrayRequiredStructForm{
				Page: 1,
				Ranges: [2]queryRequiredDateRange{
					{Start: jan1, End: jan31},
					{Start: jan1, End: jan31},
				},
				Tags: [2]string{"a", "b"},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"page": f.Page, "tags": f.Tags})
		}).WithHeader("Accept", "application/json")

		// Omitted [N]Struct and [N]T defaults skip inner Required on GET / and GET /?page=2.
		assertRequests(t, c, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"page": 1, "tags": []string{"a", "b"}}},
			{query: "/?page=2", status: http.StatusOK, want: map[string]any{"page": 2, "tags": []string{"a", "b"}}},
		})

		// Non-zero default array with a zero element [2]int{0, 5} still enforces Each(Min(1)).
		cZeroElem := queryClient(t, func() queryArrayZeroElementForm {
			return queryArrayZeroElementForm{Codes: [2]int{0, 5}}
		})
		cZeroElem.Get("/").
			AssertStatus(http.StatusBadRequest).
			AssertJSONPath("errors", map[string][]string{
				"codes.0": {"The codes.0 field must be at least 1."},
			})

		// Unset all-zero array default [2]int{0, 0} passes on GET /.
		cUnset := queryClient(t, func() queryArrayZeroElementForm {
			return queryArrayZeroElementForm{}
		})
		cUnset.Get("/").AssertOK().AssertJSON(map[string]any{"codes": []int{0, 0}})

		// Explicit rule.Required on the array field itself still fails 400 when omitted.
		cStrict := client(t, func(r *web.Request) *web.Response {
			f := queryArrayStrictParentForm{
				Ranges: [2]queryRequiredDateRange{{Start: jan1, End: jan31}, {Start: jan1, End: jan31}},
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")
		cStrict.Get("/").
			AssertStatus(http.StatusBadRequest).
			AssertJSONPath("errors.ranges", []string{"The ranges field is required."})
	})

	t.Run("fixed size array structs clear stale defaults and validate omitted", func(t *testing.T) {
		cVal := queryClient(t, func() queryArrayStructForm {
			return queryArrayStructForm{
				Cap:    200,
				Ranges: [2]queryArrayRange{{Min: 50, Max: 100}, {Min: 60, Max: 120}},
			}
		})

		// Submitting partial element on index 0 or non-contiguous index 1 zeroes array elements
		// before decoding instead of leaking stale Min=50 (which would violate Different(&rg.Min)
		// with max=50!).
		assertRequests(t, cVal, []requestCase{
			{query: "/?ranges[0][max]=50", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 0, "max": 50},
					map[string]any{"min": 0, "max": 0},
				},
			}},
			{query: "/?ranges[1][max]=50", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 0, "max": 50},
					map[string]any{"min": 0, "max": 0},
				},
			}},
			// Invalid submitted range (min == max violates Different) reverts to the saved default array.
			{query: "/?ranges[0][min]=30&ranges[0][max]=30", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 50, "max": 100},
					map[string]any{"min": 60, "max": 120},
				},
			}},
			// When ranges is omitted, element rules still run against default array values.
			{query: "/?cap=10", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 50, "max": 100},
					map[string]any{"min": 60, "max": 120},
				},
			}},
			{query: "/?cap=150", status: http.StatusOK, want: map[string]any{
				"cap": 150,
				"ranges": []any{
					map[string]any{"min": 50, "max": 100},
					map[string]any{"min": 60, "max": 120},
				},
			}},
		})

		// Same checks for [2]*queryArrayRange without mutating caller's shared pointers.
		shared0 := &queryArrayRange{Min: 50, Max: 100}
		shared1 := &queryArrayRange{Min: 60, Max: 120}
		cPtr := queryClient(t, func() queryArrayPtrStructForm {
			return queryArrayPtrStructForm{
				Cap:    200,
				Ranges: [2]*queryArrayRange{shared0, shared1},
			}
		})

		assertRequests(t, cPtr, []requestCase{
			{query: "/?ranges[0][max]=50", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 0, "max": 50},
					nil,
				},
			}},
			{query: "/?ranges[1][max]=50", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 0, "max": 50},
					nil,
				},
			}},
			{query: "/?cap=10", status: http.StatusOK, want: map[string]any{
				"cap": 200,
				"ranges": []any{
					map[string]any{"min": 50, "max": 100},
					map[string]any{"min": 60, "max": 120},
				},
			}},
		})
		if shared0.Min != 50 || shared0.Max != 100 || shared1.Min != 60 || shared1.Max != 120 {
			t.Fatalf("caller's shared array element pointers were mutated: %+v %+v", shared0, shared1)
		}
	})
}

type paginatedStrictQuery struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *paginatedStrictQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100)),
		rule.Field(&q.Offset, rule.Required, rule.LTE(&q.Limit)),
	)
}

type paginatedOptionalQuery struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *paginatedOptionalQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100)),
		rule.Field(&q.Offset, rule.LTE(&q.Limit)),
	)
}

type strictModeQuery struct {
	Mode string `json:"mode"`
	Q    string `json:"q"`
}

func (q *strictModeQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Mode, rule.In("strict", "relaxed")),
		rule.Field(&q.Q, rule.When(q.Mode == "strict", rule.Required)),
	)
}

type nestedQueryFilter struct {
	Kind  string `json:"kind"`
	Token string `json:"token"`
}

func (f *nestedQueryFilter) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Kind, rule.In("public", "private")),
		rule.Field(&f.Token, rule.When(f.Kind == "private", rule.Required)),
	)
}

type nestedFilterQuery struct {
	Filter nestedQueryFilter `json:"filter"`
}

type diffQueryStrict struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *diffQueryStrict) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100)),
		rule.Field(&q.Offset, rule.Required, rule.Different(&q.Limit)),
	)
}

type diffQueryOptional struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *diffQueryOptional) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100)),
		rule.Field(&q.Offset, rule.Different(&q.Limit)),
	)
}

type queryDateRange struct {
	Start date.Date `json:"start"`
	End   date.Date `json:"end"`
	Page  int       `json:"page"`
}

func (q *queryDateRange) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.End, rule.AfterOrEqual(&q.Start)),
		rule.Field(&q.Page, rule.Min(1)),
	)
}

type queryDateRangeRequiredStart struct {
	Start date.Date `json:"start"`
	End   date.Date `json:"end"`
}

func (q *queryDateRangeRequiredStart) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Start, rule.Required),
		rule.Field(&q.End, rule.AfterOrEqual(&q.Start)),
	)
}

type queryDiffOnDefault struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *queryDiffOnDefault) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100), rule.Different(&q.Offset)),
	)
}

type queryDiffOnDefaultStrict struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *queryDiffOnDefaultStrict) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Max(100), rule.Different(&q.Offset)),
		rule.Field(&q.Offset, rule.Required),
	)
}

type queryModeLimit struct {
	Mode  string `json:"mode"`
	Limit int    `json:"limit"`
}

func (q *queryModeLimit) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Mode, rule.In("relaxed", "strict")),
		rule.Field(&q.Limit, rule.When(q.Mode == "strict", rule.Max(10))),
	)
}

type querySometimesDateRange struct {
	Start date.Date                       `json:"start"`
	End   validation.Sometimes[date.Date] `json:"end"`
}

func (q *querySometimesDateRange) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.End, rule.AfterOrEqual(&q.Start)),
	)
}

type queryDefaultSliceMapForm struct {
	Tags   []string                                `json:"tags"`
	PtrTag *[]string                               `json:"ptr_tags"`
	OptTag validation.Sometimes[[]string]          `json:"opt_tags"`
	Meta   map[string]string                       `json:"meta"`
	PtrMap *map[string]string                      `json:"ptr_meta"`
	OptMap validation.Sometimes[map[string]string] `json:"opt_meta"`
	Scores []int                                   `json:"scores"`
	Limits map[string]int                          `json:"limits"`
	Matrix [][]int                                 `json:"matrix"`
	Groups map[string][]string                     `json:"groups"`
	Ban    string                                  `json:"ban"`
	Cap    int                                     `json:"cap"`
	Mode   string                                  `json:"mode"`
	Page   int                                     `json:"page"`
}

func (f *queryDefaultSliceMapForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags, rule.Each(rule.Required, rule.Different(&f.Ban)), rule.When(f.Mode == "strict", rule.Each(rule.In("only")))),
		rule.Field(&f.PtrTag, rule.Each(rule.Different(&f.Ban))),
		rule.Field(&f.OptTag, rule.Each(rule.Different(&f.Ban))),
		rule.Field(&f.Meta, rule.Each(rule.Required, rule.Different(&f.Ban)), rule.When(f.Mode == "strict_map", rule.Each(rule.In("only")))),
		rule.Field(&f.PtrMap, rule.Each(rule.Different(&f.Ban))),
		rule.Field(&f.OptMap, rule.Each(rule.Different(&f.Ban))),
		rule.Field(&f.Scores, rule.Each(rule.LTE(&f.Cap))),
		rule.Field(&f.Limits, rule.Each(rule.LTE(&f.Cap))),
		rule.Field(&f.Matrix, rule.Each(rule.Each(rule.LTE(&f.Cap)))),
		rule.Field(&f.Groups, rule.Each(rule.Each(rule.Different(&f.Ban)))),
		rule.Field(&f.Page, rule.Min(1)),
	)
}

type queryStrictSliceMapForm struct {
	Tags []string          `json:"tags"`
	Meta map[string]string `json:"meta"`
	Ban  string            `json:"ban"`
}

func (f *queryStrictSliceMapForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags, rule.Required, rule.Each(rule.Different(&f.Ban))),
		rule.Field(&f.Meta, rule.Required, rule.Each(rule.Different(&f.Ban))),
	)
}

type queryBlankSiblingSame struct {
	Primary   string `json:"primary"`
	Secondary string `json:"secondary"`
	Page      int    `json:"page"`
}

func (f *queryBlankSiblingSame) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Primary, rule.Same(&f.Secondary)),
	)
}

type queryBlankSiblingDates struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Page  int    `json:"page"`
}

func (f *queryBlankSiblingDates) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Start, rule.BeforeOrEqual(&f.End)),
	)
}

type modeConditionalRequiredQuery struct {
	Mode  string `json:"mode"`
	Token string `json:"token"`
}

func (q *modeConditionalRequiredQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Mode, rule.In("strict", "relaxed")),
		rule.Field(&q.Token, rule.Required, rule.When(q.Mode != "relaxed", rule.Min(10))),
	)
}

type boundedPaginatedStrictQuery struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (q *boundedPaginatedStrictQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.Limit, rule.Min(1), rule.Max(100)),
		rule.Field(&q.Offset, rule.Required, rule.Min(0), rule.LTE(&q.Limit)),
	)
}

// TestQueryIntoChecksRulesAgainstDefaults checks that dropping a rejected parameter never leaves a combination of submitted values and defaults that the rules reject.
func TestQueryIntoChecksRulesAgainstDefaults(t *testing.T) {
	t.Run("prevents cross field and conditional fallback bypasses", func(t *testing.T) {
		// Dropping invalid limit breaks required offset's LTE(&f.Limit), so QueryInto fails 400.
		cStrict := queryClient(t, func() paginatedStrictQuery {
			return paginatedStrictQuery{Limit: 10}
		})

		assertRequests(t, cStrict, []requestCase{
			{query: "/?limit=999999&offset=500", status: http.StatusBadRequest, path: "errors", want: map[string][]string{
				"offset": {"The offset field must be less than or equal to 10."},
			}},
			{query: "/?limit=999999&offset=5", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 5}},
			{query: "/?limit=50&offset=25", status: http.StatusOK, want: map[string]any{"limit": 50, "offset": 25}},
		})

		// When offset is optional, dropping invalid limit also drops inconsistent offset back to its default.
		cOpt := queryClient(t, func() paginatedOptionalQuery {
			return paginatedOptionalQuery{Limit: 10}
		})

		cOpt.Get("/?limit=999999&offset=500").
			AssertOK().
			AssertJSON(map[string]any{"limit": 10, "offset": 0})

		// ?mode=bogus resets Mode to default "strict", which makes Q required and fails 400.
		cMode := queryClient(t, func() strictModeQuery {
			return strictModeQuery{Mode: "strict"}
		})

		assertRequests(t, cMode, []requestCase{
			{query: "/?mode=bogus", status: http.StatusBadRequest, path: "errors.q", want: []string{"The q field is required."}},
			{query: "/?mode=bogus&q=hello", status: http.StatusOK, want: map[string]any{"mode": "strict", "q": "hello"}},
		})

		// Nested struct's Rules() sees reset default Filter (Kind: "private") during re-validation and fails 400.
		cNested := queryClient(t, func() nestedFilterQuery {
			return nestedFilterQuery{Filter: nestedQueryFilter{Kind: "private"}}
		})

		cNested.Get("/?filter[kind]=bogus").
			AssertStatus(http.StatusBadRequest).
			AssertJSONPath("errors", map[string][]string{
				"filter.kind": {"The selected filter.kind is invalid."},
			})
	})

	t.Run("enforces different against restored and omitted defaults", func(t *testing.T) {
		cStrict := client(t, web.Handler(func(r *web.Request) *web.Response {
			q := diffQueryStrict{Limit: 10}
			if err := r.QueryInto(&q); err != nil {
				return web.Fail(err)
			}
			return web.JSON(q)
		}).Through(middleware.ConvertEmptyStrings{})).WithHeader("Accept", "application/json")

		// Failing limit restores default 10, so offset=10 violates Different(&q.Limit).
		assertRequests(t, cStrict, []requestCase{
			{query: "/?limit=999999&offset=10", status: http.StatusBadRequest, path: "errors.offset", want: []string{"The offset field and limit must be different."}},
			// Omitted limit keeps default 10, so offset=10 violates Different(&q.Limit).
			{query: "/?offset=10", status: http.StatusBadRequest, path: "errors.offset", want: []string{"The offset field and limit must be different."}},
			// Empty limit converted to nil keeps default 10, so offset=10 violates Different(&q.Limit).
			{query: "/?limit=&offset=10", status: http.StatusBadRequest, path: "errors.offset", want: []string{"The offset field and limit must be different."}},
			// Different offset passes when limit falls back to 10.
			{query: "/?limit=999999&offset=20", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 20}},
		})

		// Optional offset conflicting with restored default limit drops back to 0.
		cOpt := queryClient(t, func() diffQueryOptional {
			return diffQueryOptional{Limit: 10}
		})

		cOpt.Get("/?limit=999999&offset=10").
			AssertOK().
			AssertJSON(map[string]any{"limit": 10, "offset": 0})
	})

	t.Run("enforces cross field rules on default bearing omitted fields", func(t *testing.T) {
		jan1 := date.Date{Year: 2026, Month: time.January, Day: 1}
		jan31 := date.Date{Year: 2026, Month: time.January, Day: 31}

		// 1. DateRange with default Start/End and rule on End (AfterOrEqual(&q.Start)).
		cDate := client(t, web.Handler(func(r *web.Request) *web.Response {
			q := queryDateRange{Start: jan1, End: jan31, Page: 1}
			if err := r.QueryInto(&q); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"start": q.Start.String(),
				"end":   q.End.String(),
				"page":  q.Page,
			})
		}).Through(middleware.ConvertEmptyStrings{})).WithHeader("Accept", "application/json")

		assertRequests(t, cDate, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"start": "2026-01-01", "end": "2026-01-31", "page": 1}},
			{query: "/?start=2026-01-10", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-10", "end": "2026-01-31", "page": 1,
			}},
			// Omitted End holds default 2026-01-31, which conflicts with start=2099-01-01;
			// start is dropped while unrelated valid page=3 is preserved.
			{query: "/?start=2099-01-01&page=3", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-01", "end": "2026-01-31", "page": 3,
			}},
			// Submitted end=2026-01-15 fails Pass 1 and reverts to 2026-01-31, which STILL
			// conflicts with start=2099-01-01 on Pass 2, so start is also dropped.
			{query: "/?start=2099-01-01&end=2026-01-15", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-01", "end": "2026-01-31", "page": 1,
			}},
			{query: "/?start=2099-01-01&end=bad", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-01", "end": "2026-01-31", "page": 1,
			}},
			{query: "/?start=2099-01-01&end=", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-01", "end": "2026-01-31", "page": 1,
			}},
			// Valid start=2026-01-10 with invalid end=2026-01-05 keeps start and reverts only end.
			{query: "/?start=2026-01-10&end=2026-01-05", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-10", "end": "2026-01-31", "page": 1,
			}},
		})

		// Strict Start: ?start=2099-01-01 conflicts with default End and must fail 400.
		cDateStrict := client(t, func(r *web.Request) *web.Response {
			q := queryDateRangeRequiredStart{Start: jan1, End: jan31}
			if err := r.QueryInto(&q); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{"start": q.Start.String(), "end": q.End.String()})
		}).WithHeader("Accept", "application/json")

		assertRequests(t, cDateStrict, []requestCase{
			{query: "/?start=2099-01-01", status: http.StatusBadRequest, path: "errors.end", want: []string{"The end field must be a date after or equal to start."}},
			{query: "/?start=2099-01-01&end=2026-01-15", status: http.StatusBadRequest, path: "errors.end", want: []string{"The end field must be a date after or equal to start."}},
			{query: "/", status: http.StatusBadRequest, path: "errors.start", want: []string{"The start field is required."}},
			{query: "/?start=2026-01-10", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-10", "end": "2026-01-31",
			}},
		})

		// 2. NumericRange with default Min/Max (and zero Min) and rule on Max (GTE(&q.Min)).
		cNum := queryClient(t, func() nestedQueryRangeGTE {
			return nestedQueryRangeGTE{Min: 10, Max: 20}
		})

		assertRequests(t, cNum, []requestCase{
			{query: "/?min=15", status: http.StatusOK, want: map[string]any{"min": 15, "max": 20}},
			{query: "/?min=30", status: http.StatusOK, want: map[string]any{"min": 10, "max": 20}},
			{query: "/?min=30&max=15", status: http.StatusOK, want: map[string]any{"min": 10, "max": 20}},
		})

		cNumZeroMin := queryClient(t, func() nestedQueryRangeGTE {
			return nestedQueryRangeGTE{Min: 0, Max: 20}
		})

		assertRequests(t, cNumZeroMin, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"min": 0, "max": 20}},
			{query: "/?min=30", status: http.StatusOK, want: map[string]any{"min": 0, "max": 20}},
		})

		// 3. DiffQuery with rule on Limit (Different(&q.Offset)) where Limit carries default 10.
		cDiff := queryClient(t, func() queryDiffOnDefault {
			return queryDiffOnDefault{Limit: 10}
		})

		assertRequests(t, cDiff, []requestCase{
			{query: "/", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 0}},
			{query: "/?offset=5", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 5}},
			{query: "/?offset=10", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 0}},
			{query: "/?limit=999&offset=10", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 0}},
		})

		cDiffStrict := queryClient(t, func() queryDiffOnDefaultStrict {
			return queryDiffOnDefaultStrict{Limit: 10}
		})

		assertRequests(t, cDiffStrict, []requestCase{
			{query: "/?offset=10", status: http.StatusBadRequest, path: "errors.limit", want: []string{"The limit field and offset must be different."}},
			{query: "/?limit=999&offset=10", status: http.StatusBadRequest, path: "errors.limit", want: []string{"The limit field and offset must be different."}},
		})

		// 4. Nested range default (?range[min]=30 vs default Max=20), conditional rule.When,
		// and Sometimes[date.Date]{Present: true} default.
		cNested := queryClient(t, func() nestedQuerySearchGTE {
			return nestedQuerySearchGTE{Range: nestedQueryRangeGTE{Min: 10, Max: 20}}
		})

		assertRequests(t, cNested, []requestCase{
			{query: "/?range[min]=30", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 10, "max": 20},
			}},
			{query: "/?range[min]=15", status: http.StatusOK, want: map[string]any{
				"range": map[string]any{"min": 15, "max": 20},
			}},
		})

		cWhen := queryClient(t, func() queryModeLimit {
			return queryModeLimit{Mode: "relaxed", Limit: 50}
		})

		assertRequests(t, cWhen, []requestCase{
			{query: "/?mode=strict", status: http.StatusOK, want: map[string]any{"mode": "relaxed", "limit": 50}},
			{query: "/?mode=strict&limit=5", status: http.StatusOK, want: map[string]any{"mode": "strict", "limit": 5}},
		})

		cSometimes := client(t, func(r *web.Request) *web.Response {
			q := querySometimesDateRange{
				Start: jan1,
				End:   validation.Sometimes[date.Date]{Value: jan31, Present: true},
			}
			if err := r.QueryInto(&q); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"start":   q.Start.String(),
				"end":     q.End.Value.String(),
				"present": q.End.Present,
			})
		}).WithHeader("Accept", "application/json")

		assertRequests(t, cSometimes, []requestCase{
			{query: "/?start=2099-01-01", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-01", "end": "2026-01-31", "present": true,
			}},
			{query: "/?start=2026-01-10", status: http.StatusOK, want: map[string]any{
				"start": "2026-01-10", "end": "2026-01-31", "present": true,
			}},
		})
	})

	t.Run("enforces each rules on omitted default slices and maps", func(t *testing.T) {
		c := client(t, func(r *web.Request) *web.Response {
			ptrTags := []string{"ptr_a"}
			ptrMeta := map[string]string{"pk": "pm_a"}
			f := queryDefaultSliceMapForm{
				Tags:   []string{"alpha", "beta"},
				PtrTag: &ptrTags,
				OptTag: validation.Sometimes[[]string]{Value: []string{"opt_a"}, Present: true},
				Meta:   map[string]string{"k1": "m_alpha"},
				PtrMap: &ptrMeta,
				OptMap: validation.Sometimes[map[string]string]{Value: map[string]string{"ok": "om_a"}, Present: true},
				Scores: []int{10, 30},
				Limits: map[string]int{"max": 40},
				Matrix: [][]int{{5, 25}, {50}},
				Groups: map[string][]string{"eng": {"go", "rust"}},
				Ban:    "none",
				Cap:    100,
				Mode:   "open",
				Page:   1,
			}
			if err := r.QueryInto(&f); err != nil {
				return web.Fail(err)
			}
			return web.JSON(map[string]any{
				"tags": f.Tags,
				"meta": f.Meta,
				"ban":  f.Ban,
				"cap":  f.Cap,
				"mode": f.Mode,
				"page": f.Page,
			})
		}).WithHeader("Accept", "application/json")

		// Omitted slices/maps with Each(Required, ...) succeed on GET / with defaults intact.
		c.Get("/").AssertOK().AssertJSON(map[string]any{
			"tags": []string{"alpha", "beta"},
			"meta": map[string]string{"k1": "m_alpha"},
			"ban":  "none",
			"cap":  100,
			"mode": "open",
			"page": 1,
		})

		// Submitting ban matching an omitted default element in slice, *slice, Sometimes[slice],
		// map, *map, Sometimes[map], or nested map[string][]string drops ONLY ban and keeps page.
		for _, banned := range []string{"alpha", "ptr_a", "opt_a", "m_alpha", "pm_a", "om_a", "rust"} {
			c.Get("/?ban=" + banned + "&page=3").AssertOK().AssertJSON(map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  100,
				"mode": "open",
				"page": 3,
			})
		}

		// Non-conflicting ban is accepted.
		c.Get("/?ban=gamma&page=2").AssertOK().AssertJSON(map[string]any{
			"tags": []string{"alpha", "beta"},
			"meta": map[string]string{"k1": "m_alpha"},
			"ban":  "gamma",
			"cap":  100,
			"mode": "open",
			"page": 2,
		})

		// Each(LTE(&f.Cap)) on omitted []int, map[string]int, and [][]int drops conflicting cap.
		for _, lowCap := range []string{"20", "35", "45"} {
			c.Get("/?cap=" + lowCap + "&page=4").AssertOK().AssertJSON(map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  100,
				"mode": "open",
				"page": 4,
			})
		}
		assertRequests(t, c, []requestCase{
			{query: "/?cap=60&page=4", status: http.StatusOK, want: map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  60,
				"mode": "open",
				"page": 4,
			}},
			// rule.When(..., rule.Each(rule.In(...))) on omitted default slice and map drops mode.
			{query: "/?mode=strict", status: http.StatusOK, want: map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  100,
				"mode": "open",
				"page": 1,
			}},
			{query: "/?mode=strict_map", status: http.StatusOK, want: map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  100,
				"mode": "open",
				"page": 1,
			}},
			// Explicitly submitting a blank slice element fails Each(Required) and restores defaults.
			{query: "/?tags[]=", status: http.StatusOK, want: map[string]any{
				"tags": []string{"alpha", "beta"},
				"meta": map[string]string{"k1": "m_alpha"},
				"ban":  "none",
				"cap":  100,
				"mode": "open",
				"page": 1,
			}},
		})

		// Strict rule.Required on the slice/map itself still rejects omitted defaults with 400.
		cStrict := queryClient(t, func() queryStrictSliceMapForm {
			return queryStrictSliceMapForm{
				Tags: []string{"alpha"},
				Meta: map[string]string{"k": "v"},
			}
		})

		cStrict.Get("/").
			AssertStatus(http.StatusBadRequest).
			AssertJSONPath("errors.tags", []string{"The tags field is required."}).
			AssertJSONPath("errors.meta", []string{"The meta field is required."})
	})

	t.Run("catches blank sibling without convert empty strings", func(t *testing.T) {
		// Without ConvertEmptyStrings, ?secondary= sends secondary:"" in data.
		// Omitted Primary default must compare against it, fail Same, and drop secondary.
		cSame := queryClient(t, func() queryBlankSiblingSame {
			return queryBlankSiblingSame{Primary: "alpha", Secondary: "alpha", Page: 1}
		})

		cSame.Get("/?secondary=&page=3").AssertOK().AssertJSON(map[string]any{
			"primary":   "alpha",
			"secondary": "alpha",
			"page":      3,
		})

		// Truly absent sibling (omitted from query and zero default) still skips the check.
		cSameZero := queryClient(t, func() queryBlankSiblingSame {
			return queryBlankSiblingSame{Primary: "alpha", Page: 1}
		})

		cSameZero.Get("/").AssertOK().AssertJSON(map[string]any{
			"primary":   "alpha",
			"secondary": "",
			"page":      1,
		})

		// Same for BeforeOrEqual when ?end= is blank without ConvertEmptyStrings.
		cDate := queryClient(t, func() queryBlankSiblingDates {
			return queryBlankSiblingDates{Start: "2026-01-01", End: "2026-01-31", Page: 1}
		})

		cDate.Get("/?end=&page=2").AssertOK().AssertJSON(map[string]any{
			"start": "2026-01-01",
			"end":   "2026-01-31",
			"page":  2,
		})
	})

	t.Run("keeps valid required sibling when optional sibling fails", func(t *testing.T) {
		cStrict := queryClient(t, func() boundedPaginatedStrictQuery {
			return boundedPaginatedStrictQuery{Limit: 10}
		})

		// Optional limit fails binding (abc), Min (0), or Max (999999); restoring
		// Limit:10 first allows valid required offset=5 to pass.
		assertRequests(t, cStrict, []requestCase{
			{query: "/?limit=abc&offset=5", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 5}},
			{query: "/?limit=0&offset=5", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 5}},
			{query: "/?limit=999999&offset=5", status: http.StatusOK, want: map[string]any{"limit": 10, "offset": 5}},
			// Offset exceeding the restored Limit:10 still fails 400 with the accurate limit message.
			{query: "/?limit=abc&offset=50", status: http.StatusBadRequest, path: "errors", want: map[string][]string{
				"offset": {"The offset field must be less than or equal to 10."},
			}},
			{query: "/?limit=0&offset=50", status: http.StatusBadRequest, path: "errors", want: map[string][]string{
				"offset": {"The offset field must be less than or equal to 10."},
			}},
		})

		// Conditional rule.When on required sibling also re-evaluates after dropping optional mode.
		cMode := queryClient(t, func() modeConditionalRequiredQuery {
			return modeConditionalRequiredQuery{Mode: "relaxed"}
		})
		cMode.Get("/?mode=bogus&token=abc").AssertOK().AssertJSON(map[string]any{"mode": "relaxed", "token": "abc"})
	})
}
