package webtest

import (
	"encoding/json/v2"
	"html"
	"regexp"
	"slices"
	"strings"
)

var (
	headElement  = regexp.MustCompile(`(?is)<head\b[^>]*>(.*?)</head>`)
	titleElement = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	headTag      = regexp.MustCompile(`(?is)<(meta|link)\b([^>]*)>`)
	schemaScript = regexp.MustCompile(`(?is)<script\b[^>]*\btype\s*=\s*["']application/ld\+json["'][^>]*>(.*?)</script>`)
	attribute    = regexp.MustCompile(`([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// A metaOrLink is a <meta> or <link> tag, with its attributes.
type metaOrLink struct {
	element    string
	attributes map[string]string
}

// head returns the page's head: the <head> of an HTML response, or the head
// prop of an Inertia visit.
func (res *Response) head() (string, bool) {
	res.t.Helper()

	if res.Header.Get("X-Inertia") != "" {
		page, ok := res.page()
		if !ok {
			return "", false
		}
		tags, _ := page.Props["head"].([]any)
		if tags == nil {
			res.fail("the Inertia page has no head prop")
			return "", false
		}
		var joined strings.Builder
		for _, tag := range tags {
			text, _ := tag.(string)
			joined.WriteString(text)
			joined.WriteByte('\n')
		}

		return joined.String(), true
	}

	if match := headElement.FindStringSubmatch(res.Body); match != nil {
		return match[1], true
	}
	res.fail("the response has no <head>")

	return "", false
}

func headTags(head string) []metaOrLink {
	var tags []metaOrLink
	for _, match := range headTag.FindAllStringSubmatch(head, -1) {
		attrs := map[string]string{}
		for _, pair := range attribute.FindAllStringSubmatch(match[2], -1) {
			attrs[strings.ToLower(pair[1])] = html.UnescapeString(pair[2] + pair[3])
		}
		tags = append(tags, metaOrLink{strings.ToLower(match[1]), attrs})
	}

	return tags
}

func metaContents(head, name string) []string {
	var found []string
	for _, tag := range headTags(head) {
		if tag.element == "meta" && (tag.attributes["name"] == name || tag.attributes["property"] == name) {
			found = append(found, tag.attributes["content"])
		}
	}

	return found
}

func linkHrefs(head, rel string) []string {
	var found []string
	for _, tag := range headTags(head) {
		if tag.element == "link" && tag.attributes["rel"] == rel {
			found = append(found, tag.attributes["href"])
		}
	}

	return found
}

// AssertTitle fails the test unless the page's head contains exactly one
// <title> element with text equal to title, and returns res for chaining. It
// inspects the <head> of an HTML response or the head prop of an Inertia visit.
func (res *Response) AssertTitle(title string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	titles := titleElement.FindAllStringSubmatch(head, -1)
	switch {
	case len(titles) != 1:
		res.fail("the head has %d titles, want one: %q", len(titles), title)
	case html.UnescapeString(titles[0][1]) != title:
		res.fail("the head's title is %q, want %q", html.UnescapeString(titles[0][1]), title)
	}

	return res
}

// AssertMeta fails the test unless the page's head contains a single <meta>
// tag whose name or property equals name and whose content equals content
// (such as "description" or "og:title"), and returns res for chaining.
func (res *Response) AssertMeta(name, content string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	found := metaContents(head, name)
	switch {
	case len(found) == 0:
		res.fail("the head has no <meta> named %q, want %q", name, content)
	case len(found) > 1 || found[0] != content:
		res.fail("the head's <meta> named %q has %q, want %q", name, found, content)
	}

	return res
}

// AssertMetaMissing fails the test if the page's head contains any <meta> tag
// whose name or property equals name (such as "robots"), and returns res for
// chaining.
func (res *Response) AssertMetaMissing(name string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	for _, content := range metaContents(head, name) {
		res.fail("the head has a <meta> named %q with %q, want none", name, content)
	}

	return res
}

// AssertLink fails the test unless the page's head contains a <link> tag with
// matching rel and href attributes (such as "canonical" and
// "https://example.com/posts/1"), and returns res for chaining.
func (res *Response) AssertLink(rel, href string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	if found := linkHrefs(head, rel); !slices.Contains(found, href) {
		res.fail("the head has no <link rel=%q> to %q; its links with that rel go to %q", rel, href, found)
	}

	return res
}

// AssertLinkMissing fails the test if the page's head contains any <link> tag
// with the given rel attribute, and returns res for chaining.
func (res *Response) AssertLinkMissing(rel string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	for _, href := range linkHrefs(head, rel) {
		res.fail("the head has a <link rel=%q> to %q, want none", rel, href)
	}

	return res
}

// AssertSchema fails the test unless the page's head contains a JSON-LD
// <script type="application/ld+json"> block whose @type equals schemaType
// (such as "Product"), and returns res for chaining.
func (res *Response) AssertSchema(schemaType string) *Response {
	res.t.Helper()

	head, ok := res.head()
	if !ok {
		return res
	}
	var types []string
	for _, match := range schemaScript.FindAllStringSubmatch(head, -1) {
		var schema struct {
			Type string `json:"@type"`
		}
		if json.Unmarshal([]byte(match[1]), &schema) == nil {
			types = append(types, schema.Type)
		}
	}
	if !slices.Contains(types, schemaType) {
		res.fail("the head has no %s schema; its schemas are of the types %q", schemaType, types)
	}

	return res
}
