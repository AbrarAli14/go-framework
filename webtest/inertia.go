package webtest

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/config"
	"go.laravel.com/internal/dot"
)

// An inertiaPage is the page object an Inertia response carries.
type inertiaPage struct {
	Component           string              `json:"component"`
	Props               map[string]any      `json:"props"`
	URL                 string              `json:"url"`
	Version             string              `json:"version"`
	DeferredProps       map[string][]string `json:"deferredProps"`
	PreserveBigIntegers bool                `json:"preserveBigIntegers"`
	Flash               map[string]any      `json:"flash"`
}

// pageScript matches the script element that holds a full visit's page. As
// the Inertia client does, it finds the element by its data-page attribute,
// whatever the element's other attributes and their order.
var pageScript = regexp.MustCompile(`(?is)<script\s(?:[^>]*\s)?data-page(?:[\s=][^>]*)?>(.*?)</script>`)

// page returns the Inertia page the response carries: the JSON body of an
// Inertia visit, or the page in a full visit's HTML.
func (res *Response) page() (*inertiaPage, bool) {
	res.t.Helper()

	body := res.Body
	if res.Header.Get("X-Inertia") == "" {
		match := pageScript.FindStringSubmatch(body)
		if match == nil {
			res.fail("the response isn't an Inertia page")
			return nil, false
		}
		body = match[1]
	}

	var page inertiaPage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		res.fail("the response's Inertia page isn't valid JSON: %v", err)
		return nil, false
	}
	if page.PreserveBigIntegers {
		page.Props = reviveBigIntMap(page.Props)
		page.Flash = reviveBigIntMap(page.Flash)
	}

	return &page, true
}

// pageExtensions are the extensions of the page components that Inertia's
// clients render.
var pageExtensions = []string{".tsx", ".jsx", ".ts", ".js", ".vue", ".svelte"}

// AssertInertia fails the test unless the response is an Inertia page for
// component (such as "Users/Show"), and returns res for chaining. When the
// application has a resources/js/pages directory, AssertInertia also verifies
// that a matching component file exists there (such as Users/Show.tsx) so
// misspelled component names fail the test.
func (res *Response) AssertInertia(component string) *Response {
	res.t.Helper()

	page, ok := res.page()
	if !ok {
		return res
	}
	if page.Component != component {
		res.fail("the Inertia page is %q, want %q", page.Component, component)
		return res
	}

	if res.Request == nil {
		return res
	}
	pages := filepath.Join(config.From(res.Request).App.BasePath, "resources", "js", "pages")
	if info, err := os.Stat(pages); err != nil || !info.IsDir() {
		return res
	}
	if !slices.ContainsFunc(pageExtensions, func(extension string) bool {
		info, err := os.Stat(filepath.Join(pages, filepath.FromSlash(component)+extension))
		return err == nil && !info.IsDir()
	}) {
		res.fail("the Inertia page %q has no file in %s, such as %s.tsx", component, pages, component)
	}

	return res
}

// AssertProp fails the test unless the Inertia page has a prop at dot path
// (such as "user.name") equal to want after normalizing want through JSON
// encoding, and returns res for chaining. On pages with PreserveBigIntegers
// enabled, preserved big integers compare as exact integers rather than raw
// {"$bigint": ...} markers.
func (res *Response) AssertProp(path string, want any) *Response {
	res.t.Helper()

	if page, ok := res.page(); ok {
		res.assertAt("prop", page.Props, path, want, page.PreserveBigIntegers)
	}

	return res
}

// AssertInertiaMatches inspects the Inertia page's props with a fluent
// [*JSON] assertion callback (just as [Response.AssertJSONMatches] inspects a
// JSON body), and returns res for chaining:
//
//	client.Get("/users").AssertInertia("Users/Index").AssertInertiaMatches(func(props *webtest.JSON) {
//		props.Count("users", 3).
//			First("users", func(user *webtest.JSON) { user.Equals("name", "Taylor").Missing("password").Etc() })
//	})
//
// Top-level props may be left unchecked so shared props and errors do not need
// to be listed, while callbacks passed to [JSON.Scope], [JSON.First], and
// [JSON.Each] must check every key of their value or call [JSON.Etc].
func (res *Response) AssertInertiaMatches(assert func(props *JSON)) *Response {
	res.t.Helper()

	if page, ok := res.page(); ok {
		res.matches(page.Props, "the Inertia page's props", assert, true, page.PreserveBigIntegers)
	}

	return res
}

// AssertFlash fails the test unless the Inertia page carries flash data (set
// via inertia.Flash) at dot path (such as "toast") equal to want after
// normalizing want through JSON encoding, and returns res for chaining.
func (res *Response) AssertFlash(path string, want any) *Response {
	res.t.Helper()

	if page, ok := res.page(); ok {
		res.assertAt("flash data", page.Flash, path, want, page.PreserveBigIntegers)
	}

	return res
}

// AssertFlashMissing fails the test if the Inertia page carries flash data at
// dot path, and returns res for chaining.
func (res *Response) AssertFlashMissing(path string) *Response {
	res.t.Helper()

	if page, ok := res.page(); ok {
		res.assertMissingAt("flash data", page.Flash, path)
	}

	return res
}

// assertAt checks the value at a dot path in the page's props or flash
// data.
func (res *Response) assertAt(kind string, values map[string]any, path string, want any, preserveBigInts bool) {
	res.t.Helper()

	got, found := dot.Get(values, path)
	if !found {
		res.fail("the Inertia page has no %s %q, only %v", kind, path, values)
		return
	}
	if diff := cmp.Diff(normalizeFor(res.t, want, preserveBigInts), got); diff != "" {
		res.fail("Inertia %s %q differs (-want +got):\n%s", kind, path, diff)
	}
}

// assertMissingAt checks that there's no value at a dot path in the page's
// props or flash data.
func (res *Response) assertMissingAt(kind string, values map[string]any, path string) {
	res.t.Helper()

	if got, found := dot.Get(values, path); found {
		res.fail("the Inertia page has the %s %v at %q, want nothing", kind, got, path)
	}
}

// Prop decodes the Inertia page's prop at dot path as T, similar to
// [Response.JSON]. Use it when the test needs a prop value for a later step,
// such as a URL to visit:
//
//	link := client.Get("/events/7").Prop[string]("inviteLink")
//
// Prop stops the test immediately if the response is not an Inertia page, the
// prop is missing, or decoding as T fails.
func (res *Response) Prop[T any](path string) T {
	res.t.Helper()

	var value T
	res.decodeAt("prop", res.mustPage().Props, path, &value)

	return value
}

// Flash decodes the Inertia page's flash data (set via inertia.Flash) at dot
// path as T, similar to [Response.Prop]. Use it when the test needs a flashed
// value such as a one-time API token:
//
//	token := client.Post("/profile/token", nil).Flash[string]("token")
//
// Flash stops the test immediately if the response is not an Inertia page, the
// flash key is missing, or decoding as T fails.
func (res *Response) Flash[T any](path string) T {
	res.t.Helper()

	var value T
	res.decodeAt("flash data", res.mustPage().Flash, path, &value)

	return value
}

// decodeAt decodes the value at a dot path in the page's props or flash
// data into dst, and stops the test when there's none or it doesn't fit.
func (res *Response) decodeAt(kind string, values map[string]any, path string, dst any) {
	res.t.Helper()

	value, found := dot.Get(values, path)
	if !found {
		res.fail("the Inertia page has no %s %q; it has %v", kind, path, values)
		res.t.FailNow()
	}

	encoded, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(encoded, dst)
	}
	if err != nil {
		res.fail("Inertia %s %q doesn't decode into %T: %v", kind, path, dst, err)
		res.t.FailNow()
	}
}

// AssertPropMissing fails the test if the Inertia page has a prop at dot path
// (such as a deferred prop on the initial visit), and returns res for
// chaining.
func (res *Response) AssertPropMissing(path string) *Response {
	res.t.Helper()

	if page, ok := res.page(); ok {
		res.assertMissingAt("prop", page.Props, path)
	}

	return res
}

// AssertDeferred fails the test unless every prop in props is listed in the
// Inertia page's deferred props (configured with inertia.Defer), and returns
// res for chaining.
func (res *Response) AssertDeferred(props ...string) *Response {
	res.t.Helper()

	page, ok := res.page()
	if !ok {
		return res
	}
	if missing := notIn(props, slices.Concat(slices.Collect(maps.Values(page.DeferredProps))...)); len(missing) > 0 {
		res.fail("the Inertia page doesn't defer %q; it defers %v", missing, page.DeferredProps)
	}

	return res
}

// AssertDeferredIn fails the test unless every prop in props is deferred in
// the named Inertia deferred group, and returns res for chaining:
//
//	client.Get("/dashboard").AssertDeferredIn("sidebar", "teams", "projects")
func (res *Response) AssertDeferredIn(group string, props ...string) *Response {
	res.t.Helper()

	page, ok := res.page()
	if !ok {
		return res
	}
	if missing := notIn(props, page.DeferredProps[group]); len(missing) > 0 {
		res.fail("the Inertia page doesn't defer %q in the group %q; it defers %v", missing, group, page.DeferredProps)
	}

	return res
}

// notIn returns the props that deferred doesn't list.
func notIn(props, deferred []string) []string {
	var missing []string
	for _, prop := range props {
		if !slices.Contains(deferred, prop) {
			missing = append(missing, prop)
		}
	}

	return missing
}

// ReloadOnly sends an Inertia partial reload request asking only for props
// (via X-Inertia-Partial-Data) and returns the new [*Response]:
//
//	client.Get("/users/1").AssertDeferred("activity").
//		ReloadOnly("activity").AssertProp("activity.0.title", "Signed in")
//
// It stops the test immediately if res is not an Inertia page.
func (res *Response) ReloadOnly(props ...string) *Response {
	res.t.Helper()

	return res.reload("X-Inertia-Partial-Data", props)
}

// ReloadExcept sends an Inertia partial reload request excluding props (via
// X-Inertia-Partial-Except) and returns the new [*Response]. It stops the test
// immediately if res is not an Inertia page.
func (res *Response) ReloadExcept(props ...string) *Response {
	res.t.Helper()

	return res.reload("X-Inertia-Partial-Except", props)
}

// Reload sends a full Inertia visit to the current page's URL and returns the
// new [*Response]:
//
//	client.Get("/dashboard").AssertProp("visits", 1).Reload().AssertProp("visits", 2)
//
// It stops the test immediately if res is not an Inertia page.
func (res *Response) Reload() *Response {
	res.t.Helper()

	return res.reload("", nil)
}

// LoadDeferredProps sends an Inertia partial reload request for every deferred
// prop declared on the page and returns the new [*Response]:
//
//	client.Get("/dashboard").AssertPropMissing("stats").
//		LoadDeferredProps().AssertProp("stats.visits", 42)
//
// It stops the test immediately if res is not an Inertia page.
func (res *Response) LoadDeferredProps() *Response {
	res.t.Helper()

	return res.LoadDeferredGroups(slices.Sorted(maps.Keys(res.mustPage().DeferredProps))...)
}

// LoadDeferredGroups sends an Inertia partial reload request for the props in
// the named deferred groups and returns the new [*Response]:
//
//	client.Get("/dashboard").LoadDeferredGroups("sidebar").AssertProp("teams.0.name", "Laravel")
//
// It stops the test immediately if res is not an Inertia page or if any group
// is not declared on the page.
func (res *Response) LoadDeferredGroups(groups ...string) *Response {
	res.t.Helper()

	page := res.mustPage()
	var props []string
	for _, group := range groups {
		deferred, ok := page.DeferredProps[group]
		if !ok {
			res.fail("the Inertia page defers no group named %q; it defers %v", group, page.DeferredProps)
			res.t.FailNow()
		}
		props = append(props, deferred...)
	}

	return res.reload("X-Inertia-Partial-Data", props)
}

// mustPage returns the Inertia page the response carries, and stops the test
// when there's none.
func (res *Response) mustPage() *inertiaPage {
	res.t.Helper()

	page, ok := res.page()
	if !ok {
		res.t.FailNow()
	}

	return page
}

// reload visits the response's Inertia page again. With a header and
// props, it's the partial reload that asks for the props by that header.
func (res *Response) reload(header string, props []string) *Response {
	res.t.Helper()

	page := res.mustPage()
	target, err := res.url.Parse(page.URL)
	if err != nil {
		res.fail("the Inertia page's URL isn't a URL: %v", err)
		res.t.FailNow()
	}
	request := httptest.NewRequest(http.MethodGet, target.String(), nil)
	request.RequestURI = target.RequestURI()
	request.Header.Set("X-Inertia", "true")
	request.Header.Set("X-Inertia-Version", page.Version)
	if header != "" && len(props) > 0 {
		request.Header.Set("X-Inertia-Partial-Component", page.Component)
		request.Header.Set(header, strings.Join(props, ","))
	}

	return res.client.Do(request)
}

// maxSafeInteger is the largest integer JavaScript holds exactly, 2^53-1.
const maxSafeInteger = "9007199254740991"

// bigInt is a JSON integer beyond JavaScript's safe range, kept as its exact
// decimal digits so comparisons and decoding do not lose precision to float64.
type bigInt string

func (b bigInt) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteValue(jsontext.Value(b))
}

func reviveBigIntMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for k, v := range values {
		out[k] = reviveBigInts(v)
	}

	return out
}

func reviveBigInts(value any) any {
	switch value := value.(type) {
	case map[string]any:
		if len(value) == 1 {
			if raw, ok := value["$bigint"].(string); ok && isJSONInteger(raw) {
				if unsafeInteger(raw) {
					return bigInt(raw)
				}
				if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
					return float64(n)
				}
			}
		}
		return reviveBigIntMap(value)
	case []any:
		out := make([]any, len(value))
		for i, v := range value {
			out[i] = reviveBigInts(v)
		}
		return out
	}

	return value
}

// isJSONInteger reports whether s is written as a JSON integer.
func isJSONInteger(s string) bool {
	digits := strings.TrimPrefix(s, "-")
	if len(digits) == 0 || (len(digits) > 1 && digits[0] == '0') {
		return false
	}

	return !strings.ContainsFunc(digits, func(c rune) bool { return c < '0' || c > '9' })
}

// unsafeInteger reports whether number is a JSON integer beyond
// JavaScript's safe range.
func unsafeInteger(number string) bool {
	digits := strings.TrimPrefix(number, "-")

	return isJSONInteger(number) &&
		(len(digits) > len(maxSafeInteger) || len(digits) == len(maxSafeInteger) && digits > maxSafeInteger)
}

func unmarshalWithBigInts(data []byte) (any, error) {
	return decodeJSONValue(jsontext.NewDecoder(bytes.NewReader(data)))
}

func decodeJSONValue(dec *jsontext.Decoder) (any, error) {
	switch dec.PeekKind() {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for dec.PeekKind() != '}' {
			key, err := dec.ReadToken()
			if err != nil {
				return nil, err
			}
			name := key.String()
			val, err := decodeJSONValue(dec)
			if err != nil {
				return nil, err
			}
			m[name] = val
		}
		_, err := dec.ReadToken()
		return m, err
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		items := []any{}
		for dec.PeekKind() != ']' {
			val, err := decodeJSONValue(dec)
			if err != nil {
				return nil, err
			}
			items = append(items, val)
		}
		_, err := dec.ReadToken()
		return items, err
	default:
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		switch tok.Kind() {
		case 'n':
			return nil, nil
		case 't', 'f':
			return tok.Bool(), nil
		case '"':
			return tok.String(), nil
		case '0':
			if raw := tok.String(); unsafeInteger(raw) {
				return bigInt(raw), nil
			}
			return tok.Float()
		default:
			return nil, fmt.Errorf("unexpected JSON token %v", tok.Kind())
		}
	}
}
