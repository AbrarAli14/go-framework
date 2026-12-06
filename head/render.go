package head

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/internal/reason"
)

// Page describes the application and request URL context used when rendering
// head tags.
type Page struct {
	// Name is the application name appended by the default title template.
	Name string
	// Root is the application's base URL, such as "https://example.com", used to
	// resolve relative paths in images, links, and canonical URLs.
	Root string
	// URL is the current request URL, read when rendering a [CurrentURL]
	// canonical link.
	URL *url.URL
}

// Render returns the resolved <head> tags for the request carried by ctx as a
// newline-separated HTML string. Any [Head] values passed in above are layered
// on top of route and handler metadata. View templates call Render through the
// head helper, and custom responses may call it directly.
//
// Render returns an error if the title template does not contain "%s" exactly
// once or if a [Schema] has an empty @type, does not marshal as a JSON object,
// or contains a null or empty value. It panics if ctx does not belong to a
// request handled by Laravel.
func Render(ctx context.Context, above ...Head) (string, error) {
	tags, err := from(ctx, "Render").tags(above)
	if err != nil {
		return "", err
	}

	rendered := make([]string, len(tags))
	for i, t := range tags {
		rendered[i] = "<" + t.element + t.rest
	}

	return strings.Join(rendered, "\n"), nil
}

// Tags returns the resolved <head> tags as individual HTML strings, each tagged
// with a data-inertia attribute so Inertia's client can reconcile head updates
// across visits.
//
// Tags returns an error under the same conditions as [Render] and panics if ctx
// does not belong to a request handled by Laravel.
func Tags(ctx context.Context) ([]string, error) {
	tags, err := from(ctx, "Tags").tags(nil)
	if err != nil {
		return nil, err
	}

	keyed := make([]string, len(tags))
	for i, t := range tags {
		keyed[i] = "<" + t.element + ` data-inertia="` + escape(t.key) + `"` + t.rest
	}

	return keyed, nil
}

// A tag is one element of the head: its name, the rest of its markup, and
// the key that identifies it among the head's tags.
type tag struct {
	key     string
	element string
	rest    string
}

func (st *state) tags(above []Head) ([]tag, error) {
	st.mu.Lock()
	var own Head
	if st.merged != nil {
		own = *st.merged
	}
	status := st.status
	st.mu.Unlock()

	for _, h := range above {
		own = overlay(own, h)
	}
	var failure Head
	if status != 0 {
		failure = Head{Title: reason.Phrase(status)}
		if st.config.Errors != nil {
			failure = overlay(failure, st.config.Errors(status))
		}
	}
	defaults, page := st.config.Defaults, st.page
	h := overlay(overlay(defaults, own), failure)

	template := cmp.Or(h.TitleTemplate, "%s · "+page.Name)
	if strings.Count(template, "%s") != 1 {
		return nil, fmt.Errorf("head: the title template %q must hold %%s once", template)
	}
	title := cmp.Or(defaults.Title, page.Name)
	if own.Title != "" || failure.Title != "" {
		title = strings.Replace(template, "%s", h.Title, 1)
	}

	canonical := h.Canonical
	if status != 0 {
		canonical = failure.Canonical
	}

	b := builder{entries: h.Meta, root: page.Root}
	b.add(tag{"title", "title", ">" + escape(title) + "</title>"})
	b.meta("description", h.Description)
	if canonical != nil {
		b.link(Link{Rel: "canonical", Href: canonical.href(page)}, "canonical")
	}
	b.meta("robots", h.Robots)
	b.themeColors(h.ThemeColors)
	b.icons(h.Icons)
	if h.Manifest != "" {
		b.add(tag{"manifest", "link", attributes("rel", "manifest", "href", h.Manifest) + ">"})
	}
	for _, origin := range h.Preconnect {
		if origin == "" {
			continue
		}
		b.add(tag{preconnectKey(origin), "link", attributes("rel", "preconnect", "href", origin) + ">"})
	}
	b.preloads(h.Preloads)
	b.feeds(h.Feeds)
	b.openGraph(h, title)
	b.twitter(h, title)
	for _, name := range slices.Sorted(maps.Keys(h.Meta)) {
		b.meta(name, "")
	}
	for _, link := range h.Links {
		b.link(link, link.key())
	}
	for _, schema := range h.Schemas {
		document, err := jsonLD(schema)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(document)
		b.add(tag{"schema:" + hex.EncodeToString(sum[:8]), "script", ` type="application/ld+json">` + string(document) + "</script>"})
	}

	return b.tags, nil
}

func (b *builder) openGraph(h Head, title string) {
	if h.Type == "" && h.SiteName == "" && len(h.Images) == 0 && !b.hasMeta("og:") {
		return
	}

	b.meta("og:type", h.Type)
	b.meta("og:site_name", h.SiteName)
	b.meta("og:title", title)
	b.meta("og:description", h.Description)
	if b.entries["og:image"] != "" {
		b.meta("og:image", "")
		return
	}
	for i, image := range h.Images {
		key := "og:image:" + strconv.Itoa(i)
		b.add(tag{key, "meta", attributes("property", "og:image", "content", b.absolute(image.URL)) + ">"})
		b.extra(key+":alt", "og:image:alt", image.Alt)
		if image.Width > 0 && image.Height > 0 {
			b.extra(key+":width", "og:image:width", strconv.Itoa(image.Width))
			b.extra(key+":height", "og:image:height", strconv.Itoa(image.Height))
		}
	}
}

// twitter adds the Twitter card's tags, when the head has one, falling back
// to the Open Graph title, description, and image.
func (b *builder) twitter(h Head, title string) {
	if h.TwitterCard == "" && !b.hasMeta("twitter:") {
		return
	}

	b.meta("twitter:card", h.TwitterCard)
	b.meta("twitter:title", b.value("og:title", title))
	b.meta("twitter:description", b.value("og:description", h.Description))
	if image := b.entries["og:image"]; image != "" {
		b.meta("twitter:image", image)
		b.meta("twitter:image:alt", b.entries["og:image:alt"])
	} else if len(h.Images) > 0 {
		b.meta("twitter:image", b.absolute(h.Images[0].URL))
		b.meta("twitter:image:alt", h.Images[0].Alt)
	}
}

func (c *Canonical) href(page Page) string {
	if c.url != "" {
		return absolute(page.Root, c.url)
	}
	if page.URL == nil {
		return page.Root
	}

	query := page.URL.Query()
	var kept []string
	for _, name := range c.keep {
		for _, value := range query[name] {
			kept = append(kept, url.QueryEscape(name)+"="+url.QueryEscape(value))
		}
	}
	href := page.Root + page.URL.EscapedPath()
	if len(kept) > 0 {
		href += "?" + strings.Join(kept, "&")
	}

	return href
}

// builder collects a head's tags, once each.
type builder struct {
	tags    []tag
	entries map[string]string
	root    string
}

func (b *builder) add(t tag) {
	if !slices.ContainsFunc(b.tags, func(added tag) bool { return added.key == t.key }) {
		b.tags = append(b.tags, t)
	}
}

func (b *builder) value(name, fallback string) string {
	return cmp.Or(b.entries[name], fallback)
}

func (b *builder) hasMeta(prefix string) bool {
	for name := range b.entries {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}

	return false
}

// meta adds the <meta> tag with the name, whose content is the Meta entry
// with the name, or else fallback. A tag without content is left out.
func (b *builder) meta(name, fallback string) {
	b.extra(name, name, b.value(name, fallback))
}

func (b *builder) extra(key, name, content string) {
	if content == "" {
		return
	}

	attribute := "name"
	if property(name) {
		attribute = "property"
	}
	b.add(tag{key, "meta", attributes(attribute, name, "content", content) + ">"})
}

func (b *builder) themeColors(colors []ThemeColor) {
	for _, tc := range colors {
		if tc.Media == "" {
			b.meta("theme-color", tc.Color)
			continue
		}
		if tc.Color == "" {
			continue
		}
		b.add(tag{tc.key(), "meta", attributes("name", "theme-color", "content", tc.Color, "media", tc.Media) + ">"})
	}
}

func (b *builder) icons(icons []Icon) {
	for _, icon := range icons {
		if icon.Href == "" {
			continue
		}
		attrs := attributes("rel", icon.rel(), "href", icon.Href, "type", icon.Type, "sizes", icon.Sizes, "media", icon.Media)
		b.add(tag{icon.key(), "link", attrs + ">"})
	}
}

func (b *builder) preloads(preloads []Preload) {
	for _, p := range preloads {
		if p.Href == "" || p.As == "" {
			continue
		}
		attrs := attributes("rel", "preload", "href", p.Href, "as", p.As, "type", p.Type, "crossorigin", p.CrossOrigin)
		if p.CrossOrigin == "" && p.As == "font" {
			attrs += " crossorigin"
		}
		attrs += attributes("media", p.Media)
		b.add(tag{p.key(), "link", attrs + ">"})
	}
}

func (b *builder) feeds(feeds []Feed) {
	for _, f := range feeds {
		if f.Href == "" || f.Type == "" {
			continue
		}
		attrs := attributes("rel", "alternate", "type", f.Type, "title", f.Title, "href", f.Href)
		b.add(tag{f.key(), "link", attrs + ">"})
	}
}

func (b *builder) link(link Link, key string) {
	attrs := attributes(
		"rel", link.Rel,
		"href", b.absolute(link.Href),
		"hreflang", link.Hreflang,
		"type", link.Type,
		"sizes", link.Sizes,
		"as", link.As,
		"media", link.Media,
		"title", link.Title,
		"crossorigin", link.CrossOrigin,
	)
	b.add(tag{key, "link", attrs + ">"})
}

// The keys identify a head's tags, both to Inertia's client and when a
// higher layer's item replaces a lower one's.

func (tc ThemeColor) key() string {
	if tc.Media == "" {
		return "theme-color"
	}

	return "theme-color:" + tc.Media
}

func (i Icon) key() string {
	return "icon:" + i.rel() + ":" + i.Href + ":" + i.Sizes + ":" + i.Media
}

func (i Icon) rel() string {
	return cmp.Or(i.Rel, "icon")
}

func preconnectKey(origin string) string {
	return "preconnect:" + origin
}

func (p Preload) key() string {
	return "preload:" + p.As + ":" + p.Href
}

func (f Feed) key() string {
	return "feed:" + f.Type + ":" + f.Href
}

// key identifies a link by its language, or for a link of which a page has
// one, such as rel="next", by its rel alone.
func (l Link) key() string {
	if l.Hreflang != "" || l.Rel == "prev" || l.Rel == "next" || l.Rel == "canonical" || l.Rel == "manifest" {
		return "link:" + l.Rel + ":" + l.Hreflang
	}

	return "link:" + l.Rel + ":" + l.Href + ":" + l.Type + ":" + l.Sizes + ":" + l.Media
}

func (b *builder) absolute(path string) string {
	return absolute(b.root, path)
}

func absolute(root, path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "//") || root == "" {
		return path
	}

	return strings.TrimRight(root, "/") + "/" + strings.TrimLeft(path, "/")
}

// property reports whether a <meta> tag's name is an Open Graph property,
// which renders with property rather than name.
func property(name string) bool {
	return slices.ContainsFunc([]string{"og:", "article:", "book:", "profile:", "music:", "video:", "fb:"}, func(prefix string) bool {
		return strings.HasPrefix(name, prefix)
	})
}

// attributes renders names and non-empty values in pairs as HTML attributes,
// each with a leading space.
func attributes(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			continue
		}
		b.WriteString(" " + pairs[i] + `="` + escape(pairs[i+1]) + `"`)
	}

	return b.String()
}

// jsonLD returns schema's JSON-LD document, with its @context and @type
// first, escaped to sit inside a <script> element.
func jsonLD(schema Schema) ([]byte, error) {
	kind := schema.SchemaType()
	if strings.TrimSpace(kind) == "" {
		return nil, fmt.Errorf("head: a %T schema has an empty @type", schema)
	}

	encoded, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("head: the %s schema can't encode as JSON: %w", kind, err)
	}
	var properties map[string]jsontext.Value
	if err := json.Unmarshal(encoded, &properties); err != nil || properties == nil {
		return nil, fmt.Errorf("head: the %s schema doesn't encode as a JSON object", kind)
	}

	var document any
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, err
	}
	if path, problem := empty(document, ""); problem != "" {
		return nil, fmt.Errorf("head: the %s schema has %s at %s: leave the field out instead", kind, problem, path)
	}

	// Deterministic sorts the keys, which puts @context and @type first.
	properties["@context"] = jsontext.Value(`"https://schema.org"`)
	properties["@type"], _ = json.Marshal(kind)
	out, err := json.Marshal(properties, json.Deterministic(true), jsontext.EscapeForHTML(true))
	if err != nil {
		return nil, err
	}

	return bytes.TrimSpace(out), nil
}

// empty returns the path of the first null or empty value in a decoded
// JSON document, depth first, and what it holds.
func empty(value any, path string) (string, string) {
	at := func(segment string) string {
		if path == "" {
			return segment
		}
		return path + "." + segment
	}

	switch value := value.(type) {
	case nil:
		return path, "a null value"
	case string:
		if value == "" {
			return path, "an empty string"
		}
	case []any:
		if len(value) == 0 {
			return path, "an empty list"
		}
		for i, item := range value {
			if p, problem := empty(item, path+"["+strconv.Itoa(i)+"]"); problem != "" {
				return p, problem
			}
		}
	case map[string]any:
		if len(value) == 0 {
			return path, "an empty object"
		}
		for _, key := range slices.Sorted(maps.Keys(value)) {
			if p, problem := empty(value[key], at(key)); problem != "" {
				return p, problem
			}
		}
	}

	return "", ""
}

// escape encodes HTML special characters in head markup using &#039; for
// apostrophes rather than html.EscapeString's &#39;.
var escape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#039;").Replace
