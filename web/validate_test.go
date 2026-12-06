package web_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/middleware"
	"go.laravel.com/numeric"
	"go.laravel.com/session"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// queryClient returns a JSON client whose handler binds the query string into
// a fresh struct from defaults with QueryInto and responds with that struct as
// JSON.
func queryClient[T any](t *testing.T, defaults func() T) *webtest.Client {
	return client(t, func(r *web.Request) *web.Response {
		form := defaults()
		if err := r.QueryInto(&form); err != nil {
			return web.Fail(err)
		}

		return web.JSON(form)
	}).WithHeader("Accept", "application/json")
}

// validateClient returns a JSON client whose handler validates the body as a
// T and responds with 204 No Content when it passes.
func validateClient[T any](t *testing.T) *webtest.Client {
	return client(t, func(r *web.Request) *web.Response {
		if _, err := r.Validate[T](); err != nil {
			return web.Fail(err)
		}

		return web.NoContent()
	}).WithHeader("Accept", "application/json")
}

// A requestCase is a request and the response it must get: its status, and
// then the JSON at path, the whole JSON body, or the fields that failed.
type requestCase struct {
	query   string
	body    any
	status  int
	path    string
	want    any
	invalid []string
}

// assertRequests sends each case's query as a GET, or its body as a JSON POST,
// and checks the response.
func assertRequests(t *testing.T, c *webtest.Client, cases []requestCase) {
	t.Helper()

	for _, tc := range cases {
		var res *webtest.Response
		if tc.query != "" {
			res = c.Get(tc.query)
		} else {
			res = c.PostJSON("/", tc.body)
		}
		res.AssertStatus(tc.status)
		switch {
		case tc.path != "":
			res.AssertJSONPath(tc.path, tc.want)
		case tc.want != nil:
			res.AssertJSON(tc.want)
		case tc.invalid != nil:
			res.AssertInvalid(tc.invalid...)
		}
	}
}

type updateProfile struct {
	Name     string `json:"name"`
	Age      int    `json:"age"`
	Nickname string `json:"nickname"`
}

func (f *updateProfile) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required.Message("Who are you?")),
		rule.Field(&f.Age).Label("your age").Invalid(":Attribute is a whole number."),
		rule.Field(&f.Nickname, rule.Max(10), rule.Alpha).Label("nick"),
	)
}

func TestValidateUsesTheFormsRulesLabelsAndMessages(t *testing.T) {
	c := validateClient[updateProfile](t)

	c.PostJSON("/", map[string]any{"age": "old", "nickname": "taylor_otwell"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("message", "Who are you? (and 3 more errors)").
		AssertJSONPath("errors.age", []string{"Your age is a whole number."}).
		AssertJSONPath("errors.nickname", []string{
			"The nick field must not be greater than 10 characters.",
			"The nick field must only contain letters.",
		})
}

type storeMonitor struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	limit  int
}

func (form *storeMonitor) Rules(r *web.Request) (validation.Rules, error) {
	if r.URL.Query().Has("flags-down") {
		return validation.Rules{}, errors.New("the feature flags can't be read")
	}

	return validation.For(form,
		rule.Field(&form.Kind, rule.In("http", "ping")),
		rule.Field(&form.Target,
			rule.Required,
			rule.Max(form.limit),
			rule.When(form.Kind == "http", rule.URL),
		),
	), nil
}

func TestRulesFromTheRequestSeeTheBoundInputAndTheHandlersFields(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form := storeMonitor{limit: 20}
		if err := r.ValidateInto(&form); err != nil {
			return web.Fail(err)
		}

		return web.NoContent()
	})

	assertRequests(t, c, []requestCase{
		{body: map[string]any{"kind": "http", "target": "example.com"}, status: http.StatusUnprocessableEntity, path: "errors.target", want: []string{"The target field must be a valid URL."}},
		{body: map[string]any{"kind": "ping", "target": "example.com"}, status: http.StatusNoContent},
		{body: map[string]any{"kind": "ping", "target": "status.example.com.internal"}, status: http.StatusUnprocessableEntity, path: "errors.target", want: []string{"The target field must not be greater than 20 characters."}},
	})
	c.PostJSON("/?flags-down", map[string]any{"kind": "ping", "target": "example.com"}).
		AssertStatus(http.StatusInternalServerError)
}

type checkoutConfirmation struct {
	Shipping struct {
		Country string `json:"countryCode"`
	} `json:"shippingAddress"`
	Country string `json:"confirmedCountry"`
}

func (f *checkoutConfirmation) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Shipping.Country).Label("shipping country"),
		rule.Field(&f.Country, rule.Same(&f.Shipping.Country).Message("Choose the same country as :other.")),
	)
}

func TestValidateComparesTheBoundNestedField(t *testing.T) {
	c := validateClient[checkoutConfirmation](t)

	c.PostJSON("/", map[string]any{
		"shippingAddress":  map[string]any{"countryCode": "CA"},
		"confirmedCountry": "US",
	}).AssertInvalidMessage("confirmedCountry", "Choose the same country as shipping country.")
	c.PostJSON("/", map[string]any{
		"shippingAddress":  map[string]any{"countryCode": "CA"},
		"confirmedCountry": "CA",
	}).AssertNoContent()
}

type storeOrderItem struct {
	Quantity uint `json:"quantity"`
}

func (i *storeOrderItem) Rules() validation.Rules {
	return validation.For(i,
		rule.Field(&i.Quantity, rule.Min(1)).
			Label("quantity of item #:position").
			Invalid("Item #:position needs a whole number."),
	)
}

type storeOrder struct {
	Items []storeOrderItem `json:"items"`
}

func TestValueOfTheWrongTypeFailsAsARuleWithTheFormsMessages(t *testing.T) {
	c := validateClient[storeOrder](t)

	c.PostJSON("/", map[string]any{"items": []any{map[string]any{"quantity": 2}, map[string]any{"quantity": "two"}, map[string]any{"quantity": 0}}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{
			"items.1.quantity": {"Item #2 needs a whole number."},
			"items.2.quantity": {"The quantity of item #3 field must be at least 1."},
		})
}

type signUp struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Password string `json:"password"`
	Terms    bool   `json:"terms"`
}

func (f *signUp) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required),
		rule.Field(&f.Email, rule.Required),
		rule.Field(&f.Password, rule.Required),
		rule.Field(&f.Terms, rule.Accepted),
	)
}

func TestTheJSONErrorsFollowTheFormsFields(t *testing.T) {
	c := validateClient[signUp](t)

	for range 5 {
		body := c.PostJSON("/", map[string]any{}).AssertStatus(http.StatusUnprocessableEntity).Body
		at := -1
		for _, field := range []string{"name", "email", "password", "terms"} {
			next := strings.Index(body, `"`+field+`":`)
			if next < at {
				t.Fatalf("the errors aren't in the form's order: %s", body)
			}
			at = next
		}
	}
}

type bigOrder struct {
	ID       int64   `json:"id"`
	Quantity float64 `json:"quantity"`
	Ref      string  `json:"ref"`
}

func (f *bigOrder) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.ID, rule.Required, rule.Integer, rule.Min(1)),
		rule.Field(&f.Quantity, rule.Numeric),
		rule.Field(&f.Ref, rule.In("9007199254740993")),
	)
}

func TestValidateKeepsAJSONIntegerPast2To53Exact(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		order, err := r.Validate[bigOrder]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{"id": order.ID, "quantity": order.Quantity})
	})

	c.PostJSON("/", map[string]any{"id": int64(9007199254740993), "quantity": int64(9007199254740993), "ref": "9007199254740993"}).
		AssertOK().
		AssertJSON(map[string]any{"id": int64(9007199254740993), "quantity": 9007199254740992.0})
}

type Tags []string

type tagPost struct {
	Title string `json:"title"`
	Tags
}

func (f *tagPost) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Tags, rule.Max(2)))
}

func TestAnEmbeddedFieldThatIsntAStructIsNamedByItsType(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[tagPost]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(form.Tags)
	})

	assertRequests(t, c, []requestCase{
		{body: map[string]any{"title": "Go", "Tags": []string{"web", "go"}}, status: http.StatusOK, want: []string{"web", "go"}},
		{body: map[string]any{"title": "Go", "Tags": "web"}, status: http.StatusUnprocessableEntity, path: "errors", want: map[string][]string{"Tags": {"The tags field must be a list."}}},
	})
}

type Paging struct {
	Page    string `json:"page"`
	PerPage int    `json:"per_page"`
}

type searchPosts struct {
	Paging
	Page int `json:"page"`
}

func (f *searchPosts) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Page, rule.Max(100)),
		rule.Field(&f.PerPage, rule.Max(50)),
	)
}

func TestAFieldHidesAnEmbeddedFieldOfTheSameName(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		var form searchPosts
		var err error
		if r.URL.Query().Has("query") {
			form, err = r.Query[searchPosts]()
		} else {
			form, err = r.Validate[searchPosts]()
		}
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{"page": form.Page, "embedded_page": form.Paging.Page, "per_page": form.PerPage})
	}).WithHeader("Accept", "application/json")

	// As in encoding/json, the form's own page hides the embedded one, so
	// the rules measure the int the handler reads, not the string's length.
	c.Post("/", url.Values{"page": {"500"}, "per_page": {"60"}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{
			"page":     {"The page field must not be greater than 100."},
			"per_page": {"The per page field must not be greater than 50."},
		})
	c.Post("/", url.Values{"page": {"7"}, "per_page": {"20"}}).
		AssertOK().
		AssertJSON(map[string]any{"page": 7, "embedded_page": "", "per_page": 20})
	c.Get("/?query=1&page=500&per_page=20").
		AssertOK().
		AssertJSON(map[string]any{"page": 0, "embedded_page": "", "per_page": 20})
}

type editProfileAddress struct {
	City string `json:"city"`
}

func (a *editProfileAddress) Rules() validation.Rules {
	return validation.For(a, rule.Field(&a.City, rule.Required))
}

type editProfile struct {
	Name    validation.Sometimes[string]             `json:"name,omitzero"`
	Bio     validation.Sometimes[*string]            `json:"bio,omitzero"`
	Age     validation.Sometimes[int]                `json:"age,omitzero"`
	Address validation.Sometimes[editProfileAddress] `json:"address,omitzero"`
}

func (f *editProfile) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Name, rule.Required, rule.Max(5)),
		rule.Field(&f.Bio, rule.Max(10)),
		rule.Field(&f.Age, rule.Max(120)),
	)
}

func TestSometimesSkipsTheRulesOfAFieldTheRequestLeavesOut(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[editProfile]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(form)
	})

	c.PatchJSON("/", map[string]any{}).AssertOK().AssertJSON(map[string]any{})
	c.PatchJSON("/", map[string]any{"name": "Tay", "bio": nil}).AssertOK().AssertJSON(map[string]any{"name": "Tay", "bio": nil})

	c.PatchJSON("/", map[string]any{"name": nil, "address": map[string]any{}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.name", []string{"The name field is required."}).
		AssertJSONPath("errors", map[string]any{
			"name":         []any{"The name field is required."},
			"address.city": []any{"The address.city field is required."},
		})

	// A form sends the age as text, which the rules measure as the number
	// the field holds.
	form := c.WithHeader("Accept", "application/json")
	form.Patch("/", url.Values{"age": {"150"}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.age", []string{"The age field must not be greater than 120."})
	form.Patch("/", url.Values{"age": {"old"}}).
		AssertJSONPath("errors.age", []string{"The age field must be an integer."})

	// An int can't hold null, and rules skip null, so a null age would
	// write a 0 that Max never checked.
	c.PatchJSON("/", map[string]any{"age": nil}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string]any{"age": []any{"The age field is required."}})
}

type issueFilters struct {
	Priority string                       `json:"priority"`
	Page     int                          `json:"page"`
	Assignee int64                        `json:"assignee"`
	Search   validation.Sometimes[string] `json:"q,omitzero"`
	Labels   []int64                      `json:"labels"`
}

func (f *issueFilters) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Priority, rule.In("low", "high")),
		rule.Field(&f.Page, rule.Min(1)),
		rule.Field(&f.Search, rule.Max(5)),
	)
}

func TestQueryDropsOptionalInvalidFieldsAndKeepsDefaults(t *testing.T) {
	c := client(t, web.Handler(func(r *web.Request) *web.Response {
		filters := issueFilters{Page: 1}
		if err := r.QueryInto(&filters); err != nil {
			return web.Fail(err)
		}

		return web.JSON(filters)
	}).Through(middleware.TrimStrings{}, middleware.ConvertEmptyStrings{}))

	assertRequests(t, c, []requestCase{
		{query: "/?priority=bogus&page=0&assignee=7&q=bookmarked&labels[]=1&labels[]=urgent", status: http.StatusOK, want: map[string]any{"priority": "", "page": 1, "assignee": 7, "labels": []int{}}},
		{query: "/?priority=high&page=abc&assignee=me&q=bug&labels[]=1&labels[]=2", status: http.StatusOK, want: map[string]any{"priority": "high", "page": 1, "assignee": 0, "q": "bug", "labels": []int{1, 2}}},
		{query: "/?page=", status: http.StatusOK, want: map[string]any{"priority": "", "page": 1, "assignee": 0, "labels": []int{}}},
		{query: "/?page=3", status: http.StatusOK, want: map[string]any{"priority": "", "page": 3, "assignee": 0, "labels": []int{}}},
	})

	// Query ignores the request body completely.
	c.PostJSON("/?priority=high", map[string]any{"priority": "low", "page": 9, "assignee": 42}).
		AssertOK().
		AssertJSON(map[string]any{"priority": "high", "page": 1, "assignee": 0, "labels": []int{}})
}

type oauthCallback struct {
	Code  string `json:"code"`
	State string `json:"state"`
	Page  int    `json:"page"`
}

func (f *oauthCallback) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Code, rule.Required, rule.Max(10)),
		rule.Field(&f.State, rule.Required),
		rule.Field(&f.Page, rule.Min(1)),
	)
}

func TestQueryFailsWith400OnRequiredFields(t *testing.T) {
	handler := web.Handler(func(r *web.Request) *web.Response {
		r.SetSession(session.New("", nil))
		params := oauthCallback{Page: 1}
		if err := r.QueryInto(&params); err != nil {
			return web.Fail(err)
		}

		return web.JSON(params)
	}).Through(middleware.TrimStrings{}, middleware.ConvertEmptyStrings{})

	c := client(t, handler).WithoutRedirects()
	api := c.WithHeader("Accept", "application/json")

	// Missing required query params return 400 JSON with errors for API clients.
	api.Get("/?page=bad").
		AssertStatus(http.StatusBadRequest).
		AssertJSONPath("errors", map[string][]string{
			"code":  {"The code field is required."},
			"state": {"The state field is required."},
		})

	// Rule failure on a required query param keeps the original rule error (not "required").
	api.Get("/?code=waytoolongcode&state=ok&page=0").
		AssertStatus(http.StatusBadRequest).
		AssertJSONPath("errors", map[string][]string{
			"code": {"The code field must not be greater than 10 characters."},
		})

	// Browser requests with a session receive a 400 error page, never a redirect.
	c.Get("/?state=ok").
		AssertStatus(http.StatusBadRequest).
		AssertSee("Bad Request")

	// Valid required params succeed while an invalid optional param falls back to its default.
	api.Get("/?code=abc123&state=xyz&page=0").
		AssertOK().
		AssertJSON(map[string]any{"code": "abc123", "state": "xyz", "page": 1})
}

type dateFilterQuery struct {
	From *date.Date `json:"from"`
	To   *date.Date `json:"to"`
}

func (q *dateFilterQuery) Rules() validation.Rules {
	return validation.For(q,
		rule.Field(&q.To,
			rule.When(q.From != nil, rule.Required),
			rule.After(&q.From),
		),
	)
}

func TestQueryEnforcesConditionalRequiredRules(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		q, err := r.Query[dateFilterQuery]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(q)
	}).WithHeader("Accept", "application/json")

	// Missing `to` when `from` is present fails with 400.
	assertRequests(t, c, []requestCase{
		{query: "/?from=2026-01-10", status: http.StatusBadRequest, path: "errors.to", want: []string{"The to field is required."}},
		// Invalid `to` when `from` is present fails with 400 using the date error.
		{query: "/?from=2026-01-10&to=nope", status: http.StatusBadRequest, path: "errors.to", want: []string{"The to field must be a valid date."}},
		// Invalid `to` when `from` is absent falls back leniently to nil.
		{query: "/?to=nope", status: http.StatusOK, want: map[string]any{"from": nil, "to": nil}},
	})
}

func TestInvalidAnswersAsAFailedValidation(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		return web.Invalid("starts_on", "The arrival date can't be in the past.")
	})

	c.PostJSON("/", map[string]any{"starts_on": "2020-01-01"}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSON(map[string]any{
			"message": "The arrival date can't be in the past.",
			"errors":  map[string]any{"starts_on": []string{"The arrival date can't be in the past."}},
		})
}

type newTicket struct {
	Attachments []*web.Upload `json:"attachments"`
	Replies     []struct {
		Body  string        `json:"body"`
		Files []*web.Upload `json:"files"`
	} `json:"replies"`
}

func (f *newTicket) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Attachments, rule.Max(2), rule.Each(rule.File)),
	)
}

func TestFilesWithIndexedKeysBindInIndexOrder(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[newTicket]()
		if err != nil {
			return web.Fail(err)
		}
		var names []string
		for _, upload := range form.Attachments {
			names = append(names, upload.Name)
		}
		for _, reply := range form.Replies {
			for _, upload := range reply.Files {
				names = append(names, upload.Name)
			}
		}

		return web.Text(strings.Join(names, " "))
	})

	// Inertia sends a list of files with indexed keys by default.
	c.Upload("/", url.Values{"replies[0][body]": {"Here's the log."}},
		webtest.File{Field: "attachments[1]", Name: "b.txt", Content: []byte("b")},
		webtest.File{Field: "attachments[0]", Name: "a.txt", Content: []byte("a")},
		webtest.File{Field: "replies[0][files][0]", Name: "c.txt", Content: []byte("c")},
	).AssertOK().AssertSee("a.txt b.txt c.txt")

	// A list whose items hold only files gets an item for each index.
	c.Upload("/", nil,
		webtest.File{Field: "replies[1][files][0]", Name: "d.txt", Content: []byte("d")},
		webtest.File{Field: "replies[0][files][0]", Name: "c.txt", Content: []byte("c")},
		webtest.File{Field: "replies[1][files][1]", Name: "e.txt", Content: []byte("e")},
	).AssertOK().AssertSee("c.txt d.txt e.txt")

	// ...and the list's rules see every file.
	c.WithHeader("Accept", "application/json").Upload("/", nil,
		webtest.File{Field: "attachments[0]", Name: "a.txt", Content: []byte("a")},
		webtest.File{Field: "attachments[1]", Name: "b.txt", Content: []byte("b")},
		webtest.File{Field: "attachments[2]", Name: "c.txt", Content: []byte("c")},
	).AssertStatus(http.StatusUnprocessableEntity).AssertJSONPath("message", "The attachments field must not have more than 2 items.")
}

func TestBindKeepsFileOnlyItemsInMixedSlices(t *testing.T) {
	type attachment struct {
		File *web.Upload `json:"file"`
	}
	type payload struct {
		Replies []struct {
			Body        string        `json:"body"`
			Files       []*web.Upload `json:"files"`
			Attachments []attachment  `json:"attachments"`
		} `json:"replies"`
	}

	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Bind[payload]()
		if err != nil {
			return web.Fail(err)
		}
		var parts []string
		for i, reply := range form.Replies {
			var names []string
			for _, f := range reply.Files {
				names = append(names, f.Name)
			}
			for _, a := range reply.Attachments {
				if a.File != nil {
					names = append(names, "att:"+a.File.Name)
				}
			}
			parts = append(parts, fmt.Sprintf("%d:%s[%s]", i, reply.Body, strings.Join(names, ",")))
		}

		return web.Text(strings.Join(parts, " "))
	}).WithHeader("Accept", "application/json")

	// Text on index 0 makes nest turn replies into []any; index 1 has only files.
	c.Upload("/", url.Values{"replies[0][body]": {"text"}},
		webtest.File{Field: "replies[1][files][0]", Name: "d.txt", Content: []byte("d")},
		webtest.File{Field: "replies[1][files][1]", Name: "e.txt", Content: []byte("e")},
	).AssertOK().AssertSee("0:text[] 1:[d.txt,e.txt]")

	// Sparse index beyond the text slice length and nested file-only slice inside index 0.
	c.Upload("/", url.Values{"replies[0][body]": {"first"}},
		webtest.File{Field: "replies[0][attachments][0][file]", Name: "a.txt", Content: []byte("a")},
		webtest.File{Field: "replies[2][files][0]", Name: "sparse.txt", Content: []byte("s")},
	).AssertOK().AssertSee("0:first[att:a.txt] 1:[sparse.txt]")

	// A scalar value at replies still fails as a list mismatch.
	c.Upload("/", url.Values{"replies": {"not-a-list"}},
		webtest.File{Field: "replies[1][files][0]", Name: "d.txt", Content: []byte("d")},
	).AssertStatus(http.StatusUnprocessableEntity).AssertJSONPath("errors.replies.0", "The replies field must be a list.")
}

type signUpReply struct {
	Body string `json:"body"`
}

func (r *signUpReply) Rules() validation.Rules {
	return validation.For(r, rule.Field(&r.Body, rule.Max(5)))
}

type signUpWithUploads struct {
	Username string        `json:"username"`
	Tags     []string      `json:"tags"`
	Replies  []signUpReply `json:"replies"`
	Photos   []*web.Upload `json:"photos"`
}

func (f *signUpWithUploads) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Username, rule.NotIn("admin")),
		rule.Field(&f.Tags, rule.Each(rule.NotIn("admin"))),
		rule.Field(&f.Photos, rule.Each(rule.Image)),
	)
}

func TestAnUploadSharesItsPathWithNoOtherInput(t *testing.T) {
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	script := []byte("<?php system($_GET['c']);")
	c := validateClient[signUpWithUploads](t)

	// Validation reads only the body, so a query parameter named avatar
	// cannot collide with or poison an avatar file upload, while a text
	// field inside the same multipart body still fails.
	avatarClient := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[changeAvatar]()
		if err != nil {
			return web.Fail(err)
		}

		return web.Text(form.Avatar.Name)
	}).WithHeader("Accept", "application/json")
	avatarClient.Upload("/?avatar=evil", nil, webtest.File{Field: "avatar", Name: "small.png", Content: []byte("x")}).
		AssertOK().
		AssertSee("small.png")
	avatarClient.Upload("/", url.Values{"avatar": {"evil"}}, webtest.File{Field: "avatar", Name: "small.png", Content: []byte("x")}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{"avatar": {"The avatar field must be a file."}})

	// Validation sees the uploads where text and uploads meet, so binding
	// the text would hand the handler a value no rule checked.
	c.Upload("/", url.Values{"username": {"admin"}}, webtest.File{Field: "username", Name: "a.gif", Content: gif}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{"username": {"The username field must be a string."}})
	c.Upload("/?username=admin", nil, webtest.File{Field: "username", Name: "a.gif", Content: gif}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("username")
	c.Upload("/", url.Values{"username": {"admin"}}, webtest.File{Field: "username[x]", Name: "a.gif", Content: gif}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{"username": {"The username field must be a string."}})
	c.Upload("/", url.Values{"tags[0]": {"admin"}}, webtest.File{Field: "tags[0][x]", Name: "a.gif", Content: gif}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{"tags.0": {"The tags.0 field must be a string."}})
	c.Upload("/", url.Values{"replies[0][body]": {"far too long"}}, webtest.File{Field: "replies[0]", Name: "a.gif", Content: gif}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{"replies": {"The replies field must be a list."}})

	// Uploads beneath another upload's path would replace it where
	// validation looks, while photos still binds the script.
	for _, field := range []string{"photos", "photos[]"} {
		c.Upload("/", nil,
			webtest.File{Field: field, Name: "shell.php", Content: script},
			webtest.File{Field: "photos[0]", Name: "a.gif", Content: gif},
			webtest.File{Field: "photos[2]", Name: "b.gif", Content: gif},
		).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors.photos", []string{"The photos field must be a file."})
	}
}

type changeAvatar struct {
	Avatar *web.Upload `json:"avatar"`
}

func (f *changeAvatar) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Avatar, rule.Max(2)))
}

func TestAFieldForOneUploadTakesOnlyOne(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[changeAvatar]()
		if err != nil {
			return web.Fail(err)
		}

		return web.Text(form.Avatar.Name)
	}).WithHeader("Accept", "application/json")

	// Fields such as avatar, avatar[], and avatar[0] all upload to avatar.
	// Max would count two uploads as two items, while the field bound the
	// first, which is larger than Max allows.
	large := []byte(strings.Repeat("x", 4<<10))
	for _, second := range []string{"avatar", "avatar[]", "avatar[0]"} {
		c.Upload("/", nil,
			webtest.File{Field: "avatar", Name: "large.png", Content: large},
			webtest.File{Field: second, Name: "small.png", Content: []byte("x")},
		).AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{"avatar": {"The avatar field must be a file."}})
	}
	c.Upload("/", nil, webtest.File{Field: "avatar[]", Name: "small.png", Content: []byte("x")}).
		AssertOK().
		AssertSee("small.png")
}

func TestValidateUsesFormFieldAsErrorBag(t *testing.T) {
	var bag string
	k := &web.Kernel{Handler: func(r *web.Request) *web.Response {
		var form struct {
			Name string `json:"name"`
		}
		err := r.BindInto(&form)
		if err != nil {
			if invalid, ok := errors.AsType[*web.InputError](err); ok {
				bag = invalid.Bag
			}
			return web.Fail(err)
		}
		return web.Text("ok")
	}}
	c := webtest.New(t, k)
	c.PostJSON("/", map[string]any{"_form": "item-7", "name": 123}).AssertStatus(http.StatusUnprocessableEntity)
	if bag != "item-7" {
		t.Errorf("InputError.Bag = %q, want %q", bag, "item-7")
	}
}

type tokenID [4]byte

func (id *tokenID) UnmarshalText(text []byte) error {
	if len(text) != 4 {
		return errors.New("bad token")
	}
	copy(id[:], text)

	return nil
}

func TestBindRejectsNonTextValuesForTextUnmarshalers(t *testing.T) {
	type payload struct {
		StartsAt time.Time       `json:"starts_at"`
		On       date.Date       `json:"on"`
		IP       netip.Addr      `json:"ip"`
		Amount   numeric.Decimal `json:"amount"`
		Token    tokenID         `json:"token"`
	}

	c := client(t, func(r *web.Request) *web.Response {
		if _, err := r.Bind[payload](); err != nil {
			return web.Fail(err)
		}

		return web.NoContent()
	})

	for _, bad := range []any{map[string]any{"a": 1}, true, []any{"x"}} {
		c.PostJSON("/", map[string]any{
			"starts_at": bad,
			"on":        bad,
			"ip":        bad,
			"amount":    bad,
			"token":     bad,
		}).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertJSONPath("errors", map[string][]string{
				"starts_at": {"The starts at field must be a valid date."},
				"on":        {"The on field must be a valid date."},
				"ip":        {"The ip field must be a valid IP address."},
				"amount":    {"The amount field must be a number."},
				"token":     {"The token field is invalid."},
			})
	}
}

type appointment struct {
	StartsAt time.Time `json:"starts_at"`
	EndsAt   string    `json:"ends_at"`
	On       date.Date `json:"on"`
}

func (f *appointment) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.EndsAt, rule.DateTime))
}

func TestTimeFieldsUseTheSameFormatAsTheDateTimeRule(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[appointment]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]string{"starts_at": form.StartsAt.UTC().Format(time.RFC3339), "on": form.On.String()})
	})

	assertRequests(t, c, []requestCase{
		{body: map[string]string{"starts_at": "2024-02-29t09:30:00-05:00", "ends_at": "2024-02-29t10:30:00-05:00", "on": "2024-02-29"}, status: http.StatusOK, want: map[string]string{"starts_at": "2024-02-29T14:30:00Z", "on": "2024-02-29"}},
		{body: map[string]string{"starts_at": "2024-02-29T09:30:00+01:60", "ends_at": "2024-02-29T10:30:00+01:60", "on": "0000-02-29"}, status: 422, invalid: []string{"starts_at", "ends_at", "on"}},
	})
}

type dottedMapForm struct {
	Prices map[string]numeric.Decimal `json:"prices"`
	Data   map[string]map[string]int  `json:"data"`
	Docs   map[string]*web.Upload     `json:"docs"`
}

func (f *dottedMapForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Prices, rule.Each(rule.Decimal(2))),
		rule.Field(&f.Data, rule.Each(rule.Each(rule.Min(10)))),
		rule.Field(&f.Docs, rule.Each(rule.Image)),
	)
}

func TestValidatePreservesExactMapKeysWithDotsInJSONAndUploads(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[dottedMapForm]()
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]any{
			"price": form.Prices["item.1"].String(),
		})
	}).WithHeader("Accept", "application/json")

	// Trailing zeros in a JSON decimal under a dotted map key survive numberText tracking.
	c.PostBody("/", "application/json", []byte(`{"prices":{"item.1":1.00}}`)).
		AssertOK().
		AssertJSON(map[string]any{"price": "1.00"})

	// A bind mismatch on data["a.b"]["c"] must not skip validation on data["a"]["b.c"].
	c.PostBody("/", "application/json", []byte(`{"data":{"a.b":{"c":"nope"},"a":{"b.c":3}}}`)).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{
			"data.a.b.c": {
				"The data.a.b.c field must be at least 10.",
				"The data.a.b.c field must be an integer.",
			},
		})

	// A multipart upload under a dotted map key binds and validates at docs["a.b"] instead of splitting into docs["a"]["b"].
	c.Upload("/", nil,
		webtest.File{Field: "docs[a.b]", Name: "note.txt", Content: []byte("plain text")},
	).AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors", map[string][]string{
			"docs.a.b": {"The docs.a.b field must be an image."},
		})

	// A valid PNG upload under a dotted map key binds into form.Docs["a.b"].
	png := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	c2 := client(t, func(r *web.Request) *web.Response {
		form, err := r.Validate[dottedMapForm]()
		if err != nil {
			return web.Fail(err)
		}
		if form.Docs["a.b"] == nil {
			return web.Text("missing")
		}

		return web.Text(form.Docs["a.b"].Name)
	})
	c2.Upload("/", nil,
		webtest.File{Field: "docs[a.b]", Name: "dot.png", Content: png},
	).AssertOK().AssertSee("dot.png")
}

type bypassMember struct {
	Role       string `json:"role"`
	InviteCode string `json:"invite_code"`
}

func (m *bypassMember) Rules() validation.Rules {
	return validation.For(m,
		rule.Field(&m.Role, rule.Required, rule.In("member", "admin")),
		rule.Field(&m.InviteCode, rule.When(m.Role == "admin", rule.Required)),
	)
}

type bypassForm struct {
	Users   map[string]*bypassMember `json:"users"`
	Matrix  map[string][]int         `json:"matrix"`
	Slice   []bypassMember           `json:"slice"`
	Choice  string                   `json:"choice"`
	Choices []any                    `json:"choices"`
	Tags    []any                    `json:"tags"`
}

func (f *bypassForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Matrix, rule.Each(rule.Each(rule.Min(1)))),
		rule.Field(&f.Choice, rule.In("1", "2", "3")),
		rule.Field(&f.Choices, rule.In("empty", "full")),
		rule.Field(&f.Tags, rule.Contains("empty")),
	)
}

func TestValidationBypassPayloads(t *testing.T) {
	c := validateClient[bypassForm](t)

	// Special map keys (dots, asterisks, empty string, backslashes, slashes, tildes,
	// and placeholder names) must all be validated in JSON and form bodies.
	for _, key := range []string{"a.b", "*", "", `\`, `1\`, "a/b", "a~1b", "__dot__", "__asterisk__"} {
		c.PostJSON("/", map[string]any{
			"users": map[string]any{
				key: map[string]any{"role": "admin", "invite_code": ""},
			},
		}).AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("users." + key + ".invite_code")

		if key != "" {
			c.Post("/", url.Values{
				"users[" + key + "][role]":        {"admin"},
				"users[" + key + "][invite_code]": {""},
			}).AssertStatus(http.StatusUnprocessableEntity).
				AssertInvalid("users." + key + ".invite_code")
		}
	}
	// Empty brackets in a form parse as a list, which must be rejected for a map field.
	c.Post("/", url.Values{
		"users[][role]": {"admin"},
	}).AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("users")

	// Backslash keys in a nested matrix must not bypass validation.
	c.PostBody("/", "application/json", []byte(`{"matrix":{"\\":["invalid"],"1\\":["invalid"]}}`)).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid(`matrix.\.0`, `matrix.1\.0`)
	c.PostBody("/", "application/json", []byte(`{"matrix":{"\\":[1],"1\\":[1]}}`)).
		AssertNoContent()

	// Duplicate JSON keys are rejected before validation.
	c.PostBody("/", "application/json", []byte(`{"choice":"1","choice":"evil"}`)).
		AssertStatus(http.StatusBadRequest)

	// Negative or non-canonical numeric object keys cannot bind into slices.
	for _, raw := range []string{
		`{"slice":{"-1":{"role":"admin","invite_code":"ok"}}}`,
		`{"slice":{"00":{"role":"admin","invite_code":"ok"}}}`,
		`{"slice":{"+0":{"role":"admin","invite_code":"ok"}}}`,
	} {
		c.PostBody("/", "application/json", []byte(raw)).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("slice")
	}

	// Loose-comparison bypass payloads against rule.In.
	for _, bad := range []string{" 1", "1 ", "\t1", "1\n", "01", "+1", "1.0", "1e0"} {
		c.PostJSON("/", map[string]any{"choice": bad}).
			AssertStatus(http.StatusUnprocessableEntity).
			AssertInvalid("choice")
	}
	c.PostJSON("/", map[string]any{"choice": "1"}).AssertNoContent()

	// Null and object elements must not match "empty" or "" in In / Contains.
	c.PostBody("/", "application/json", []byte(`{"choices":["full",null]}`)).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("choices")
	c.PostBody("/", "application/json", []byte(`{"tags":[null]}`)).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("tags")
	c.PostBody("/", "application/json", []byte(`{"tags":[{}]}`)).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("tags")
}

type batchGroup struct {
	Items []int `json:"items"`
}

func (g *batchGroup) Rules() validation.Rules {
	return validation.For(g,
		rule.Field(&g.Items, rule.Each(rule.Min(10))),
	)
}

type batchForm struct {
	Groups map[string]batchGroup `json:"groups"`
}

func (f *batchForm) Rules() validation.Rules {
	return validation.For(f)
}

func TestValidationAndBindingCapAccumulatedErrorBytes(t *testing.T) {
	c := validateClient[batchForm](t)
	longKey := strings.Repeat("k", 64<<10)

	// 300 binding failures under a 64 KiB key (~66 KiB body, under the 20 MiB
	// JSON key cap) stay bounded well below 512 KiB instead of inflating to ~39 MB.
	badDecodeItems := make([]string, 300)
	for i := range badDecodeItems {
		badDecodeItems[i] = "not-a-number"
	}
	decodeRes := c.PostJSON("/", map[string]any{
		"groups": map[string]any{
			longKey: map[string]any{"items": badDecodeItems},
		},
	}).AssertStatus(http.StatusUnprocessableEntity)
	if n := len(decodeRes.Body); n >= 512<<10 {
		t.Fatalf("422 bind response too large: %d bytes", n)
	}
	type errorBody struct {
		Errors map[string][]string `json:"errors"`
	}
	decodePayload := decodeRes.JSON[errorBody]()
	if len(decodePayload.Errors) == 0 || len(decodePayload.Errors) >= 10 {
		t.Fatalf("expected 1..9 bounded bind errors, got %d", len(decodePayload.Errors))
	}

	// 300 rule failures under the same 64 KiB key are bounded the same way.
	badRuleItems := make([]int, 300)
	for i := range badRuleItems {
		badRuleItems[i] = 1
	}
	ruleRes := c.PostJSON("/", map[string]any{
		"groups": map[string]any{
			longKey: map[string]any{"items": badRuleItems},
		},
	}).AssertStatus(http.StatusUnprocessableEntity)
	if n := len(ruleRes.Body); n >= 512<<10 {
		t.Fatalf("422 validation response too large: %d bytes", n)
	}
	rulePayload := ruleRes.JSON[errorBody]()
	if len(rulePayload.Errors) == 0 || len(rulePayload.Errors) >= 10 {
		t.Fatalf("expected 1..9 bounded rule errors, got %d", len(rulePayload.Errors))
	}

	// Valid values under the same long key pass cleanly.
	validItems := make([]int, 300)
	for i := range validItems {
		validItems[i] = 10
	}
	c.PostJSON("/", map[string]any{
		"groups": map[string]any{
			longKey: map[string]any{"items": validItems},
		},
	}).AssertNoContent()
}

func TestValidateIntoAndQueryIntoAcceptInlineRules(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		var form struct {
			Name string `json:"name"`
		}
		err := r.ValidateInto(&form,
			rule.Field(&form.Name, rule.Required, rule.Max(10)),
		)
		if err != nil {
			return web.Fail(err)
		}

		return web.Text(form.Name)
	})

	c.PostJSON("/", map[string]any{"name": "Acme"}).AssertOK().AssertSee("Acme")
	c.PostJSON("/", map[string]any{"name": ""}).AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.name.0", "The name field is required.")
	c.PostJSON("/", map[string]any{"name": "WayTooLongTeamName"}).AssertStatus(http.StatusUnprocessableEntity).
		AssertJSONPath("errors.name.0", "The name field must not be greater than 10 characters.")

	bagClient := client(t, func(r *web.Request) *web.Response {
		var form struct {
			Name string `json:"name"`
		}
		if err := r.ValidateInInto("rename", &form, rule.Field(&form.Name, rule.Required)); err != nil {
			if inputErr, ok := errors.AsType[*web.InputError](err); ok {
				return web.Text(inputErr.Bag)
			}
			return web.Fail(err)
		}

		return web.NoContent()
	})
	bagClient.PostJSON("/", map[string]any{}).AssertOK().AssertSee("rename")

	queryClient := client(t, func(r *web.Request) *web.Response {
		params := struct {
			Page   int    `json:"page"`
			Status string `json:"status"`
		}{Page: 1}
		err := r.QueryInto(&params,
			rule.Field(&params.Page, rule.Min(1)),
			rule.Field(&params.Status, rule.Required, rule.In("open", "closed")),
		)
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(params)
	})
	queryClient.GetJSON("/?status=open&page=3").AssertOK().AssertJSON(map[string]any{"page": 3, "status": "open"})
	queryClient.GetJSON("/?status=open&page=0").AssertOK().AssertJSON(map[string]any{"page": 1, "status": "open"})
	queryClient.GetJSON("/").AssertStatus(http.StatusBadRequest).AssertJSONPath("errors.status.0", "The status field is required.")
}

func TestValidateSeesNoFieldsInARequestWithoutABody(t *testing.T) {
	c := client(t, func(r *web.Request) *web.Response {
		var form struct {
			Quantity int    `json:"quantity"`
			Note     string `json:"note"`
		}
		err := r.ValidateInto(&form,
			rule.Field(&form.Quantity, rule.Min(1)),
			rule.Field(&form.Note, rule.Filled),
		)
		if err != nil {
			return web.Fail(err)
		}

		return web.NoContent()
	}).WithHeader("Accept", "application/json")

	// A DELETE without a body reaches the handler with http.NoBody, as
	// net/http serves any request that sends no body.
	c.Delete("/").AssertNoContent()
	c.PostJSON("/", map[string]any{}).AssertNoContent()
	c.PostJSON("/", map[string]any{"quantity": 0, "note": ""}).AssertStatus(http.StatusUnprocessableEntity).
		AssertInvalid("quantity", "note")
}
