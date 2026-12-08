package middleware_test

import (
	"fmt"
	"math"
	"net/url"
	"testing"

	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestJSONBodiesOfAnyShapeAreTrimmedAndConverted(t *testing.T) {
	type item struct {
		SKU  string  `json:"sku"`
		Note *string `json:"note"`
		ID   uint64  `json:"id"`
	}
	show := func(items ...item) string {
		var text string
		for _, it := range items {
			note := "nil"
			if it.Note != nil {
				note = fmt.Sprintf("%q", *it.Note)
			}
			text += fmt.Sprintf("%q %s %d;", it.SKU, note, it.ID)
		}
		return text
	}
	client := serve(t, settings(), func(route *routing.Router) {
		route.Post("/items", func(r *web.Request) *web.Response {
			items, err := r.JSON[[]item]()
			if err != nil {
				return web.Fail(err)
			}
			return web.Text(show(items...))
		})
		route.Post("/item", func(r *web.Request) *web.Response {
			it, err := r.JSON[item]()
			if err != nil {
				return web.Fail(err)
			}
			return web.Text(show(it))
		})
		route.Post("/note", func(r *web.Request) *web.Response {
			note, err := r.JSON[*string]()
			if err != nil {
				return web.Fail(err)
			}
			return web.Text(show(item{Note: note}))
		})
	}, middleware.TrimStrings{Except: []string{"0.sku", "*.note"}}, middleware.ConvertEmptyStrings{})

	client.PostJSON("/items", []map[string]any{
		{"sku": "  A  ", "note": " x ", "id": uint64(18446744073709551615)},
		{"sku": "  B  ", "note": ""},
	}).AssertSee(`"  A  " " x " 18446744073709551615;"B" nil 0;`)
	client.PostJSON("/item", map[string]any{"sku": "  C  ", "note": ""}).AssertSee(`"C" nil 0;`)
	client.PostJSON("/note", "  hi  ").AssertSee(`"" "hi" 0;`)
	client.PostJSON("/note", "   ").AssertSee(`"" nil 0;`)
}

func TestJSONTransformRecursesIntoReturnedCollectionsAndReportsMarshalErrors(t *testing.T) {
	expand := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		r.Transform(func(key string, value any) any {
			if key == "0.meta" {
				return map[string]any{"tag": "  hi  ", "empty": "   "}
			}
			if key == "bad" {
				return math.NaN()
			}

			return value
		})

		return next(r)
	})

	type item struct {
		Meta struct {
			Tag   string  `json:"tag"`
			Empty *string `json:"empty"`
		} `json:"meta"`
	}

	client := serve(t, settings(), func(route *routing.Router) {
		route.Post("/items", func(r *web.Request) *web.Response {
			items, err := r.JSON[[]item]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(items)
		})
		route.Post("/bad", func(r *web.Request) *web.Response {
			_, err := r.JSON[map[string]any]()
			if err != nil {
				return web.Fail(err)
			}
			return web.Text("ok")
		})
	}, expand, middleware.TrimStrings{}, middleware.ConvertEmptyStrings{})

	client.PostJSON("/items", []map[string]any{{"meta": "raw"}}).AssertJSON([]any{
		map[string]any{"meta": map[string]any{"tag": "hi", "empty": nil}},
	})
	client.PostJSON("/bad", map[string]any{"bad": "x"}).AssertInternalServerError()
}

func TestStringsAreTrimmedExceptPasswords(t *testing.T) {
	type queryParams struct {
		Page string `json:"page"`
	}
	type userBody struct {
		Name     string   `json:"name"`
		Password string   `json:"password"`
		Tags     []string `json:"tags"`
		Age      int      `json:"age"`
		Profile  struct {
			Bio  string `json:"bio"`
			City string `json:"city"`
		} `json:"profile"`
	}
	client := serve(t, settings(), func(route *routing.Router) {
		route.Post("/users", func(r *web.Request) *web.Response {
			q, err := r.Query[queryParams]()
			if err != nil {
				return web.Fail(err)
			}
			b, err := r.Bind[userBody]()
			if err != nil {
				return web.Fail(err)
			}

			return web.JSON(map[string]any{
				"page":     q.Page,
				"name":     b.Name,
				"password": b.Password,
				"tags":     b.Tags,
				"age":      b.Age,
				"profile":  b.Profile,
			})
		})
	}, middleware.TrimStrings{Except: []string{"profile.bio"}})

	client.Post("/users?page=+2+", url.Values{"name": {"  Taylor\t"}, "password": {" secret "}}).AssertJSON(map[string]any{
		"page":     "2",
		"name":     "Taylor",
		"password": " secret ",
	})

	client.PostJSON("/users", map[string]any{
		"tags":    []string{" go ", "php"},
		"age":     30,
		"profile": map[string]string{"bio": " hi ", "city": " Little Rock "},
	}).AssertJSON(map[string]any{
		"tags":    []any{"go", "php"},
		"age":     30.0,
		"profile": map[string]any{"bio": " hi ", "city": "Little Rock"},
	})
}

func TestEmptyStringsBecomeNil(t *testing.T) {
	type userBody struct {
		Name     string  `json:"name"`
		Bio      *string `json:"bio"`
		Nickname *string `json:"nickname"`
	}
	client := serve(t, settings(), func(route *routing.Router) {
		route.Post("/users", func(r *web.Request) *web.Response {
			b, err := r.Bind[userBody]()
			if err != nil {
				return web.Fail(err)
			}

			return web.JSON(b)
		})
	}, middleware.TrimStrings{}, middleware.ConvertEmptyStrings{Except: []string{"nickname"}})

	client.Post("/users", url.Values{"name": {"Taylor"}, "bio": {"   "}, "nickname": {""}}).AssertJSON(map[string]any{
		"name":     "Taylor",
		"bio":      nil,
		"nickname": "",
	})
}

func TestTrimStringsLeavesNestedPasswordsUntrimmed(t *testing.T) {
	type creds struct {
		Name                 string `json:"name"`
		Password             string `json:"password"`
		PasswordConfirmation string `json:"password_confirmation"`
		CurrentPassword      string `json:"current_password"`
		PasswordHint         string `json:"password_hint"`
	}
	type payload struct {
		User  creds   `json:"user"`
		Users []creds `json:"users"`
	}

	client := serve(t, settings(), func(route *routing.Router) {
		route.Post("/nested", func(r *web.Request) *web.Response {
			b, err := r.Bind[payload]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(b)
		})
	}, middleware.TrimStrings{})

	want := map[string]any{
		"user": map[string]any{
			"name":                  "Taylor",
			"password":              "  secret  ",
			"password_confirmation": "  secret  ",
			"current_password":      "  old  ",
			"password_hint":         "hint",
		},
		"users": []any{
			map[string]any{
				"name":                  "Alice",
				"password":              "  alice-pw  ",
				"password_confirmation": "",
				"current_password":      "",
				"password_hint":         "",
			},
		},
	}

	// URL-encoded form with bracketed nested passwords.
	client.Post("/nested", url.Values{
		"user[name]":                  {"  Taylor  "},
		"user[password]":              {"  secret  "},
		"user[password_confirmation]": {"  secret  "},
		"user[current_password]":      {"  old  "},
		"user[password_hint]":         {"  hint  "},
		"users[0][name]":              {"  Alice  "},
		"users[0][password]":          {"  alice-pw  "},
	}).AssertJSON(want)

	// JSON payload with nested passwords.
	client.PostJSON("/nested", map[string]any{
		"user": map[string]any{
			"name":                  "  Taylor  ",
			"password":              "  secret  ",
			"password_confirmation": "  secret  ",
			"current_password":      "  old  ",
			"password_hint":         "  hint  ",
		},
		"users": []any{
			map[string]any{
				"name":     "  Alice  ",
				"password": "  alice-pw  ",
			},
		},
	}).AssertJSON(want)
}
