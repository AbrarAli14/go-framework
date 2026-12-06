// Package head manages the tags rendered inside a page's <head> element,
// including the title, meta description, canonical link, robots directives,
// Open Graph tags, Twitter cards, and JSON-LD structured data. Because
// crawlers read only the initial HTML response, Laravel renders these tags on
// the server for both views and Inertia pages.
//
// Each page's head is built in layers. The application [Config] sets defaults,
// routes and route groups add their own metadata, and handlers call [Merge] to
// supply request-specific values:
//
//	func Show(r *web.Request) *web.Response {
//		post, err := model.FromRoute[models.Post](r, "post")
//		if err != nil {
//			return web.Fail(err)
//		}
//
//		head.Merge(r, head.Head{Title: post.Title, Description: post.Excerpt})
//
//		return web.View(views.PostsShow(post))
//	}
//
// Layouts render the accumulated tags through the head template helper
// ({{head}}), and Inertia root views receive them through the page's Head
// field. Call [Render] or [Tags] directly when building a custom response.
package head

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
)

// Head holds metadata for a page's <head> element at any layer: application
// defaults, route or group metadata, handler overrides, or error pages. Any
// field left at its zero value preserves the value from lower layers.
type Head struct {
	// Title is the page's <title>. It is formatted with TitleTemplate, such as
	// "About · Laravel", except in Config.Defaults where it renders verbatim
	// and replaces the application name on pages that set no title.
	Title string
	// TitleTemplate formats non-default titles, where %s stands for Title, such
	// as "%s | Laravel News". It must contain %s exactly once. The highest layer
	// with a non-empty template wins, defaulting to "%s · " followed by the
	// application name. Set "%s" to render titles without a suffix.
	TitleTemplate string
	// Description sets <meta name="description">. Open Graph and Twitter
	// descriptions fall back to it when not overridden.
	Description string
	// Canonical sets the page's canonical <link>, created with [CurrentURL] or
	// [CanonicalURL].
	Canonical *Canonical
	// Robots sets <meta name="robots">, such as "noindex, nofollow".
	Robots string
	// Type sets og:type, such as "website" or "article".
	Type string
	// SiteName sets og:site_name.
	SiteName string
	// Images sets the Open Graph images. A non-empty slice replaces images from
	// lower layers, and Twitter falls back to the first image.
	Images []Image
	// TwitterCard sets twitter:card, such as "summary" or "summary_large_image".
	// When set, Twitter title, description, and image tags fall back to the
	// corresponding Open Graph values.
	TwitterCard string
	// ThemeColors sets <meta name="theme-color"> tags, optionally scoped to a
	// media query such as [Light] or [Dark]. A higher layer entry with the same
	// Media replaces the lower layer's entry.
	ThemeColors []ThemeColor
	// Icons sets favicon and touch icon <link> tags. Higher layers combine with
	// lower layers, replacing an entry with the same Rel, Href, Sizes, and Media.
	Icons []Icon
	// Manifest sets <link rel="manifest" href="...">, such as
	// "/site.webmanifest".
	Manifest string
	// Preconnect lists origin URLs to warm up with <link rel="preconnect">,
	// such as "https://fonts.bunny.net". Higher layers append unique origins.
	Preconnect []string
	// Preloads lists resources to preload with <link rel="preload">. Higher
	// layers combine with lower layers, deduplicating by Href and As.
	Preloads []Preload
	// Feeds lists RSS or Atom <link rel="alternate"> feeds, constructed with
	// [RSS] or [Atom]. Higher layers combine with lower layers, replacing an
	// entry with the same Href and Type.
	Feeds []Feed
	// Meta holds additional <meta> tags keyed by tag name, such as "og:locale",
	// "article:author", or "twitter:site". Open Graph names render with a
	// property attribute and all other names render with a name attribute. An
	// entry overrides any tag generated from a struct field with the same name.
	Meta map[string]string
	// Links holds additional <link> tags, such as alternate language pages,
	// pagination links, or OpenSearch descriptions. A higher layer's link with
	// the same identity replaces the lower layer's entry.
	Links []Link
	// Schemas holds JSON-LD structured data items, each rendered as a
	// <script type="application/ld+json"> element. Higher layers append to lower
	// layers, and identical encoded documents render only once.
	Schemas []Schema
}

// Common media queries for [ThemeColor.Media], [Icon.Media], and [Link.Media].
const (
	Light = "(prefers-color-scheme: light)"
	Dark  = "(prefers-color-scheme: dark)"
)

// ThemeColor describes a <meta name="theme-color"> tag, optionally scoped to a
// media query such as [Light] or [Dark]:
//
//	ThemeColors: []head.ThemeColor{
//		{Color: "#ffffff"},
//		{Color: "#111827", Media: head.Dark},
//	}
type ThemeColor struct {
	// Color is the CSS color value rendered in content, such as "#111827".
	Color string
	// Media is an optional media query, such as [Dark].
	Media string
}

// Icon describes a favicon or touch icon <link> tag. Href is rendered verbatim.
type Icon struct {
	// Href is the icon path or URL, such as "/favicon.svg".
	Href string
	// Rel sets the link relation. When empty, defaults to "icon".
	Rel string
	// Type sets the MIME type attribute, such as "image/svg+xml" or "image/png".
	Type string
	// Sizes sets the sizes attribute, such as "32x32" or "180x180".
	Sizes string
	// Media is an optional media query, such as [Dark].
	Media string
}

// AppleTouchIcon returns an [Icon] with Rel set to "apple-touch-icon" and an
// optional sizes value such as "180x180".
func AppleTouchIcon(href string, sizes ...string) Icon {
	icon := Icon{Href: href, Rel: "apple-touch-icon"}
	if len(sizes) > 0 {
		icon.Sizes = sizes[0]
	}

	return icon
}

// Preload describes a <link rel="preload"> resource hint. Href is rendered
// verbatim.
type Preload struct {
	// Href is the resource path or URL, such as "/fonts/inter.woff2".
	Href string
	// As sets the destination type, such as "font", "style", "script", or
	// "image".
	As string
	// Type sets an optional MIME type, such as "font/woff2".
	Type string
	// CrossOrigin sets the crossorigin attribute (such as "anonymous" or
	// "use-credentials"). When As is "font" and CrossOrigin is empty, Laravel
	// emits a bare crossorigin attribute since browsers fetch fonts in CORS mode.
	CrossOrigin string
	// Media is an optional media query.
	Media string
}

// Feed describes an RSS or Atom <link rel="alternate"> feed tag. Href is
// rendered verbatim.
type Feed struct {
	// Href is the feed path or URL, such as "/feed.atom".
	Href string
	// Type is the feed MIME type, such as "application/atom+xml" or
	// "application/rss+xml".
	Type string
	// Title is the human-readable feed title rendered in the title attribute.
	Title string
}

// RSS returns a [Feed] with Type "application/rss+xml".
func RSS(href, title string) Feed {
	return Feed{Href: href, Type: "application/rss+xml", Title: title}
}

// Atom returns a [Feed] with Type "application/atom+xml".
func Atom(href, title string) Feed {
	return Feed{Href: href, Type: "application/atom+xml", Title: title}
}

// Schema represents JSON-LD structured data for a schema.org type. It must
// marshal as a JSON object of properties, and [Render] adds "@context" and
// "@type". The jsonld subpackage provides common types, or you can implement
// SchemaType on your own struct:
//
//	type JobPosting struct {
//		Title string `json:"title"`
//	}
//
//	func (JobPosting) SchemaType() string { return "JobPosting" }
//
// A schema with an empty @type or a null or empty value at any depth causes
// [Render] and [Tags] to return an error naming the offending field path, so
// omit unset fields with the omitzero JSON tag option.
type Schema interface {
	SchemaType() string
}

// Image describes an Open Graph image tag. Relative paths such as
// "/images/hero.jpg" are resolved to full URLs against [Page.Root].
type Image struct {
	// URL is the image's absolute URL or application-relative path.
	URL string
	// Alt is the accessible description rendered in og:image:alt and
	// twitter:image:alt.
	Alt string
	// Width is the image width in pixels, rendered when both Width and Height
	// are positive.
	Width int
	// Height is the image height in pixels, rendered when both Width and Height
	// are positive.
	Height int
}

// Link describes a <link> element. Relative paths in Href are resolved to full
// URLs against [Page.Root].
type Link struct {
	// Rel is the link relation, such as "alternate", "prev", "next", or "search".
	Rel string
	// Href is the target URL or application-relative path.
	Href string
	// Hreflang is the language code of the linked page, such as "fr".
	Hreflang string
	// Type is an optional MIME type, such as "application/opensearchdescription+xml".
	Type string
	// Sizes is an optional sizes attribute, such as "180x180".
	Sizes string
	// As is an optional preload destination, such as "font" or "style".
	As string
	// Media is an optional media query.
	Media string
	// Title is an optional title attribute.
	Title string
	// CrossOrigin is an optional crossorigin attribute, such as "anonymous" or
	// "use-credentials".
	CrossOrigin string
}

// Canonical describes a page's canonical <link> element, constructed with
// [CurrentURL] or [CanonicalURL].
type Canonical struct {
	url  string
	keep []string
}

// CurrentURL returns a [Canonical] pointing to the current request URL without
// its query string, preserving only the query parameters listed in keep (such
// as "page" for paginated listings). For example, /posts?utm_source=news
// resolves to /posts.
func CurrentURL(keep ...string) *Canonical {
	return &Canonical{keep: keep}
}

// CanonicalURL returns a [Canonical] pointing to an explicit URL or an
// application-relative path such as "/posts/1".
func CanonicalURL(url string) *Canonical {
	return &Canonical{url: url}
}

// Paginator supplies the neighboring page URLs for [Paginated]. Every
// paginator in package pagination implements it.
type Paginator interface {
	PreviousPageURL() string
	NextPageURL() string
}

// Paginated returns a [Head] with the paginator's canonical query parameter
// and any prev and next pagination links:
//
//	head.Merge(r, head.Paginated(posts))
//
// It keeps the paginator's page query parameter (such as "page" or "cursor")
// in the canonical link and adds rel="prev" and rel="next" links when those
// pages exist.
func Paginated(p Paginator) Head {
	pageName := "page"
	if named, ok := p.(interface{ PageName() string }); ok {
		if name := named.PageName(); name != "" {
			pageName = name
		}
	}

	h := Head{Canonical: CurrentURL(pageName)}
	if prev := p.PreviousPageURL(); prev != "" {
		h.Links = append(h.Links, Link{Rel: "prev", Href: prev})
	}
	if next := p.NextPageURL(); next != "" {
		h.Links = append(h.Links, Link{Rel: "next", Href: next})
	}

	return h
}

// Config holds the application-wide head metadata that every page starts from.
type Config struct {
	// Defaults supplies the baseline [Head] for every page.
	Defaults Head
	// Errors returns the [Head] applied to error pages for the given HTTP status
	// code, such as robots rules that exclude error pages from search results.
	// Its fields override route and handler metadata. Error pages default their
	// title to the HTTP status text (such as "Not Found") and omit any canonical
	// link unless Errors sets one.
	Errors func(status int) Head
}

type contextKey struct{}

// state is the head of one request: the application's metadata and what
// routes and handlers merged.
type state struct {
	config Config
	page   Page

	mu sync.Mutex
	// merged is nil until a route or handler merges metadata, which most
	// requests never do.
	merged *Head
	status int
}

// NewContext attaches fresh head state for a single request to ctx, starting
// from cfg and page. Laravel calls NewContext automatically for every request
// it handles.
func NewContext(ctx context.Context, cfg Config, page Page) context.Context {
	return context.WithValue(ctx, contextKey{}, &state{config: cfg, page: page})
}

func from(ctx context.Context, caller string) *state {
	st, ok := ctx.Value(contextKey{}).(*state)
	if !ok {
		panic("head." + caller + " needs the context of a request that Laravel handles: pass r, or the ctx that a handler or middleware passes on")
	}

	return st
}

// Merge overlays h onto the head metadata for the request carried by ctx. In a
// handler, pass r directly. Later calls override earlier ones, so handler
// metadata takes precedence over middleware and route metadata. Call Merge
// before the response renders, which happens when a handler returns a view or
// Inertia response.
//
// Merge panics if ctx does not belong to a request handled by Laravel.
func Merge(ctx context.Context, h Head) {
	st := from(ctx, "Merge")
	st.mu.Lock()
	defer st.mu.Unlock()

	var current Head
	if st.merged != nil {
		current = *st.merged
	}
	merged := overlay(current, h)
	st.merged = &merged
}

// ErrorPage marks the request carried by ctx as an error page with the given
// HTTP status code. The rendered head takes its default title from the status
// text and overlays [Config.Errors] on top of any route or handler metadata.
// Laravel calls ErrorPage for error views and Inertia error responses, and
// custom error responses may call it too.
//
// ErrorPage panics if ctx does not belong to a request handled by Laravel.
func ErrorPage(ctx context.Context, status int) {
	st := from(ctx, "ErrorPage")
	st.mu.Lock()
	defer st.mu.Unlock()

	st.status = status
}

func overlay(low, high Head) Head {
	merged := low
	merged.Title = cmp.Or(high.Title, low.Title)
	merged.TitleTemplate = cmp.Or(high.TitleTemplate, low.TitleTemplate)
	merged.Description = cmp.Or(high.Description, low.Description)
	merged.Robots = cmp.Or(high.Robots, low.Robots)
	merged.Type = cmp.Or(high.Type, low.Type)
	merged.SiteName = cmp.Or(high.SiteName, low.SiteName)
	merged.TwitterCard = cmp.Or(high.TwitterCard, low.TwitterCard)
	merged.Manifest = cmp.Or(high.Manifest, low.Manifest)
	merged.Canonical = cmp.Or(high.Canonical, low.Canonical)
	if len(high.Images) > 0 {
		merged.Images = slices.Clone(high.Images)
	}

	merged.ThemeColors = mergeBy(low.ThemeColors, high.ThemeColors, ThemeColor.key)
	merged.Icons = mergeBy(low.Icons, high.Icons, Icon.key)
	merged.Preconnect = mergeBy(low.Preconnect, high.Preconnect, preconnectKey)
	merged.Preloads = mergeBy(low.Preloads, high.Preloads, Preload.key)
	merged.Feeds = mergeBy(low.Feeds, high.Feeds, Feed.key)
	merged.Links = mergeBy(low.Links, high.Links, Link.key)

	if len(high.Meta) > 0 {
		merged.Meta = map[string]string{}
		maps.Copy(merged.Meta, low.Meta)
		maps.Copy(merged.Meta, high.Meta)
	}

	if len(high.Schemas) > 0 {
		merged.Schemas = append(slices.Clone(low.Schemas), high.Schemas...)
	}

	return merged
}

// mergeBy returns low with each of high's items replacing the item of low
// with the same key, or else appended.
func mergeBy[T any](low, high []T, key func(T) string) []T {
	if len(high) == 0 {
		return low
	}

	merged := slices.Clone(low)
	for _, item := range high {
		if at := slices.IndexFunc(merged, func(existing T) bool { return key(existing) == key(item) }); at >= 0 {
			merged[at] = item
		} else {
			merged = append(merged, item)
		}
	}

	return merged
}
