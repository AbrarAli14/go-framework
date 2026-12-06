package model_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
)

type customKeyModel struct {
	ID   int64  `db:"item_id"`
	Code string `db:"code"`
}

func (customKeyModel) TableName() string { return "modeltest_custom_keys" }

type nestedSlugEntry struct {
	Slug string `json:"slug"`
}

func (e *nestedSlugEntry) Rules() validation.Rules {
	return validation.For(e, rule.Field(&e.Slug, model.Unique[Post]()))
}

func validateTarget(ctx context.Context, target any, rules validation.Rules) (validation.Errors, error) {
	return validation.Validator{Rules: rules}.Validate(ctx, validation.Input{Target: target})
}

func TestModelUniqueAndExistsRules(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		hello := find(t, conn, "hello")
		popular := find(t, conn, "popular")
		draft := find(t, conn, "draft")

		t.Run("default columns infer field name for Unique and ID for Exists", func(t *testing.T) {
			type form struct {
				Slug   string `json:"slug"`
				PostID int64  `json:"post_id"`
			}
			f := &form{}
			rules := validation.For(f,
				rule.Field(&f.Slug, rule.Required, model.Unique[Post]()),
				rule.Field(&f.PostID, rule.Required, model.Exists[Post]()),
			)

			f.Slug, f.PostID = "hello", 9999
			errs, err := validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if got := errs.Messages("slug"); len(got) != 1 || got[0] != "The slug has already been taken." {
				t.Fatalf("slug errors = %v", got)
			}
			if got := errs.Messages("post_id"); len(got) != 1 || got[0] != "The selected post id is invalid." {
				t.Fatalf("post_id errors = %v", got)
			}

			f.Slug, f.PostID = "brand-new", hello.ID
			errs, err = validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
		})

		t.Run("explicit column names and custom messages", func(t *testing.T) {
			type form struct {
				URLSlug    string `json:"url_slug"`
				ParentSlug string `json:"parent_slug"`
			}
			f := &form{URLSlug: "hello", ParentSlug: "missing"}
			rules := validation.For(f,
				rule.Field(&f.URLSlug, model.Unique[Post]("slug").Message("That slug is taken.")),
				rule.Field(&f.ParentSlug, model.Exists[Post]("slug").Message("Pick an existing post.")),
			)

			errs, err := validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if got := errs.Messages("url_slug"); len(got) != 1 || got[0] != "That slug is taken." {
				t.Fatalf("url_slug errors = %v", got)
			}
			if got := errs.Messages("parent_slug"); len(got) != 1 || got[0] != "Pick an existing post." {
				t.Fatalf("parent_slug errors = %v", got)
			}

			f.URLSlug, f.ParentSlug = "fresh", "popular"
			errs, err = validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
		})

		t.Run("nested struct field infers leaf column name", func(t *testing.T) {
			type batch struct {
				Items []nestedSlugEntry `json:"items"`
			}
			b := &batch{Items: []nestedSlugEntry{{Slug: "hello"}, {Slug: "fresh"}}}
			errs, err := validation.Validator{Rules: validation.For(b)}.Validate(ctx, validation.Input{
				Target: b,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := errs.Messages("items.0.slug"); len(got) != 1 || got[0] != "The items.0.slug has already been taken." {
				t.Fatalf("items.0.slug errors = %v", got)
			}
			if got := errs.Messages("items.1.slug"); len(got) != 0 {
				t.Fatalf("items.1.slug errors = %v", got)
			}
		})

		t.Run("Ignore accepts model value, model pointer, raw ID, and nil", func(t *testing.T) {
			type form struct {
				Slug string `json:"slug"`
			}
			check := func(name string, target any, slug string, wantPass bool) {
				t.Helper()
				f := &form{Slug: slug}
				rules := validation.For(f, rule.Field(&f.Slug, model.Unique[Post]().Ignore(target)))
				errs, err := validateTarget(ctx, f, rules)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if wantPass && len(errs) != 0 {
					t.Fatalf("%s: expected pass, got %v", name, errs)
				}
				if !wantPass && len(errs) == 0 {
					t.Fatalf("%s: expected failure, got pass", name)
				}
			}

			check("value same row", hello, "hello", true)
			check("value other row", hello, "popular", false)
			check("pointer same row", &hello, "hello", true)
			check("pointer other row", &hello, "popular", false)
			check("raw ID same row", hello.ID, "hello", true)
			check("raw ID other row", hello.ID, "popular", false)
			check("untyped nil", nil, "hello", false)
			check("typed nil pointer", (*Post)(nil), "hello", false)
			check("typed nil ID pointer", (*int64)(nil), "hello", false)
		})

		t.Run("typed nil pointers in Ignore and Where match NULL instead of bypassing", func(t *testing.T) {
			type form struct {
				Slug   string `json:"slug"`
				PostID int64  `json:"post_id"`
			}
			var nilID *int64
			var nilTime *time.Time

			// rule.Unique.Ignore(typedNil) must not generate "id <> NULL" (which would bypass uniqueness).
			f := &form{Slug: "hello"}
			errs, err := validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.Slug, rule.Unique("modeltest_posts", "slug").Ignore(nilID)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("slug")) != 1 {
				t.Fatalf("rule.Unique.Ignore((*int64)(nil)) bypassed uniqueness: %v", errs)
			}

			// rule.Unique.Where and model.Unique.Where with typed nil match NULL rows (draft has published_at IS NULL).
			f.Slug = "draft"
			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.Slug, rule.Unique("modeltest_posts", "slug").Where("published_at", nilTime)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("slug")) != 1 {
				t.Fatalf("rule.Unique.Where(typedNil) bypassed uniqueness: %v", errs)
			}

			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.Slug, model.Unique[Post]().Where("published_at", nilTime)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("slug")) != 1 {
				t.Fatalf("model.Unique.Where(typedNil) bypassed uniqueness: %v", errs)
			}

			// rule.Exists.Where and model.Exists.Where with typed nil match NULL rows (draft passes, popular fails).
			f.PostID = draft.ID
			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.PostID, rule.Exists("modeltest_posts", "id").Where("published_at", nilTime)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("rule.Exists.Where(typedNil) failed for NULL row: %v", errs)
			}
			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.PostID, model.Exists[Post]().Where("published_at", nilTime)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("model.Exists.Where(typedNil) failed for NULL row: %v", errs)
			}
			f.PostID = popular.ID
			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.PostID, model.Exists[Post]().Where("published_at", nilTime)),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("post_id")) != 1 {
				t.Fatalf("model.Exists.Where(typedNil) should fail for non-NULL row: %v", errs)
			}
		})

		t.Run("Where and WhereGroup scope queries with model.Builder", func(t *testing.T) {
			type form struct {
				Slug   string `json:"slug"`
				PostID int64  `json:"post_id"`
			}
			baseUnique := model.Unique[Post]()
			baseExists := model.Exists[Post]()

			// Where("published_at", nil) restricts to drafts; WhereGroup wraps OR in parentheses.
			f := &form{Slug: "hello", PostID: draft.ID}
			rules := validation.For(f,
				rule.Field(&f.Slug, baseUnique.WhereGroup(func(q *model.Builder[Post]) *model.Builder[Post] {
					return q.WhereEq("votes", 99).OrWhereEq("votes", 500)
				})),
				rule.Field(&f.PostID, baseExists.Where("published_at", nil)),
			)

			// "hello" has 12 votes (outside WhereGroup) so it passes Unique; draft.ID has NULL published_at so it passes Exists.
			errs, err := validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}

			// "popular" has 99 votes (inside WhereGroup) so it fails; popular.ID is published so it fails Where("published_at", nil).
			f.Slug, f.PostID = "popular", popular.ID
			errs, err = validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("slug")) != 1 || len(errs.Messages("post_id")) != 1 {
				t.Fatalf("expected both fields to fail, got %v", errs)
			}

			// Base rules were not mutated by chained calls.
			f.Slug, f.PostID = "hello", popular.ID
			errs, err = validateTarget(ctx, f, validation.For(f,
				rule.Field(&f.Slug, baseUnique),
				rule.Field(&f.PostID, baseExists),
			))
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("slug")) != 1 || len(errs.Messages("post_id")) != 0 {
				t.Fatalf("base rules appear mutated: %v", errs)
			}
		})

		t.Run("custom ID column works for Exists default and Unique Ignore", func(t *testing.T) {
			for _, statement := range []string{
				"drop table if exists modeltest_custom_keys",
				"create table modeltest_custom_keys (item_id integer primary key, code varchar(50) not null)",
				"insert into modeltest_custom_keys (item_id, code) values (7, 'ALPHA')",
				"insert into modeltest_custom_keys (item_id, code) values (8, 'BETA')",
			} {
				if _, err := conn.Exec(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}

			alpha := customKeyModel{ID: 7, Code: "ALPHA"}
			type form struct {
				Code   string `json:"code"`
				ItemID int64  `json:"item_id"`
			}
			f := &form{Code: "ALPHA", ItemID: 7}
			rules := validation.For(f,
				rule.Field(&f.Code, model.Unique[customKeyModel]().Ignore(&alpha)),
				rule.Field(&f.ItemID, model.Exists[customKeyModel]()),
			)

			errs, err := validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}

			f.Code, f.ItemID = "BETA", 99
			errs, err = validateTarget(ctx, f, rules)
			if err != nil {
				t.Fatal(err)
			}
			if len(errs.Messages("code")) != 1 || len(errs.Messages("item_id")) != 1 {
				t.Fatalf("expected both fields to fail, got %v", errs)
			}
		})

		t.Run("non-scalar value fails validation without querying", func(t *testing.T) {
			err := model.Unique[Post]("slug").Validate(ctx, validation.Field{Path: "slug", Value: []any{"a"}, Present: true})
			if f, ok := err.(*validation.Failure); !ok || f.Rule != "unique" {
				t.Fatalf("Unique on slice: got %v, want unique failure", err)
			}
			err = model.Exists[Post]().Validate(ctx, validation.Field{Path: "post_id", Value: map[string]any{"id": 1}, Present: true})
			if f, ok := err.(*validation.Failure); !ok || f.Rule != "exists" {
				t.Fatalf("Exists on object: got %v, want exists failure", err)
			}
		})
	})
}

func TestModelRulePanics(t *testing.T) {
	assertPanicsWith := func(t *testing.T, want string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("expected panic containing %q, did not panic", want)
			}
			if got := fmt.Sprint(r); !strings.Contains(got, want) {
				t.Fatalf("panic = %q, want substring %q", got, want)
			}
		}()
		fn()
	}

	t.Run("unknown explicit column", func(t *testing.T) {
		assertPanicsWith(t, `has no column "bogus"`, func() {
			model.Unique[Post]("bogus")
		})
		assertPanicsWith(t, `has no column "bogus"`, func() {
			model.Exists[Post]("bogus")
		})
	})

	t.Run("too many column arguments", func(t *testing.T) {
		assertPanicsWith(t, "at most one column name", func() {
			model.Unique[Post]("slug", "title")
		})
		assertPanicsWith(t, "at most one column name", func() {
			model.Exists[Post]("id", "slug")
		})
	})

	t.Run("unknown column in Where", func(t *testing.T) {
		assertPanicsWith(t, `has no column "bogus"`, func() {
			model.Unique[Post]().Where("bogus", 1)
		})
		assertPanicsWith(t, `has no column "bogus"`, func() {
			model.Exists[Post]().Where("bogus", nil)
		})
	})

	t.Run("wrong struct type in Ignore", func(t *testing.T) {
		other := customKeyModel{ID: 1}
		assertPanicsWith(t, "takes a Post, *Post, or an ID", func() {
			model.Unique[Post]().Ignore(&other)
		})
		assertPanicsWith(t, "takes a Post, *Post, or an ID", func() {
			model.Unique[Post]().Ignore(other)
		})
		assertPanicsWith(t, "takes a Post, *Post, or an ID", func() {
			model.Unique[Post]().Ignore((*customKeyModel)(nil))
		})
	})

	t.Run("inferred column not on model", func(t *testing.T) {
		assertPanicsWith(t, `inferred column "new_slug" from field "new_slug"`, func() {
			_ = model.Unique[Post]().Validate(t.Context(), validation.Field{Path: "new_slug", Value: "x", Present: true})
		})
	})

	t.Run("non-model struct", func(t *testing.T) {
		type noID struct{ Name string }
		assertPanicsWith(t, "has no ID column", func() {
			model.Unique[noID]()
		})
		assertPanicsWith(t, "has no ID column", func() {
			model.Exists[noID]()
		})
	})

	t.Run("join-row wrapper", func(t *testing.T) {
		type joinPost struct {
			Post
			Join struct {
				Pinned bool
			} `model:"join"`
		}
		assertPanicsWith(t, "not a join-row wrapper", func() {
			model.Unique[joinPost]()
		})
		assertPanicsWith(t, "not a join-row wrapper", func() {
			model.Exists[joinPost]()
		})
	})
}

func TestModelUniqueAndExistsRejectHighBitUint64WithoutDBError(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		type form struct {
			ExistsID uint64 `json:"exists_id"`
			UniqueID uint64 `json:"unique_id"`
		}
		f := &form{ExistsID: math.MaxUint64, UniqueID: math.MaxUint64}
		rules := validation.For(f,
			rule.Field(&f.ExistsID, model.Exists[Post]()),
			rule.Field(&f.UniqueID, model.Unique[Post]("id")),
		)
		errs, err := validation.Validator{Rules: rules}.Validate(ctx, validation.Input{
			Data:   map[string]any{"exists_id": uint64(math.MaxUint64), "unique_id": uint64(math.MaxUint64)},
			Target: f,
		})
		if err != nil {
			t.Fatalf("expected validation failure instead of DB error, got: %v", err)
		}
		if len(errs.Messages("exists_id")) == 0 || len(errs.Messages("unique_id")) == 0 {
			t.Fatalf("expected both exists_id and unique_id to fail validation, got %v", errs)
		}
	})
}

func TestDirectStructUniqueAndExistsValidateBoundValues(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		hello := find(t, conn, "hello")

		type form struct {
			RuleUniqueID  int64  `json:"rule_unique_id"`
			RuleExistsID  int64  `json:"rule_exists_id"`
			ModelUniqueID int64  `json:"model_unique_id"`
			ModelExistsID int64  `json:"model_exists_id"`
			Slug          string `json:"slug"`
		}
		f := &form{
			RuleUniqueID:  hello.ID,
			RuleExistsID:  hello.ID,
			ModelUniqueID: 999999,
			ModelExistsID: hello.ID,
			Slug:          "brand-new-slug",
		}
		rules := validation.For(f,
			rule.Field(&f.RuleUniqueID, rule.Unique("modeltest_posts", "id")),
			rule.Field(&f.RuleExistsID, rule.Exists("modeltest_posts", "id")),
			rule.Field(&f.ModelUniqueID, model.Unique[Post]("id")),
			rule.Field(&f.ModelExistsID, model.Exists[Post]()),
			rule.Field(&f.Slug, rule.Unique("modeltest_posts", "slug")),
		)

		errs, err := validation.Validator{Rules: rules}.Validate(ctx, validation.Input{
			Target: f,
		})
		if err != nil {
			t.Fatalf("unexpected error on bound values: %v", err)
		}
		if len(errs.Messages("rule_unique_id")) != 1 {
			t.Errorf("expected existing rule_unique_id=%d to fail Unique, got %v", hello.ID, errs)
		}
		for _, field := range []string{"rule_exists_id", "model_unique_id", "model_exists_id", "slug"} {
			if len(errs.Messages(field)) != 0 {
				t.Errorf("expected %s to pass, got %v", field, errs.Messages(field))
			}
		}
	})
}

func TestUniqueIgnoreCaseAcrossDialects(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		hello := find(t, conn, "hello")

		type form struct {
			ModelSlug   string `json:"model_slug"`
			RuleSlug    string `json:"rule_slug"`
			IgnoredSlug string `json:"ignored_slug"`
			FreshSlug   string `json:"fresh_slug"`
		}
		f := &form{
			ModelSlug:   "HELLO",
			RuleSlug:    "Hello",
			IgnoredSlug: "HELLO",
			FreshSlug:   "Different-Slug",
		}
		rules := validation.For(f,
			rule.Field(&f.ModelSlug, model.Unique[Post]("slug").IgnoreCase()),
			rule.Field(&f.RuleSlug, rule.Unique("modeltest_posts", "slug").IgnoreCase()),
			rule.Field(&f.IgnoredSlug, model.Unique[Post]("slug").IgnoreCase().Ignore(hello)),
			rule.Field(&f.FreshSlug, model.Unique[Post]("slug").IgnoreCase()),
		)

		errs, err := validation.Validator{Rules: rules}.Validate(ctx, validation.Input{Target: f})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(errs.Messages("model_slug")) != 1 {
			t.Errorf("expected model_slug to fail case-insensitive unique, got %v", errs)
		}
		if len(errs.Messages("rule_slug")) != 1 {
			t.Errorf("expected rule_slug to fail case-insensitive unique, got %v", errs)
		}
		if len(errs.Messages("ignored_slug")) != 0 {
			t.Errorf("expected ignored_slug to pass when ignoring own row, got %v", errs)
		}
		if len(errs.Messages("fresh_slug")) != 0 {
			t.Errorf("expected fresh_slug to pass, got %v", errs)
		}
	})
}
