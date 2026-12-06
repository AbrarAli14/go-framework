// Package pagination splits query results into pages and builds navigation
// links between them.
//
// Pass a [Page] to a query's Paginate, SimplePaginate, or CursorPaginate method
// to receive a [Paginator], [SimplePaginator], or [CursorPaginator]. Inside an
// HTTP handler, r.Page reads the requested page number or cursor from the query
// string:
//
//	posts, err := model.Query[models.Post]().Latest("id").Paginate(r, r.Page(15))
//	if err != nil {
//		return web.Fail(err)
//	}
//
//	return web.JSON(posts)
//
// You can also construct paginators directly from raw SQL results with [New],
// [NewSimple], or [NewCursor]. Each paginator marshals to JSON with its items
// under data alongside page metadata and navigation links for API clients and
// Inertia pages.
package pagination

import (
	"cmp"
	"encoding/json/v2"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Page describes which page of results to load, how many items belong on a
// page, and the base URL used to build page links. In an HTTP handler, call
// r.Page(15) to build a Page from the request. Outside a request, construct one
// directly:
//
//	page := pagination.Page{Number: 2, Size: 15}
type Page struct {
	// Number is the 1-based page number to read. Values below 1 are treated as
	// page 1, and values above 4,294,967,295 are capped at 4,294,967,295.
	Number int
	// Size is the maximum number of items per page. Values below 1 are treated
	// as 1.
	Size int
	// Cursor marks where a cursor page starts. The zero [Cursor] reads the
	// first page. Offset-based paginators ignore this field.
	Cursor Cursor
	// Name is the query parameter name used in generated page URLs. When empty,
	// it defaults to "page" for offset pagination and "cursor" for cursor
	// pagination.
	Name string
	// URL is the base URL used to construct page links. Its query parameters
	// are preserved when you call WithQueryString. When nil, links start at "/".
	URL *url.URL
}

// maxPage is the last page a paginator reads. It keeps every page's offset
// within what a database takes, for any page size under two billion.
const maxPage = math.MaxUint32

// number returns the page number, from 1 to maxPage.
func (p Page) number() int {
	return min(max(p.Number, 1), maxPage)
}

// size returns the page size, at least 1.
func (p Page) size() int {
	return max(p.Size, 1)
}

// Offset returns the number of items to skip before this page. Use it when
// writing a paginated SQL query by hand:
//
//	err := db.Select(ctx, &rows, "select * from subscribers order by id limit ? offset ?", page.Size, page.Offset())
func (p Page) Offset() int {
	before, size := p.number()-1, p.size()
	if before > math.MaxInt/size {
		return math.MaxInt
	}

	return before * size
}

// links builds the URLs of a paginator's pages: its query parameter, set
// to a page number or a cursor, added to path.
type links struct {
	name string
	path string
	// query holds the parameters page URLs carry beside the page, and keys
	// their order in the URLs.
	query url.Values
	keys  []string
	// request holds the request's parameters, for WithQueryString, and
	// requestKeys their order in the request's URL.
	request     url.Values
	requestKeys []string
}

func newLinks(page Page, name string) links {
	l := links{name: name, path: "/", query: url.Values{}}
	if page.URL != nil {
		path := *page.URL
		path.RawQuery, path.ForceQuery, path.Fragment, path.RawFragment = "", false, "", ""
		l.path = path.String()
		l.request = page.URL.Query()
		for pair := range strings.SplitSeq(page.URL.RawQuery, "&") {
			key, _, _ := strings.Cut(pair, "=")
			if key, err := url.QueryUnescape(key); err == nil && !slices.Contains(l.requestKeys, key) {
				l.requestKeys = append(l.requestKeys, key)
			}
		}
	}

	return l
}

// url returns the URL of the page whose parameter's value is value, with
// the other parameters in their order.
func (l links) url(value string) string {
	path, fragment, hasFragment := strings.Cut(l.path, "#")
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	var query strings.Builder
	for _, key := range l.keys {
		for _, v := range l.query[key] {
			query.WriteString(url.QueryEscape(key))
			query.WriteByte('=')
			query.WriteString(url.QueryEscape(v))
			query.WriteByte('&')
		}
	}
	query.WriteString(url.QueryEscape(l.name))
	query.WriteByte('=')
	query.WriteString(url.QueryEscape(value))

	link := path + separator + query.String()
	if hasFragment {
		link += "#" + fragment
	}

	return link
}

// with returns l with values added to its query, each key replacing the
// values that an earlier call set for it. The page's own parameter is left
// out, and so are empty values, such as a filter that r.Query read as "" when
// the request didn't send it.
//
// A new key goes after the keys already there, in the order the request's
// URL has it, or else in alphabetical order, so links keep the order of the
// request's query string.
func (l links) with(values url.Values) links {
	l.query = maps.Clone(l.query)
	for key, value := range values {
		if key == l.name {
			continue
		}
		value = slices.DeleteFunc(slices.Clone(value), func(v string) bool { return v == "" })
		if len(value) == 0 {
			delete(l.query, key)
		} else {
			l.query[key] = value
		}
	}
	keys := slices.DeleteFunc(slices.Clone(l.keys), func(key string) bool { return l.query[key] == nil })
	var added []string
	for key := range l.query {
		if !slices.Contains(keys, key) {
			added = append(added, key)
		}
	}
	slices.SortFunc(added, func(a, b string) int {
		at, bt := slices.Index(l.requestKeys, a), slices.Index(l.requestKeys, b)
		switch {
		case at >= 0 && bt >= 0:
			return at - bt
		case at >= 0 || bt >= 0:
			return bt - at
		}
		return strings.Compare(a, b)
	})
	l.keys = append(keys, added...)

	return l
}

// pages are the page numbers of a paginator.
type pages struct {
	current int
	size    int
	links   links
}

func newPages(page Page) pages {
	return pages{current: page.number(), size: page.size(), links: newLinks(page, cmp.Or(page.Name, "page"))}
}

func (p pages) url(page int) string {
	return p.links.url(strconv.Itoa(max(page, 1)))
}

// rangeOf returns the 1-based positions of the first and last items of a
// page with count items, or nil for an empty page.
func (p pages) rangeOf(count int) (from, to *int) {
	if count == 0 {
		return nil, nil
	}
	first := (p.current-1)*p.size + 1
	last := first + count - 1

	return &first, &last
}

// previousURL returns the previous page's URL, or nil on the first page.
func (p pages) previousURL() *string {
	return p.link(p.current > 1, p.current-1)
}

// nextURL returns the next page's URL, or nil when no page follows.
func (p pages) nextURL(hasMore bool) *string {
	return p.link(hasMore, p.current+1)
}

// link returns the URL of page, or nil when it isn't there.
func (p pages) link(there bool, page int) *string {
	if !there {
		return nil
	}
	link := p.url(page)

	return &link
}

// scrollMetadata returns the positions of the page for Inertia infinite
// scroll, with previous as the previous page.
func (p pages) scrollMetadata(previous int, hasMore bool) ScrollMetadata {
	metadata := ScrollMetadata{PageName: p.links.name, CurrentPage: p.current}
	if p.current > 1 {
		metadata.PreviousPage = previous
	}
	if hasMore {
		metadata.NextPage = p.current + 1
	}

	return metadata
}

// Paginator holds one page of items along with the total item count across all
// pages and navigation links for every page. A query's Paginate method counts
// matching rows and loads one page into a Paginator.
//
// Paginator marshals to JSON with items under data alongside current_page,
// last_page, per_page, total, from, to, path, first_page_url, last_page_url,
// prev_page_url, next_page_url, and links. The from and to fields hold the
// 1-based positions of the first and last items on the page, or null when the
// page is empty.
type Paginator[T any] struct {
	items      []T
	total      int
	pages      pages
	onEachSide int
}

// New creates a [Paginator] for a slice of items out of total matching items.
// Use it when you run your own count and limit/offset queries:
//
//	page := r.Page(15)
//	var subscribers []Subscriber
//	err := db.Select(r, &subscribers, "select id, email from subscribers order by id limit ? offset ?", page.Size, page.Offset())
//	if err != nil {
//		return web.Fail(err)
//	}
//	return web.JSON(pagination.New(subscribers, total, page))
func New[T any](items []T, total int, page Page) *Paginator[T] {
	return &Paginator[T]{items: items, total: max(total, 0), pages: newPages(page), onEachSide: 3}
}

// Items returns the items on the current page.
func (p *Paginator[T]) Items() []T {
	return p.items
}

// Map returns a new [Paginator] with each item transformed by fn while keeping
// the same page metadata and links:
//
//	summaries := posts.Map(func(post models.Post) PostSummary {
//		return PostSummary{ID: post.ID, Title: post.Title}
//	})
func (p *Paginator[T]) Map[U any](fn func(T) U) *Paginator[U] {
	return &Paginator[U]{items: mapItems(p.items, fn), total: p.total, pages: p.pages, onEachSide: p.onEachSide}
}

func mapItems[T, U any](items []T, fn func(T) U) []U {
	mapped := make([]U, len(items))
	for i, item := range items {
		mapped[i] = fn(item)
	}

	return mapped
}

// CurrentPage returns the 1-based number of the current page.
func (p *Paginator[T]) CurrentPage() int {
	return p.pages.current
}

// LastPage returns the 1-based number of the final page, or 1 when there are
// no items.
func (p *Paginator[T]) LastPage() int {
	return max((p.total+p.pages.size-1)/p.pages.size, 1)
}

// PerPage returns the maximum number of items per page.
func (p *Paginator[T]) PerPage() int {
	return p.pages.size
}

// PageName returns the query parameter name used in generated page URLs.
func (p *Paginator[T]) PageName() string {
	return p.pages.links.name
}

// Total returns the total number of items across all pages.
func (p *Paginator[T]) Total() int {
	return p.total
}

// HasMorePages reports whether at least one page follows the current page.
func (p *Paginator[T]) HasMorePages() bool {
	return p.CurrentPage() < p.LastPage()
}

// URL returns the navigation URL for the given 1-based page number.
func (p *Paginator[T]) URL(page int) string {
	return p.pages.url(page)
}

// PreviousPageURL returns the URL for the previous page, or an empty string on
// the first page.
func (p *Paginator[T]) PreviousPageURL() string {
	return deref(p.pages.previousURL())
}

// NextPageURL returns the URL for the next page, or an empty string on the last
// page.
func (p *Paginator[T]) NextPageURL() string {
	return deref(p.pages.nextURL(p.HasMorePages()))
}

func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// WithQueryString returns a copy of the paginator that preserves the request's
// existing query parameters, such as search terms or sort options, in generated
// page URLs.
func (p *Paginator[T]) WithQueryString() *Paginator[T] {
	c := *p
	c.pages.links = p.pages.links.with(p.pages.links.request)

	return &c
}

// Appends returns a copy of the paginator with values added to generated page
// URLs. Each key replaces any value set for that key by an earlier call, and
// empty values are omitted.
func (p *Paginator[T]) Appends(values url.Values) *Paginator[T] {
	c := *p
	c.pages.links = p.pages.links.with(values)

	return &c
}

// WithPath returns a copy of the paginator whose page URLs are built from path
// instead of the request URL, such as "/admin/users".
func (p *Paginator[T]) WithPath(path string) *Paginator[T] {
	c := *p
	c.pages.links.path = path

	return &c
}

// OnEachSide returns a copy of the paginator that shows count page links on
// each side of the current page in [Paginator.Links]. The default is 3.
func (p *Paginator[T]) OnEachSide(count int) *Paginator[T] {
	c := *p
	c.onEachSide = max(count, 0)

	return &c
}

// Link represents one entry in a paginator's navigation bar: the previous-page
// link, a numbered page link, an ellipsis gap for skipped pages, or the
// next-page link.
type Link struct {
	// URL is the target page URL, or an empty string for a gap or a disabled
	// previous or next link.
	URL string
	// Label is the display text: a page number, "...", "« Previous", or
	// "Next »". When marshaled to JSON, the previous and next labels encode «
	// and » as the HTML entities &laquo; and &raquo;.
	Label string
	// Page is the 1-based page number, or 0 when URL is empty.
	Page int
	// Active reports whether this link points to the current page.
	Active bool

	gap bool
}

// Links returns the ordered navigation links for the paginator: the previous
// link, the first and last two pages, the window of pages around the current
// page, ellipsis gaps for skipped ranges, and the next link.
func (p *Paginator[T]) Links() []Link {
	current := p.CurrentPage()
	previous := Link{URL: p.PreviousPageURL(), Label: "« Previous"}
	if current > 1 {
		previous.Page = current - 1
	}
	next := Link{URL: p.NextPageURL(), Label: "Next »"}
	if p.HasMorePages() {
		next.Page = current + 1
	}

	links := []Link{previous}
	for i, window := range p.windows() {
		if i > 0 {
			links = append(links, Link{Label: "...", gap: true})
		}
		for page := window[0]; page <= window[1]; page++ {
			links = append(links, Link{URL: p.URL(page), Label: strconv.Itoa(page), Page: page, Active: page == current})
		}
	}

	return append(links, next)
}

// windows returns the runs of page numbers, from and to, that Links shows,
// as Laravel's URL window does.
func (p *Paginator[T]) windows() [][2]int {
	current, last, side := p.CurrentPage(), p.LastPage(), p.onEachSide
	if last < side*2+8 {
		return [][2]int{{1, last}}
	}

	window := side + 4
	switch {
	case current <= window:
		return [][2]int{{1, window + side}, {last - 1, last}}
	case current > last-window:
		return [][2]int{{1, 2}, {last + 1 - (window + side), last}}
	}

	return [][2]int{{1, 2}, {current - side, current + side}, {last - 1, last}}
}

// pageLink and gapLink are a link as Laravel encodes it. A gap has no page.
type pageLink struct {
	URL    *string `json:"url"`
	Label  string  `json:"label"`
	Page   *int    `json:"page"`
	Active bool    `json:"active"`
}

type gapLink struct {
	URL    *string `json:"url"`
	Label  string  `json:"label"`
	Active bool    `json:"active"`
}

// entities writes the previous and next labels as Laravel encodes them.
var entities = strings.NewReplacer("«", "&laquo;", "»", "&raquo;")

func (l Link) encoded() any {
	if l.gap {
		return gapLink{Label: l.Label}
	}

	encoded := pageLink{Label: entities.Replace(l.Label), Active: l.Active}
	if l.URL != "" {
		encoded.URL, encoded.Page = &l.URL, &l.Page
	}

	return encoded
}

// MarshalJSON encodes the paginator as JSON with its items under data and its
// page metadata and navigation links alongside it.
func (p *Paginator[T]) MarshalJSON() ([]byte, error) {
	links := p.Links()
	encodedLinks := make([]any, len(links))
	for i, link := range links {
		encodedLinks[i] = link.encoded()
	}
	from, to := p.pages.rangeOf(len(p.items))

	return json.Marshal(struct {
		CurrentPage  int     `json:"current_page"`
		Data         []T     `json:"data"`
		FirstPageURL string  `json:"first_page_url"`
		From         *int    `json:"from"`
		LastPage     int     `json:"last_page"`
		LastPageURL  string  `json:"last_page_url"`
		Links        []any   `json:"links"`
		NextPageURL  *string `json:"next_page_url"`
		Path         string  `json:"path"`
		PerPage      int     `json:"per_page"`
		PrevPageURL  *string `json:"prev_page_url"`
		To           *int    `json:"to"`
		Total        int     `json:"total"`
	}{
		CurrentPage:  p.CurrentPage(),
		Data:         p.items,
		FirstPageURL: p.URL(1),
		From:         from,
		LastPage:     p.LastPage(),
		LastPageURL:  p.URL(p.LastPage()),
		Links:        encodedLinks,
		NextPageURL:  p.pages.nextURL(p.HasMorePages()),
		Path:         p.pages.links.path,
		PerPage:      p.PerPage(),
		PrevPageURL:  p.pages.previousURL(),
		To:           to,
		Total:        p.total,
	})
}

// ScrollMetadata returns the page positions used by Inertia infinite scroll.
// If the current page is past the last page, PreviousPage is clamped to the
// last page so the client skips empty pages in between.
func (p *Paginator[T]) ScrollMetadata() ScrollMetadata {
	return p.pages.scrollMetadata(min(p.CurrentPage()-1, p.LastPage()), p.HasMorePages())
}

// SimplePaginator holds one page of items and tracks only whether another page
// follows. A query's SimplePaginate method fetches one extra row instead of
// running a count query, which fits large tables and "load more" interfaces.
//
// SimplePaginator marshals to JSON like [Paginator], omitting last_page,
// last_page_url, links, and total, and adding current_page_url.
type SimplePaginator[T any] struct {
	items   []T
	hasMore bool
	pages   pages
}

// NewSimple creates a [SimplePaginator] for the requested page. Pass up to
// page.Size+1 items from your query; if len(items) exceeds page.Size,
// NewSimple marks [SimplePaginator.HasMorePages] true and keeps only the first
// page.Size items.
func NewSimple[T any](items []T, page Page) *SimplePaginator[T] {
	pages := newPages(page)
	hasMore := len(items) > pages.size
	if hasMore {
		items = items[:pages.size]
	}

	return &SimplePaginator[T]{items: items, hasMore: hasMore, pages: pages}
}

// Items returns the items on the current page.
func (p *SimplePaginator[T]) Items() []T {
	return p.items
}

// Map returns a new [SimplePaginator] with each item transformed by fn while
// keeping the same page metadata and links.
func (p *SimplePaginator[T]) Map[U any](fn func(T) U) *SimplePaginator[U] {
	return &SimplePaginator[U]{items: mapItems(p.items, fn), hasMore: p.hasMore, pages: p.pages}
}

// CurrentPage returns the 1-based number of the current page.
func (p *SimplePaginator[T]) CurrentPage() int {
	return p.pages.current
}

// PerPage returns the maximum number of items per page.
func (p *SimplePaginator[T]) PerPage() int {
	return p.pages.size
}

// PageName returns the query parameter name used in generated page URLs.
func (p *SimplePaginator[T]) PageName() string {
	return p.pages.links.name
}

// HasMorePages reports whether at least one page follows the current page.
func (p *SimplePaginator[T]) HasMorePages() bool {
	return p.hasMore
}

// URL returns the navigation URL for the given 1-based page number.
func (p *SimplePaginator[T]) URL(page int) string {
	return p.pages.url(page)
}

// PreviousPageURL returns the URL for the previous page, or an empty string on
// the first page.
func (p *SimplePaginator[T]) PreviousPageURL() string {
	return deref(p.pages.previousURL())
}

// NextPageURL returns the URL for the next page, or an empty string on the last
// page.
func (p *SimplePaginator[T]) NextPageURL() string {
	return deref(p.pages.nextURL(p.hasMore))
}

// WithQueryString returns a copy of the paginator that preserves the request's
// existing query parameters in generated page URLs.
func (p *SimplePaginator[T]) WithQueryString() *SimplePaginator[T] {
	c := *p
	c.pages.links = p.pages.links.with(p.pages.links.request)

	return &c
}

// Appends returns a copy of the paginator with values added to generated page
// URLs. Each key replaces any value set for that key by an earlier call, and
// empty values are omitted.
func (p *SimplePaginator[T]) Appends(values url.Values) *SimplePaginator[T] {
	c := *p
	c.pages.links = p.pages.links.with(values)

	return &c
}

// WithPath returns a copy of the paginator whose page URLs are built from path
// instead of the request URL.
func (p *SimplePaginator[T]) WithPath(path string) *SimplePaginator[T] {
	c := *p
	c.pages.links.path = path

	return &c
}

// MarshalJSON encodes the paginator as JSON with its items under data and its
// page metadata and navigation URLs alongside it.
func (p *SimplePaginator[T]) MarshalJSON() ([]byte, error) {
	from, to := p.pages.rangeOf(len(p.items))

	return json.Marshal(struct {
		CurrentPage    int     `json:"current_page"`
		CurrentPageURL string  `json:"current_page_url"`
		Data           []T     `json:"data"`
		FirstPageURL   string  `json:"first_page_url"`
		From           *int    `json:"from"`
		NextPageURL    *string `json:"next_page_url"`
		Path           string  `json:"path"`
		PerPage        int     `json:"per_page"`
		PrevPageURL    *string `json:"prev_page_url"`
		To             *int    `json:"to"`
	}{
		CurrentPage:    p.CurrentPage(),
		CurrentPageURL: p.URL(p.CurrentPage()),
		Data:           p.items,
		FirstPageURL:   p.URL(1),
		From:           from,
		NextPageURL:    p.pages.nextURL(p.hasMore),
		Path:           p.pages.links.path,
		PerPage:        p.PerPage(),
		PrevPageURL:    p.pages.previousURL(),
		To:             to,
	})
}

// ScrollMetadata returns the page positions used by Inertia infinite scroll.
func (p *SimplePaginator[T]) ScrollMetadata() ScrollMetadata {
	return p.pages.scrollMetadata(p.CurrentPage()-1, p.hasMore)
}

// ScrollMetadata describes a paginator's position for Inertia infinite scroll.
// Each page field holds an int page number, an encoded cursor string, or nil
// when that neighboring page does not exist.
type ScrollMetadata struct {
	// PageName is the query parameter name used to request pages.
	PageName string
	// PreviousPage is the previous page number or cursor, or nil on the first
	// page.
	PreviousPage any
	// CurrentPage is the current page number or cursor.
	CurrentPage any
	// NextPage is the next page number or cursor, or nil on the last page.
	NextPage any
}
