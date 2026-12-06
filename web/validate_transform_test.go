package web_test

import (
	"context"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.laravel.com/middleware"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type customEmail string

type nestedContact struct {
	Email string `json:"email" transform:"lowercase"`
}

func (f *nestedContact) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Lowercase),
	)
}

type EmbeddedTransform struct {
	Region string `json:"region" transform:"uppercase"`
}

type transformShapes struct {
	EmbeddedTransform
	Email        string                        `json:"email" transform:"lowercase"`
	Country      string                        `json:"country" transform:"uppercase"`
	Nickname     *string                       `json:"nickname" transform:"lowercase"`
	Code         validation.Sometimes[string]  `json:"code" transform:"uppercase"`
	OptionalCode validation.Sometimes[*string] `json:"optional_code" transform:"lowercase"`
	Invites      []string                      `json:"invites" transform:"lowercase"`
	Pair         [2]string                     `json:"pair" transform:"uppercase"`
	Aliases      map[string]string             `json:"aliases" transform:"lowercase"`
	TypedEmail   customEmail                   `json:"typed_email" transform:"lowercase"`
	Contact      nestedContact                 `json:"contact"`
}

func (f *transformShapes) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Lowercase),
		rule.Field(&f.Country, rule.Required, rule.Size(2), rule.Uppercase, rule.In("US", "CA")),
		rule.Field(&f.Invites, rule.Each(rule.Email, rule.Distinct)),
		rule.Field(&f.TypedEmail, rule.Required, rule.Email),
	)
}

func TestTransformTagAppliesToStringsWrappersCollectionsEmbeddedAndNestedStructs(t *testing.T) {
	c := client(t, web.Handler(func(r *web.Request) *web.Response {
		form, err := r.Validate[transformShapes]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{
			"region":        form.Region,
			"email":         form.Email,
			"country":       form.Country,
			"nickname":      form.Nickname,
			"code":          form.Code.Value,
			"optional_code": form.OptionalCode.Value,
			"invites":       form.Invites,
			"pair":          form.Pair,
			"aliases":       form.Aliases,
			"typed_email":   form.TypedEmail,
			"contact":       form.Contact,
		})
	}).Through(middleware.TrimStrings{}, middleware.ConvertEmptyStrings{})).WithHeader("Accept", "application/json")

	c.PostJSON("/", map[string]any{
		"region":        "us-east",
		"email":         "  Taylor@Example.COM  ",
		"country":       "us",
		"nickname":      "ÜBER",
		"code":          "ab-1",
		"optional_code": "XyZ",
		"invites":       []string{"Alice@Example.com", "BOB@EXAMPLE.COM"},
		"pair":          []string{"aa", "über"},
		"aliases":       map[string]string{"Primary": "Admin@Example.com"},
		"typed_email":   "NewType@Example.com",
		"contact":       map[string]any{"email": "Nested@Example.com"},
	}).AssertOK().AssertJSON(map[string]any{
		"region":        "US-EAST",
		"email":         "taylor@example.com",
		"country":       "US",
		"nickname":      "über",
		"code":          "AB-1",
		"optional_code": "xyz",
		"invites":       []string{"alice@example.com", "bob@example.com"},
		"pair":          []string{"AA", "ÜBER"},
		"aliases":       map[string]string{"Primary": "admin@example.com"},
		"typed_email":   "newtype@example.com",
		"contact":       map[string]any{"email": "nested@example.com"},
	})

	// Distinct detects duplicates created by lowercasing.
	c.PostJSON("/", map[string]any{
		"email":       "taylor@example.com",
		"country":     "us",
		"invites":     []string{"Alice@Example.com", "alice@example.com"},
		"pair":        []string{"a", "b"},
		"typed_email": "a@example.com",
		"contact":     map[string]any{"email": "b@example.com"},
	}).AssertStatus(http.StatusUnprocessableEntity).AssertInvalid("invites.0", "invites.1")
}

type dynamicTransformForm struct {
	Email       string `json:"email" transform:"lowercase"`
	BackupEmail string `json:"backup_email" transform:"lowercase"`
	Role        string `json:"role" transform:"lowercase"`
	Badge       string `json:"badge"`
	Note        string `json:"note"`
}

func (f *dynamicTransformForm) Rules(r *web.Request) (validation.Rules, error) {
	exactDomain := rule.Func(func(_ context.Context, field validation.Field) error {
		if !strings.HasSuffix(field.String(), "@example.com") {
			return field.Fail("The :attribute domain is not allowed.")
		}
		return nil
	})
	noteRules := []validation.Rule{rule.Required}
	if f.Role == "admin" {
		noteRules = append(noteRules, rule.Min(5))
	}

	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Confirmed, exactDomain),
		rule.Field(&f.BackupEmail, rule.Email, rule.Different(&f.Email)),
		rule.Field(&f.Role, rule.Required),
		rule.Field(&f.Badge, rule.When(f.Role == "admin", rule.Required)),
		rule.Field(&f.Note, noteRules...),
	), nil
}

func TestTransformRunsBeforeConfirmedCustomDynamicAndCrossFieldRules(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[dynamicTransformForm]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(form)
	}).WithHeader("Accept", "application/json")

	// Confirmation matches across casing differences, and custom rule sees lowercased value.
	c.PostJSON("/", map[string]any{
		"email":              "Taylor@EXAMPLE.COM",
		"email_confirmation": "taylor@Example.com",
		"backup_email":       "Backup@Example.com",
		"role":               "ADMIN",
		"badge":              "A-1",
		"note":               "hello world",
	}).AssertOK().AssertJSON(map[string]any{
		"email":        "taylor@example.com",
		"backup_email": "backup@example.com",
		"role":         "admin",
		"badge":        "A-1",
		"note":         "hello world",
	})

	// Dynamic Rules(r), When, Different, and Confirmed all observe lowercased values.
	c.PostJSON("/", map[string]any{
		"email":              "Taylor@EXAMPLE.COM",
		"email_confirmation": "other@example.com",
		"backup_email":       "taylor@example.com",
		"role":               "ADMIN",
		"note":               "hi",
	}).AssertStatus(http.StatusUnprocessableEntity).AssertInvalid("email", "backup_email", "badge", "note")
}

type bindTransformItem struct {
	SKU   string  `json:"sku" transform:"uppercase"`
	Email *string `json:"email" transform:"lowercase"`
}

type queryTransformFilters struct {
	Status  string  `json:"status" transform:"lowercase"`
	Country *string `json:"country" transform:"uppercase"`
}

func (f *queryTransformFilters) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Status, rule.In("all", "active", "archived")),
	)
}

func TestTransformAppliesInBindMiddlewareAndQuery(t *testing.T) {
	captureMiddleware := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		item, err := r.Bind[bindTransformItem]()
		if err != nil {
			return web.Fail(err)
		}

		return next(r).WithHeader("X-Middleware-SKU", item.SKU)
	})

	bindClient := client(t, web.Handler(func(r *web.Request) *web.Response {
		item, err := r.Bind[bindTransformItem]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(item)
	}).Through(captureMiddleware)).WithHeader("Accept", "application/json")

	res := bindClient.PostJSON("/", map[string]any{
		"sku":   "ab-12",
		"email": "Sales@Example.com",
	})
	res.AssertOK().AssertHeader("X-Middleware-SKU", "AB-12").AssertJSON(map[string]any{
		"sku":   "AB-12",
		"email": "sales@example.com",
	})

	qc := queryClient(t, func() queryTransformFilters {
		return queryTransformFilters{Status: "all"}
	})
	qc.Get("/?status=ACTIVE&country=us").AssertOK().AssertJSON(map[string]any{
		"status":  "active",
		"country": "US",
	})
	qc.Get("/?status=INVALID").AssertOK().AssertJSON(map[string]any{
		"status":  "all",
		"country": nil,
	})
}

func TestInvalidTransformTagsAndNonStringFieldTypesPanic(t *testing.T) {
	cases := []struct {
		name string
		call func(r *web.Request)
		want string
	}{
		{
			name: "unknown transform name",
			call: func(r *web.Request) {
				var dst struct {
					Email string `json:"email" transform:"trim"`
				}
				_ = r.BindInto(&dst)
			},
			want: `unknown transform "trim"`,
		},
		{
			name: "int field",
			call: func(r *web.Request) {
				var dst struct {
					Age int `json:"age" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "bool field",
			call: func(r *web.Request) {
				var dst struct {
					Active bool `json:"active" transform:"uppercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "time field",
			call: func(r *web.Request) {
				var dst struct {
					At time.Time `json:"at" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "TextUnmarshaler field",
			call: func(r *web.Request) {
				var dst struct {
					IP netip.Addr `json:"ip" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "upload field",
			call: func(r *web.Request) {
				var dst struct {
					Avatar *web.Upload `json:"avatar" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "slice of int",
			call: func(r *web.Request) {
				var dst struct {
					IDs []int `json:"ids" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "struct field",
			call: func(r *web.Request) {
				var dst struct {
					Contact nestedContact `json:"contact" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
		{
			name: "recursive slice type",
			call: func(r *web.Request) {
				type recursive []recursive
				var dst struct {
					Loop recursive `json:"loop" transform:"lowercase"`
				}
				_ = r.BindInto(&dst)
			},
			want: "only supports string fields",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPanics(t, tc.want, tc.call)
		})
	}
}

type eachConfirmedTransformForm struct {
	Tags map[string]string `json:"tags" transform:"lowercase"`
}

func (f *eachConfirmedTransformForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Tags, rule.Each(rule.Confirmed)),
	)
}

func TestTransformConfirmationScalesLinearlyUnderWildcardAndMismatchedPayloads(t *testing.T) {
	c := validateClient[eachConfirmedTransformForm](t)

	tags := make(map[string]string, 901)
	for i := range 900 {
		tags[strconv.Itoa(i)] = "a"
	}
	tags["*_confirmation"] = strings.Repeat("A", 200_000)

	start := time.Now()
	c.PostJSON("/", map[string]any{"tags": tags}).AssertStatus(http.StatusUnprocessableEntity)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("wildcard confirmation took %v, want linear-time validation", elapsed)
	}

	emailClient := validateClient[dynamicTransformForm](t)

	emailClient.PostJSON("/", map[string]any{
		"email":              "Taylor@Example.COM",
		"email_confirmation": map[string]any{"nested": []any{"Taylor@Example.COM"}},
		"role":               "member",
		"note":               "hello",
	}).AssertStatus(http.StatusUnprocessableEntity).AssertInvalid("email")
}
