package web_test

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type requestAwareItem struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

func (i *requestAwareItem) Rules(r *web.Request) (validation.Rules, error) {
	if r.URL.Query().Has("item-err") {
		return validation.Rules{}, errors.New("inventory service down")
	}
	maxQty := 5
	if r.Header.Get("X-VIP") == "1" {
		maxQty = 50
	}

	return validation.For(i,
		rule.Field(&i.SKU, rule.Required),
		rule.Field(&i.Quantity, rule.Min(1), rule.Max(maxQty)),
	), nil
}

type RequestAwareMeta struct {
	Source string `json:"source"`
}

func (m *RequestAwareMeta) Rules(r *web.Request) (validation.Rules, error) {
	allowed := []string{"web", "mobile"}
	if r.Header.Get("X-Internal") == "1" {
		allowed = append(allowed, "cli")
	}

	return validation.For(m,
		rule.Field(&m.Source, rule.Required, rule.In(allowed...)),
	), nil
}

type requestAwareOrder struct {
	RequestAwareMeta
	Items []requestAwareItem `json:"items"`
}

var (
	authMixinACalls int
	authMixinBCalls int
)

type AuthMixinA struct{}

func (AuthMixinA) Authorize(r *web.Request) error {
	authMixinACalls++
	if r.Header.Get("X-Auth-A") != "ok" {
		return &web.Error{Status: http.StatusForbidden, Message: "missing A"}
	}

	return nil
}

type AuthMixinB struct{}

func (AuthMixinB) Authorize(r *web.Request) error {
	authMixinBCalls++
	if r.Header.Get("X-Auth-B") != "ok" {
		return &web.Error{Status: http.StatusForbidden, Message: "missing B"}
	}

	return nil
}

type formWithEmbeddedAuth struct {
	AuthMixinA
	Name string `json:"name"`
}

type formWithTwoEmbeddedAuths struct {
	AuthMixinA
	AuthMixinB
	Name string `json:"name"`
}

type formWithNestedAuth struct {
	Child AuthMixinA `json:"child"`
}

type formWithNilPtrEmbeddedAuth struct {
	*AuthMixinA
}

type badAuthorizeSig struct {
	Name string `json:"name"`
}

func (badAuthorizeSig) Authorize() error { return nil }

func assertPanics(t *testing.T, want string, handler func(r *web.Request)) {
	t.Helper()
	var got any
	c := client(t, func(r *web.Request) *web.Response {
		defer func() { got = recover() }()
		handler(r)
		return web.NoContent()
	})
	c.PostJSON("/", map[string]any{})
	if got == nil || !strings.Contains(fmt.Sprint(got), want) {
		t.Fatalf("recovered %v, want panic containing %q", got, want)
	}
}

type unexportedAuthEmbed struct{}

func (unexportedAuthEmbed) Authorize(*web.Request) error {
	return &web.Error{Status: http.StatusForbidden}
}

type formWithUnexportedAuthEmbed struct {
	unexportedAuthEmbed
	Title string `json:"title"`
}

type DualAuthWrapper struct {
	AuthMixinA
}

type formWithEmbeddedAndNestedAuthWrapper struct {
	DualAuthWrapper
	Child DualAuthWrapper `json:"child"`
}

type unexportedRequestRulesEmbed struct {
	Title string `json:"title"`
}

func (u *unexportedRequestRulesEmbed) Rules(*web.Request) (validation.Rules, error) {
	return validation.For(u, rule.Field(&u.Title, rule.Required)), nil
}

type formWithUnexportedReqRulesEmbed struct {
	unexportedRequestRulesEmbed
	Body string `json:"body"`
}

type ExportedReqRulesEmbed struct {
	Title string `json:"title"`
}

func (e *ExportedReqRulesEmbed) Rules(*web.Request) (validation.Rules, error) {
	return validation.For(e, rule.Field(&e.Title, rule.Required)), nil
}

type formWithJSONIgnoredReqRulesEmbed struct {
	ExportedReqRulesEmbed `json:"-"`
	Body                  string `json:"body"`
}

type RequestRulesInterface interface {
	Rules(*web.Request) (validation.Rules, error)
}

type formWithReqRulesInterface struct {
	RequestRulesInterface `json:"-"`
	Title                 string `json:"title"`
}

type reqRulesImpl struct {
	Title string `json:"title"`
}

func (p *reqRulesImpl) Rules(*web.Request) (validation.Rules, error) {
	return validation.For(p, rule.Field(&p.Title, rule.Required)), nil
}

type AuthInterface interface {
	Authorize(*web.Request) error
}

type unexportedAuthInterface interface {
	Authorize(*web.Request) error
}

type BadAuthInterface interface {
	Authorize() error
}

type formWithAuthInterface struct {
	AuthInterface `json:"-"`
	Name          string `json:"name"`
}

type AuthInterfaceWrapper struct {
	AuthInterface `json:"-"`
}

type formWithOwnAuthAndWrappedAuthInterface struct {
	AuthInterfaceWrapper
	Name string `json:"name"`
}

func (formWithOwnAuthAndWrappedAuthInterface) Authorize(*web.Request) error {
	return nil
}

type formWithUnexportedAuthInterface struct {
	unexportedAuthInterface
}

type formWithBadAuthInterface struct {
	BadAuthInterface
}

type formWithNestedAuthInterface struct {
	Child AuthInterfaceWrapper `json:"child"`
}

type formWithNilPtrWrappedAuthInterface struct {
	*AuthInterfaceWrapper
}

type formWithJSONIgnoredAuthMixin struct {
	AuthMixinA `json:"-"`
	Name       string `json:"name"`
}

type denyAllAuth struct {
	calls int
}

func (d *denyAllAuth) Authorize(*web.Request) error {
	d.calls++
	return &web.Error{Status: http.StatusForbidden, Message: "denied by interface"}
}

type DupAuthGuard struct {
	Token string `json:"token"`
}

func (DupAuthGuard) Authorize(*web.Request) error {
	return &web.Error{Status: http.StatusForbidden, Message: "denied"}
}

type DupRulesInner struct {
	Code string `json:"code"`
}

func (d *DupRulesInner) Rules() validation.Rules {
	return validation.For(d, rule.Field(&d.Code, rule.Required))
}

type DupEmbedAuthA struct {
	Auth DupAuthGuard `json:"Other"`
}

type DupEmbedAuthB struct {
	Other string
}

type WithIgnoredReqRulesInterface struct {
	RequestRulesInterface `json:"-"`
}

type formWithPtrToIgnoredReqRules struct {
	*WithIgnoredReqRulesInterface
	Title string `json:"title"`
}

type untaggedRulesInterfaceForm struct {
	RequestRulesInterface
	Title string `json:"title"`
}

type allowAuthImpl struct {
	calls int
}

func (a *allowAuthImpl) Authorize(*web.Request) error {
	a.calls++
	return nil
}

type untaggedAuthInterfaceForm struct {
	AuthInterface
	Title string `json:"title"`
}

type untaggedStringerForm struct {
	fmt.Stringer
	Title string `json:"title"`
}

type stringerStub string

func (s stringerStub) String() string { return string(s) }

type namedInterfaceForm struct {
	Actor fmt.Stringer `json:"actor"`
	Title string       `json:"title"`
}

func (f *namedInterfaceForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Actor, rule.Required))
}

type taggedEmbeddedInterfaceForm struct {
	fmt.Stringer `json:"actor"`
	Title        string `json:"title"`
}

type unbindableFuncForm struct {
	OnSave func() `json:"on_save"`
	Title  string `json:"title"`
}

type unbindableChanForm struct {
	Ch chan int `json:"ch"`
}

type unbindableComplexForm struct {
	Z complex128 `json:"z"`
}

type ignoredInterfaceForm struct {
	Actor  fmt.Stringer `json:"-"`
	onSave func()
	Title  string `json:"title"`
}

type WebDiamondShared struct {
	Role string
}

type WebDiamondLeft struct {
	WebDiamondShared
}

type WebDiamondRight struct {
	WebDiamondShared
}

func (r *WebDiamondRight) Rules() validation.Rules {
	return validation.For(r, rule.Field(&r.Role, rule.NotIn("admin")))
}

type webDiamondForm struct {
	WebDiamondLeft
	WebDiamondRight
	Title string `json:"title"`
}

type nonDirectSometimesPtr struct {
	Opt *validation.Sometimes[editProfileAddress] `json:"opt"`
}

type nonDirectSometimesSlice struct {
	Items []validation.Sometimes[editProfileAddress] `json:"items"`
}

type nonDirectSometimesArray struct {
	Items [2]validation.Sometimes[editProfileAddress] `json:"items"`
}

type nonDirectSometimesMap struct {
	Items map[string]validation.Sometimes[editProfileAddress] `json:"items"`
}

type nonDirectSometimesNested struct {
	Opt validation.Sometimes[validation.Sometimes[editProfileAddress]] `json:"opt"`
}

type nonDirectSometimesEmbed struct {
	validation.Sometimes[editProfileAddress]
}

type authAndRulesForm struct {
	Name string `json:"name"`
}

func (authAndRulesForm) Authorize(*web.Request) error {
	return &web.Error{Status: http.StatusForbidden}
}

func (f *authAndRulesForm) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Name, rule.Required))
}

// TestFormsRunEveryRulesAndAuthorizeMethod checks that embedded and nested Rules and Authorize methods run, and that a form whose methods or fields Laravel couldn't honor panics instead of skipping them.
func TestFormsRunEveryRulesAndAuthorizeMethod(t *testing.T) {
	t.Run("nested and embedded request rules run in validate and query", func(t *testing.T) {
		c := validateClient[requestAwareOrder](t)

		// Nested slice item and embedded struct both invoke Rules(r *web.Request).
		c.PostJSON("/", map[string]any{
			"source": "cli",
			"items":  []any{map[string]any{"sku": "A1", "quantity": 10}},
		}).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"source":           {"The selected source is invalid."},
				"items.0.quantity": {"The items.0.quantity field must not be greater than 5."},
			})

		// Request headers change both embedded and nested Rules(r).
		c.WithHeader("X-VIP", "1").WithHeader("X-Internal", "1").PostJSON("/", map[string]any{
			"source": "cli",
			"items":  []any{map[string]any{"sku": "A1", "quantity": 10}},
		}).AssertNoContent()

		// Error returned by a nested Rules(r) aborts validation with 500.
		c.PostJSON("/?item-err=1", map[string]any{
			"source": "web",
			"items":  []any{map[string]any{"sku": "A1", "quantity": 1}},
		}).AssertStatus(http.StatusInternalServerError)

		// Standalone Validator.Validate without web panics instead of silently skipping Rules(*web.Request).
		defer func() {
			if v := recover(); v == nil || !strings.Contains(fmt.Sprint(v), "cannot be called here") {
				t.Fatalf("expected panic for standalone validation of Rules(*web.Request), got %v", v)
			}
		}()
		_, _ = validation.Validator{}.Validate(t.Context(), validation.Input{
			Target: &requestAwareOrder{},
			Data:   map[string]any{},
		})
	})

	t.Run("embedded authorize runs once and nested or bad authorize panics", func(t *testing.T) {
		c1 := validateClient[formWithEmbeddedAuth](t)
		authMixinACalls = 0
		c1.PostJSON("/", map[string]any{"name": "ok"}).AssertStatus(http.StatusForbidden)
		if authMixinACalls != 1 {
			t.Fatalf("AuthMixinA.Authorize called %d times, want 1", authMixinACalls)
		}
		authMixinACalls = 0
		c1.WithHeader("X-Auth-A", "ok").PostJSON("/", map[string]any{"name": "ok"}).AssertNoContent()
		if authMixinACalls != 1 {
			t.Fatalf("AuthMixinA.Authorize called %d times, want 1", authMixinACalls)
		}

		// Two embedded structs defining Authorize both run.
		c2 := validateClient[formWithTwoEmbeddedAuths](t)
		authMixinACalls, authMixinBCalls = 0, 0
		c2.WithHeader("X-Auth-A", "ok").PostJSON("/", map[string]any{}).AssertStatus(http.StatusForbidden)
		if authMixinACalls != 1 || authMixinBCalls != 1 {
			t.Fatalf("calls = (%d, %d), want (1, 1)", authMixinACalls, authMixinBCalls)
		}

		// Nested Authorize panics rather than being silently bypassed.
		assertPanics(t, "nested struct", func(r *web.Request) {
			_, _ = r.Validate[formWithNestedAuth]()
		})

		// Nil pointer-embedded Authorize panics cleanly.
		assertPanics(t, "nil pointer", func(r *web.Request) {
			_, _ = r.Validate[formWithNilPtrEmbeddedAuth]()
		})

		// Unsupported Authorize signature panics.
		assertPanics(t, "Authorize(*web.Request) error", func(r *web.Request) {
			_, _ = r.Validate[badAuthorizeSig]()
		})
	})

	t.Run("unexported embed authorize and root plus nested auth wrapper panic", func(t *testing.T) {
		assertPanics(t, "unexported embedded struct", func(r *web.Request) {
			_, _ = r.Validate[formWithUnexportedAuthEmbed]()
		})
		assertPanics(t, "nested struct", func(r *web.Request) {
			_, _ = r.Validate[formWithEmbeddedAndNestedAuthWrapper]()
		})
	})

	t.Run("embedded rules and authorize interfaces and ignored embeds", func(t *testing.T) {
		// Unexported and json:"-" Rules(*web.Request) embeds must panic rather than silently skip.
		assertPanics(t, "unexported embedded struct", func(r *web.Request) {
			_, _ = r.Validate[formWithUnexportedReqRulesEmbed]()
		})
		assertPanics(t, `json:"-"`, func(r *web.Request) {
			_, _ = r.Validate[formWithJSONIgnoredReqRulesEmbed]()
		})
		assertPanics(t, "nil interface", func(r *web.Request) {
			_, _ = r.Validate[formWithReqRulesInterface]()
		})

		// Non-nil embedded Rules(*web.Request) interface runs via ValidateInto.
		cRules := client(t, func(r *web.Request) *web.Response {
			form := formWithReqRulesInterface{RequestRulesInterface: &reqRulesImpl{}}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")
		assertRequests(t, cRules, []requestCase{
			{body: map[string]any{}, status: http.StatusUnprocessableEntity, invalid: []string{"title"}},
			{body: map[string]any{"title": "hello"}, status: http.StatusNoContent},
		})

		// Embedded Authorize interface inside an exported embedded struct MUST run even
		// when the outer form defines its own Authorize method.
		auth := &denyAllAuth{}
		cAuth := client(t, func(r *web.Request) *web.Response {
			form := formWithOwnAuthAndWrappedAuthInterface{
				AuthInterfaceWrapper: AuthInterfaceWrapper{AuthInterface: auth},
			}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")
		cAuth.PostJSON("/", map[string]any{"name": "ok"}).AssertStatus(http.StatusForbidden)
		if auth.calls != 1 {
			t.Fatalf("wrapped AuthInterface.Authorize called %d times, want 1", auth.calls)
		}

		// Nil, unexported, bad-signature, nested, and nil-ptr-wrapped Authorize interfaces all panic.
		assertPanics(t, "nil interface", func(r *web.Request) {
			_, _ = r.Validate[formWithAuthInterface]()
		})
		assertPanics(t, "unexported embedded interface", func(r *web.Request) {
			_, _ = r.Validate[formWithUnexportedAuthInterface]()
		})
		assertPanics(t, "Authorize(*web.Request) error", func(r *web.Request) {
			_, _ = r.Validate[formWithBadAuthInterface]()
		})
		assertPanics(t, "nested struct", func(r *web.Request) {
			_, _ = r.Validate[formWithNestedAuthInterface]()
		})
		assertPanics(t, "nil pointer", func(r *web.Request) {
			_, _ = r.Validate[formWithNilPtrWrappedAuthInterface]()
		})

		// Exported json:"-" embedded Authorize struct still runs (never silently skipped).
		authMixinACalls = 0
		cIgnoredAuth := validateClient[formWithJSONIgnoredAuthMixin](t)
		cIgnoredAuth.PostJSON("/", map[string]any{"name": "ok"}).AssertStatus(http.StatusForbidden)
		if authMixinACalls != 1 {
			t.Fatalf("json:\"-\" AuthMixinA.Authorize called %d times, want 1", authMixinACalls)
		}
	})

	t.Run("duplicate JSON tags cannot hide authorize or rules", func(t *testing.T) {
		type dupPromotedAuthorize struct {
			DupAuthGuard `json:"Guard"`
			Guard        string
		}
		type dupNestedAuthorize struct {
			Auth  DupAuthGuard `json:"Other"`
			Other string
		}
		type dupPromotedRules struct {
			DupRulesInner `json:"Item"`
			Item          string
		}
		type dupSiblingEmbedAuthorize struct {
			DupEmbedAuthA
			DupEmbedAuthB
		}
		explicitDupAuth := reflect.StructOf([]reflect.StructField{
			{Name: "Auth", Type: reflect.TypeFor[DupAuthGuard](), Tag: `json:"auth"`},
			{Name: "Other", Type: reflect.TypeFor[string](), Tag: `json:"auth"`},
		})

		assertPanics(t, `multiple fields with JSON name "Guard"`, func(r *web.Request) {
			_, _ = r.Validate[dupPromotedAuthorize]()
		})
		assertPanics(t, `multiple fields with JSON name "Other"`, func(r *web.Request) {
			_, _ = r.Validate[dupNestedAuthorize]()
		})
		assertPanics(t, `multiple fields with JSON name "Item"`, func(r *web.Request) {
			_, _ = r.Validate[dupPromotedRules]()
		})
		assertPanics(t, `multiple fields with JSON name "Other"`, func(r *web.Request) {
			_, _ = r.Validate[dupSiblingEmbedAuthorize]()
		})
		assertPanics(t, `multiple fields with JSON name "auth"`, func(r *web.Request) {
			_ = r.ValidateInto(reflect.New(explicitDupAuth).Interface())
		})
	})

	t.Run("nil embedded pointer struct wrapping rules interface panics", func(t *testing.T) {
		// Nil *WithIgnoredReqRulesInterface must panic rather than silently skipping Rules(*web.Request).
		assertPanics(t, "nil pointer", func(r *web.Request) {
			_, _ = r.Validate[formWithPtrToIgnoredReqRules]()
		})

		// Initialized via ValidateInto runs the embedded Rules(*web.Request) interface.
		c := client(t, func(r *web.Request) *web.Response {
			form := formWithPtrToIgnoredReqRules{
				WithIgnoredReqRulesInterface: &WithIgnoredReqRulesInterface{
					RequestRulesInterface: &reqRulesImpl{},
				},
			}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")

		assertRequests(t, c, []requestCase{
			{body: map[string]any{}, status: http.StatusUnprocessableEntity, invalid: []string{"title"}},
			{body: map[string]any{"title": "ok"}, status: http.StatusNoContent},
		})
	})

	t.Run("untagged embedded interfaces preserved and unbindable fields panic", func(t *testing.T) {
		// Untagged embedded Rules(*web.Request) interface is preserved (not wiped to nil) in ValidateInto.
		cRules := client(t, func(r *web.Request) *web.Response {
			form := untaggedRulesInterfaceForm{RequestRulesInterface: &reqRulesImpl{}}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			if form.RequestRulesInterface == nil {
				t.Error("untagged embedded RequestRulesInterface was wiped to nil")
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")

		assertRequests(t, cRules, []requestCase{
			{body: map[string]any{}, status: http.StatusUnprocessableEntity, invalid: []string{"title"}},
			{body: map[string]any{"title": "ok"}, status: http.StatusNoContent},
		})

		// Untagged embedded Authorize interface runs and stays non-nil after ValidateInto.
		auth := &allowAuthImpl{}
		cAuth := client(t, func(r *web.Request) *web.Response {
			form := untaggedAuthInterfaceForm{AuthInterface: auth}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			if form.AuthInterface == nil {
				t.Error("untagged embedded AuthInterface was wiped to nil")
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")

		cAuth.PostJSON("/", map[string]any{"title": "ok"}).AssertStatus(http.StatusNoContent)
		if auth.calls != 1 {
			t.Fatalf("AuthInterface.Authorize called %d times, want 1", auth.calls)
		}

		// General untagged embedded interface (fmt.Stringer) is also preserved in ValidateInto.
		cStr := client(t, func(r *web.Request) *web.Response {
			form := untaggedStringerForm{Stringer: stringerStub("keep-me")}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			if form.Stringer == nil || form.String() != "keep-me" {
				t.Errorf("untagged embedded Stringer = %v, want keep-me", form.Stringer)
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")

		cStr.PostJSON("/", map[string]any{"title": "ok"}).AssertStatus(http.StatusNoContent)

		// json:"-" and unexported non-empty interface / func fields are preserved untouched.
		cIgnored := client(t, func(r *web.Request) *web.Response {
			called := false
			form := ignoredInterfaceForm{Actor: stringerStub("alice"), onSave: func() { called = true }}
			if err := r.ValidateInto(&form); err != nil {
				return web.Fail(err)
			}
			if form.Actor == nil || form.Actor.String() != "alice" || form.onSave == nil {
				t.Fatalf("ignored fields were mutated: %#v", form)
			}
			form.onSave()
			if !called {
				t.Error("onSave did not run")
			}
			return web.NoContent()
		}).WithHeader("Accept", "application/json")
		cIgnored.PostJSON("/", map[string]any{"title": "ok"}).AssertStatus(http.StatusNoContent)

		// Named non-empty interface, explicitly tagged embedded interface, and unbindable kinds panic.
		assertPanics(t, "non-empty interface", func(r *web.Request) {
			_, _ = r.Validate[namedInterfaceForm]()
		})
		assertPanics(t, "non-empty interface", func(r *web.Request) {
			form := namedInterfaceForm{Actor: stringerStub("stale")}
			_ = r.ValidateInto(&form)
		})
		assertPanics(t, "non-empty interface", func(r *web.Request) {
			_, _ = r.Bind[namedInterfaceForm]()
		})
		assertPanics(t, "non-empty interface", func(r *web.Request) {
			_, _ = r.Query[namedInterfaceForm]()
		})
		assertPanics(t, "non-empty interface", func(r *web.Request) {
			_, _ = r.Validate[taggedEmbeddedInterfaceForm]()
		})
		assertPanics(t, "unbindable type", func(r *web.Request) {
			_, _ = r.Validate[unbindableFuncForm]()
		})
		assertPanics(t, "unbindable type", func(r *web.Request) {
			_, _ = r.Validate[unbindableChanForm]()
		})
		assertPanics(t, "unbindable type", func(r *web.Request) {
			_, _ = r.Validate[unbindableComplexForm]()
		})

		// Diamond embedding panics in Validate instead of silently dropping embedded Rules().
		assertPanics(t, `multiple fields with JSON name "Role"`, func(r *web.Request) {
			_, _ = r.Validate[webDiamondForm]()
		})
	})

	t.Run("non direct sometimes panics in bind validate and query", func(t *testing.T) {
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesPtr]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesSlice]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesArray]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesMap]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesNested]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[nonDirectSometimesEmbed]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Validate[validation.Sometimes[editProfileAddress]]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Bind[nonDirectSometimesPtr]()
		})
		assertPanics(t, "can only be used as a direct struct field", func(r *web.Request) {
			_, _ = r.Query[nonDirectSometimesPtr]()
		})
	})

	t.Run("validate panics on non struct targets", func(t *testing.T) {
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_, _ = r.Validate[*authAndRulesForm]()
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_, _ = r.Validate[map[string]authAndRulesForm]()
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_, _ = r.Validate[[]authAndRulesForm]()
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_, _ = r.Validate[[2]authAndRulesForm]()
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_, _ = r.Validate[int]()
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_ = r.ValidateInto(nil)
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_ = r.ValidateInto((*authAndRulesForm)(nil))
		})
		assertPanics(t, "non-nil pointer to a struct", func(r *web.Request) {
			_ = r.ValidateInto(authAndRulesForm{})
		})

		// Bind still accepts non-struct pointer targets such as map[string]any.
		c := client(t, func(r *web.Request) *web.Response {
			got, err := r.Bind[map[string]any]()
			if err != nil {
				return web.Fail(err)
			}
			return web.JSON(got)
		}).WithHeader("Accept", "application/json")
		c.PostJSON("/", map[string]any{"k": "v"}).AssertOK().AssertJSON(map[string]any{"k": "v"})
	})
}
