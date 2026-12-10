package laravel_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/numeric"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

type signUp struct {
	Name     string      `json:"name"`
	Email    string      `json:"email"`
	Password string      `json:"password"`
	Avatar   *web.Upload `json:"avatar"`
}

func (f *signUp) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required, rule.Max(20)),
		rule.Field(&f.Email, rule.Required, rule.Email),
		rule.Field(&f.Password, rule.Required, rule.Min(8)),
		rule.Field(&f.Avatar, rule.Image),
	)
}

func storeSignUp(r *web.Request) *web.Response {
	form, err := r.Validate[signUp]()
	if err != nil {
		return web.Fail(err)
	}

	return web.Text("welcome " + form.Name)
}

// coupon is a form whose coupon service is down.
type coupon struct {
	Name string `json:"name"`
}

func (f *coupon) Rules() validation.Rules {
	down := rule.Func(func(context.Context, validation.Field) error {
		return errors.New("the coupon service is down")
	})

	return validation.For(f, rule.Field(&f.Name, down))
}

func signUpRoutes() laravel.Routes {
	return laravel.Routes{
		Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/sign-up", storeSignUp)
			route.Get("/flashed-errors", func(r *web.Request) *web.Response {
				return web.JSON(r.Session().ErrorBags())
			})
			route.Post("/login", func(r *web.Request) *web.Response {
				if _, err := r.ValidateIn[signUp]("login"); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
			route.Post("/coupon", func(r *web.Request) *web.Response {
				if _, err := r.Validate[coupon](); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		},
		API: func(route *routing.Router, _ *config.Config) {
			route.Post("/sign-up", storeSignUp)
		},
	}
}

func TestAnInvalidFormGoesBackWithItsErrorsAndInput(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()}).WithoutRedirects().From("/sign-up")

	client.Post("/sign-up", url.Values{"name": {"Taylor"}, "email": {"taylor@"}, "password": {"short"}}).
		AssertRedirect("/sign-up").
		AssertInvalid("email", "password").
		AssertValid("name").
		AssertSessionHas("_old_input.email", "taylor@").
		AssertSessionMissing("_old_input.password")

	client.Get("/flashed-errors").AssertJSON(map[string]any{"default": map[string]any{
		"email":    []string{"The email field must be a valid email address."},
		"password": []string{"The password field must be at least 8 characters."},
	}})
}

func TestAValidFormReachesTheHandlerWithItsInputBound(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()})

	client.Post("/sign-up", url.Values{"name": {"Taylor"}, "email": {"taylor@example.com"}, "password": {"secret-password"}}).
		AssertOK().
		AssertValid().
		AssertSee("welcome Taylor")
}

func TestARequestThatExpectsJSONGetsA422(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()})

	for _, path := range []string{"/sign-up", "/api/sign-up"} {
		client.PostJSON(path, map[string]any{"name": "", "email": "taylor@example.com", "password": 12345678}).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("name", "password").
			AssertJSONPath("message", "The name field is required. (and 1 more error)").
			AssertJSONPath("errors.password", []string{"The password field must be a string."})
	}
}

func TestFileRulesJudgeTheUploadsBytes(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()})
	fields := url.Values{"name": {"Taylor"}, "email": {"taylor@example.com"}, "password": {"secret-password"}}

	client.Upload("/api/sign-up", fields, webtest.File{Field: "avatar", Name: "avatar.png", Content: []byte("not an image")}).
		AssertInvalid("avatar").
		AssertJSONPath("errors.avatar", []string{"The avatar field must be an image."})

	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	client.Upload("/api/sign-up", fields, webtest.File{Field: "avatar", Name: "avatar.txt", Content: gif}).AssertOK()
}

func TestAFormMayPutItsErrorsInANamedBag(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()})

	client.Post("/login", url.Values{}).
		AssertRedirect("/").
		AssertInvalidIn("login", "name", "email", "password").
		AssertValid()

	client.Get("/flashed-errors").AssertJSON(map[string]any{"login": map[string]any{
		"name":     []string{"The name field is required."},
		"email":    []string{"The email field is required."},
		"password": []string{"The password field is required."},
	}})
}

func TestARuleThatCantDecideIsAServerError(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: signUpRoutes()})

	client.Post("/coupon", url.Values{"name": {"SAVE10"}}).AssertStatus(http.StatusInternalServerError)
}

type pricing struct {
	Price numeric.Decimal  `json:"price"`
	Tip   *numeric.Decimal `json:"tip"`
}

func (f *pricing) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Price, rule.Required, rule.Min(1), rule.Max(100)),
		rule.Field(&f.Tip, rule.Max(10)),
	)
}

func TestDecimalFieldsAreValidatedAsNumbers(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/prices", func(r *web.Request) *web.Response {
			form, err := r.Validate[pricing]()
			if err != nil {
				return web.Fail(err)
			}
			return web.Text(form.Price.String())
		})
	}}})

	client.PostJSON("/api/prices", map[string]any{"price": 19.99}).AssertOK().AssertSee("19.99")
	client.Post("/api/prices", url.Values{"price": {"19.90"}}).AssertOK().AssertSee("19.90")

	client.PostJSON("/api/prices", map[string]any{"price": "150", "tip": 12.5}).
		AssertJSONPath("errors.price", []string{"The price field must not be greater than 100."}).
		AssertJSONPath("errors.tip", []string{"The tip field must not be greater than 10."})
	client.Post("/api/prices", url.Values{"price": {"0.5"}}).
		AssertJSONPath("errors.price", []string{"The price field must be at least 1."})
	client.Post("/api/prices", url.Values{"price": {"abc"}}).
		AssertJSONPath("errors.price", []string{"The price field must be a number."})
}

type exactPrice struct {
	Price numeric.Decimal `json:"price"`
}

func (f *exactPrice) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Price, rule.Required, rule.Decimal(2), rule.MultipleOf(0.05)))
}

func TestValidationKeepsTheDecimalPlacesOfJSONNumbers(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/prices", func(r *web.Request) *web.Response {
			if r.URL.Query().Get("round") == "yes" {
				r.Transform(func(key string, value any) any {
					if key == "price" {
						return float64(13)
					}
					return value
				})
			}

			form, err := r.Validate[exactPrice]()
			if err != nil {
				return web.Fail(err)
			}

			return web.Text(form.Price.String())
		})
	}}})

	client.PostBody("/api/prices", "application/json", []byte(`{"price":12.50}`)).
		AssertOK().AssertSee("12.50")
	client.PostBody("/api/prices", "application/json", []byte(`{"price":9007199254740993.25}`)).
		AssertOK().AssertSee("9007199254740993.25")
	client.PostBody("/api/prices", "application/json", []byte(`{"price":9007199254740993.23}`)).
		AssertStatus(422).AssertInvalidMessage("price", "a multiple of 0.05")
	client.PostBody("/api/prices", "application/json", []byte(`{"price":12.500}`)).
		AssertStatus(422).AssertInvalidMessage("price", "2 decimal places")
	client.PostBody("/api/prices?round=yes", "application/json", []byte(`{"price":12.50}`)).
		AssertStatus(422).AssertInvalidMessage("price", "2 decimal places")
}

type checkout struct {
	Email    string            `json:"email"`
	Phone    string            `json:"phone"`
	Shipping checkoutAddress   `json:"shipping"`
	Billing  *checkoutAddress  `json:"billing"`
	Items    []checkoutItem    `json:"items"`
	Stops    []checkoutAddress `json:"stops"`
}

func (f *checkout) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Phone, rule.When(f.Billing != nil && f.Billing.Country == "US", rule.Required)),
		rule.Field(&f.Items, rule.Required),
	)
}

type checkoutAddress struct {
	City    string `json:"city"`
	Country string `json:"country"`
	State   string `json:"state"`
}

func (a *checkoutAddress) Rules() validation.Rules {
	return validation.For(a,
		rule.Field(&a.City, rule.Required),
		rule.Field(&a.State, rule.When(a.Country == "US", rule.Required)),
	)
}

type checkoutItem struct {
	Quantity int `json:"quantity"`
}

func (i *checkoutItem) Rules() validation.Rules {
	return validation.For(i, rule.Field(&i.Quantity, rule.Required, rule.Min(1)))
}

func TestNestedStructsAreValidatedWithTheirOwnRules(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/checkout", func(r *web.Request) *web.Response {
			if _, err := r.Validate[checkout](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
		route.Post("/bind", func(r *web.Request) *web.Response {
			if _, err := r.Bind[checkout](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	}}})

	client.Post("/api/checkout", url.Values{"shipping[country]": {"US"}, "items[0][quantity]": {"0"}, "items[1][quantity]": {"2"}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{
			"shipping.city":    []string{"The shipping.city field is required."},
			"shipping.state":   []string{"The shipping.state field is required."},
			"items.0.quantity": []string{"The items.0.quantity field must be at least 1."},
		})

	client.PostJSON("/api/checkout", map[string]any{"shipping": map[string]any{"city": "Toronto", "country": "CA"}, "items": []any{map[string]any{"quantity": 1}}}).
		AssertNoContent()

	// Per-item rule.When runs on each bound slice item, and parent rule.When
	// guards nullable pointer structs without nil dereferences.
	client.PostJSON("/api/checkout", map[string]any{
		"shipping": map[string]any{"city": "Toronto", "country": "CA"},
		"billing":  map[string]any{"city": "Austin", "country": "US", "state": "TX"},
		"items":    []any{map[string]any{"quantity": 1}},
		"stops": []any{
			map[string]any{"city": "Chicago", "country": "US"},
			map[string]any{"city": "Montreal", "country": "CA"},
		},
	}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{
			"phone":         []string{"The phone field is required."},
			"stops.0.state": []string{"The stops.0.state field is required."},
		})

	client.PostJSON("/api/bind", map[string]any{}).AssertNoContent()
}

type restock struct {
	Lines []restockLine `json:"lines"`
}

type restockLine struct {
	Quantity numeric.Decimal `json:"quantity"`
}

func (l *restockLine) Rules() validation.Rules {
	return validation.For(l, rule.Field(&l.Quantity, rule.Func(func(_ context.Context, f validation.Field) error {
		if _, ok := f.Value.(numeric.Decimal); !ok {
			return f.Fail("the quantity was not bound")
		}
		return nil
	})))
}

func TestANestedSliceItemsRuleReadsItsBoundValue(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/restock", func(r *web.Request) *web.Response {
			if _, err := r.Validate[restock](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	}}})

	// Each item has as many fields as the slice has items, so a slice index
	// read against the item's keys instead of the slice's misses the item.
	client.PostJSON("/api/restock", map[string]any{"lines": []any{map[string]any{"quantity": "2.5"}}}).AssertNoContent()
}

// updateAddresses has no rules of its own: they all live on the address.
type updateAddresses struct {
	Shipping checkoutAddress `json:"shipping"`
}

func TestAFormWithoutRulesOfItsOwnChecksItsNestedStructs(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/addresses", func(r *web.Request) *web.Response {
			if _, err := r.Validate[updateAddresses](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
		route.Post("/bind", func(r *web.Request) *web.Response {
			if _, err := r.Bind[updateAddresses](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	}}})

	client.PostJSON("/api/addresses", map[string]any{"shipping": map[string]any{"country": "US"}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{
			"shipping.city":  []string{"The shipping.city field is required."},
			"shipping.state": []string{"The shipping.state field is required."},
		})

	client.PostJSON("/api/bind", map[string]any{"shipping": map[string]any{"country": "US"}}).AssertNoContent()
	client.PostJSON("/api/bind", map[string]any{"shipping": "Toronto"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{"shipping": []string{"The shipping field must be an array."}})
}

func TestAHandlerMayCollectErrorsAsItGoes(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/orders", func(r *web.Request) *web.Response {
			var invalid validation.Errors
			invalid.Add("password", "The password is too common.")
			invalid.Add("items.0.quantity", "Only 3 are left in stock.")
			invalid.Add("password", "The password appeared in a data breach.")
			return web.Fail(&web.InputError{Fields: invalid})
		})
	}}})

	client.PostJSON("/api/orders", map[string]any{}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("message", "The password is too common. (and 2 more errors)").
		AssertJSONPath("errors", map[string]any{
			"password":         []string{"The password is too common.", "The password appeared in a data breach."},
			"items.0.quantity": []string{"Only 3 are left in stock."},
		})
}

type ticketReply struct {
	Body  string        `json:"body"`
	Note  string        `json:"note"`
	Files []*web.Upload `json:"files"`
}

func (r *ticketReply) Rules() validation.Rules {
	return validation.For(r,
		rule.Field(&r.Body, rule.Required, rule.Max(10)),
		rule.Field(&r.Note, rule.Max(5)),
		rule.Field(&r.Files, rule.Each(rule.Image)),
	)
}

type ticket struct {
	Replies []ticketReply `json:"replies"`
}

func TestFilesInsideSlicesKeepSiblingFieldsForValidation(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Post("/tickets", func(r *web.Request) *web.Response {
			if _, err := r.Validate[ticket](); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	}}})

	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	client.Upload("/api/tickets",
		url.Values{"replies[0][body]": {"Hello"}, "replies[1][body]": {"World"}},
		webtest.File{Field: "replies[0][files][0]", Name: "a.gif", Content: gif},
	).AssertNoContent()

	client.Upload("/api/tickets",
		url.Values{
			"replies[0][body]": {"Hello"},
			"replies[0][note]": {"too long"},
			"replies[1][body]": {"also way too long"},
		},
		webtest.File{Field: "replies[0][files][0]", Name: "a.gif", Content: gif},
	).AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{
			"replies.0.note": []string{"The replies.0.note field must not be greater than 5 characters."},
			"replies.1.body": []string{"The replies.1.body field must not be greater than 10 characters."},
		})

	client.Upload("/api/tickets",
		url.Values{"replies[0][body]": {"Hello"}},
		webtest.File{Field: "replies[0][files][0]", Name: "a.gif", Content: []byte("not an image")},
	).AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{
			"replies.0.files.0": []string{"The replies.0.files.0 field must be an image."},
		})
}

type redirectErrorForm struct {
	Title string `json:"title"`
}

func (f *redirectErrorForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Title, rule.Required))
}

func TestWithErrorsOnRedirectAndInvalidErrors(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/custom-error-dest", func(r *web.Request) *web.Response {
					return web.JSON(r.Session().ErrorBags())
				})
				route.Post("/custom-redirect", func(r *web.Request) *web.Response {
					if _, err := r.Validate[redirectErrorForm](); err != nil {
						if invalid, ok := errors.AsType[*web.InputError](err); ok {
							return web.Redirect("/custom-error-dest").WithErrors(invalid)
						}
						return web.Fail(err)
					}
					return web.NoContent()
				})
				route.Post("/multi-invalid", func(r *web.Request) *web.Response {
					var errs validation.Errors
					errs.Add("email", "The email is blocked.")
					errs.Add("coupon", "The coupon expired.")
					return web.InvalidErrors(errs)
				})
			},
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/multi-invalid", func(r *web.Request) *web.Response {
					var errs validation.Errors
					errs.Add("email", "The email is blocked.")
					errs.Add("coupon", "The coupon expired.")
					return web.InvalidErrors(errs)
				})
			},
		},
	})

	client.WithoutRedirects().Post("/custom-redirect", url.Values{}).
		AssertRedirect("/custom-error-dest").
		AssertInvalid("title")

	client.Get("/custom-error-dest").AssertOK().AssertJSON(map[string]any{
		"default": map[string]any{
			"title": []string{"The title field is required."},
		},
	})

	client.PostJSON("/api/multi-invalid", map[string]any{}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.email", []string{"The email is blocked."}).
		AssertJSONPath("errors.coupon", []string{"The coupon expired."})
}

func TestWithErrorOnRedirectAndView(t *testing.T) {
	var saved *web.InputError
	client := laraveltest.New(t, laravel.Options{
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/checkout", func(r *web.Request) *web.Response {
					coupon, _ := r.Session().OldInput("coupon")
					return web.JSON(map[string]any{
						"bags":   r.Session().ErrorBags(),
						"coupon": coupon,
					})
				})
				route.Post("/checkout", func(r *web.Request) *web.Response {
					return web.Back().
						WithError("coupon", "That coupon has expired.").
						WithInput()
				})
				route.Post("/checkout/multi", func(r *web.Request) *web.Response {
					return web.Redirect("/checkout").
						WithError("coupon", "That coupon has expired.").
						WithError("coupon", "Coupons require a $50 minimum.").
						WithError("quantity", "Only 3 are left in stock.").
						WithInput()
				})
				route.Post("/checkout/combined", func(r *web.Request) *web.Response {
					if _, err := r.Validate[redirectErrorForm](); err != nil {
						if invalid, ok := errors.AsType[*web.InputError](err); ok {
							saved = invalid
							return web.Redirect("/checkout").
								WithErrors(invalid).
								WithError("coupon", "That coupon has expired.")
						}
						return web.Fail(err)
					}
					return web.NoContent()
				})
			},
		},
	})

	client.WithoutRedirects().From("/checkout").Post("/checkout", url.Values{"coupon": {"SPRING20"}}).
		AssertRedirectBackWithErrors("coupon").
		AssertSessionHasInput("coupon", "SPRING20")

	client.Get("/checkout").AssertOK().AssertJSON(map[string]any{
		"bags": map[string]any{
			"default": map[string]any{
				"coupon": []string{"That coupon has expired."},
			},
		},
		"coupon": "SPRING20",
	})

	client.WithoutRedirects().Post("/checkout/multi", url.Values{"coupon": {"OLD"}}).
		AssertRedirect("/checkout").
		AssertInvalid("coupon", "quantity")

	client.Get("/checkout").AssertOK().AssertJSON(map[string]any{
		"bags": map[string]any{
			"default": map[string]any{
				"coupon":   []string{"That coupon has expired.", "Coupons require a $50 minimum."},
				"quantity": []string{"Only 3 are left in stock."},
			},
		},
		"coupon": "OLD",
	})

	client.WithoutRedirects().Post("/checkout/combined", url.Values{}).
		AssertRedirect("/checkout").
		AssertInvalid("title", "coupon")

	if saved == nil || len(saved.Fields.Messages("coupon")) != 0 {
		t.Errorf("WithError mutated the caller's *InputError: %+v", saved)
	}

	client.Get("/checkout").AssertOK().AssertJSON(map[string]any{
		"bags": map[string]any{
			"default": map[string]any{
				"title":  []string{"The title field is required."},
				"coupon": []string{"That coupon has expired."},
			},
		},
		"coupon": nil,
	})
}

type appPasswordForm struct {
	Password string `json:"password"`
}

func (f *appPasswordForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Password, rule.Required, rule.Password))
}

type adminPasswordForm struct {
	Password string `json:"password"`
}

func (f *adminPasswordForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Password, rule.Required, rule.Password.Min(12).Symbols()))
}

func TestApplicationPasswordDefaultsAndPerFieldOverride(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Config:   laraveltest.Config(),
		Password: rule.Password.Min(8).Letters().MixedCase().Numbers(),
		Routes: laravel.Routes{
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/sign-up", func(r *web.Request) *web.Response {
					if _, err := r.Validate[appPasswordForm](); err != nil {
						return web.Fail(err)
					}

					return web.NoContent()
				})
				route.Post("/admin", func(r *web.Request) *web.Response {
					if _, err := r.Validate[adminPasswordForm](); err != nil {
						return web.Fail(err)
					}

					return web.NoContent()
				})
			},
		},
	})

	client.PostJSON("/api/sign-up", map[string]string{"password": "alllowercase"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalidMessage("password", "The password field must contain at least one uppercase and one lowercase letter.").
		AssertInvalidMessage("password", "The password field must contain at least one number.")

	client.PostJSON("/api/sign-up", map[string]string{"password": "Password1"}).
		AssertNoContent()

	// Admin overrides the app default: needs 12 chars + symbol, does NOT require mixed case or numbers.
	client.PostJSON("/api/admin", map[string]string{"password": "Password1"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalidMessage("password", "The password field must be at least 12 characters.").
		AssertInvalidMessage("password", "The password field must contain at least one symbol.")

	client.PostJSON("/api/admin", map[string]string{"password": "alllowercase!"}).
		AssertNoContent()
}

type registerEmailForm struct {
	Name  string `json:"name"`
	Email string `json:"email" transform:"lowercase"`
}

func (f *registerEmailForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required),
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Unique("users", "email")),
	)
}

type lookupEmailForm struct {
	Email string `json:"email" transform:"lowercase"`
}

func (f *lookupEmailForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Exists("users", "email")),
	)
}

func TestTransformPreservesOldInputAndQueriesDatabaseWithTransformedValues(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"

	options := laravel.Options{
		Config:  cfg,
		Drivers: []db.Driver{sqlite.Driver},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/signup", func(r *web.Request) *web.Response {
					oldEmail, _ := r.Session().OldInput("email")
					return web.JSON(map[string]any{"old_email": oldEmail})
				})
				route.Post("/signup", func(r *web.Request) *web.Response {
					form, err := r.Validate[registerEmailForm]()
					if err != nil {
						return web.Fail(err)
					}
					return web.Text(form.Email)
				})
			},
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/register", func(r *web.Request) *web.Response {
					form, err := r.Validate[registerEmailForm]()
					if err != nil {
						return web.Fail(err)
					}
					return web.Text(form.Email)
				})
				route.Post("/lookup", func(r *web.Request) *web.Response {
					form, err := r.Validate[lookupEmailForm]()
					if err != nil {
						return web.Fail(err)
					}
					return web.Text(form.Email)
				})
			},
		},
	}
	client := laraveltest.New(t, options)

	ctx := client.Context()
	if _, err := db.Exec(ctx, "CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO users (email) VALUES ('taylor@example.com')"); err != nil {
		t.Fatal(err)
	}

	// Browser form validation failure keeps what the user originally typed in old input.
	client.WithoutRedirects().From("/signup").Post("/signup", url.Values{
		"name":  {""},
		"email": {"Taylor@Example.COM"},
	}).
		AssertRedirectBackWithErrors("name").
		AssertSessionHasInput("email", "Taylor@Example.COM")

	client.Get("/signup").AssertOK().AssertJSON(map[string]any{
		"old_email": "Taylor@Example.COM",
	})

	// Mixed-case duplicate email is lowercased before Unique queries the database.
	client.PostJSON("/api/register", map[string]any{
		"name":  "Taylor",
		"email": "Taylor@Example.COM",
	}).AssertStatus(http.StatusUnprocessableEntity).AssertInvalid("email")

	// Unused email passes Unique and arrives lowercased in the handler.
	client.PostJSON("/api/register", map[string]any{
		"name":  "New User",
		"email": "NewUser@Example.COM",
	}).AssertOK().AssertSee("newuser@example.com")

	// Mixed-case existing email matches Exists after lowercasing.
	client.PostJSON("/api/lookup", map[string]any{
		"email": "TAYLOR@EXAMPLE.COM",
	}).AssertOK().AssertSee("taylor@example.com")
}
