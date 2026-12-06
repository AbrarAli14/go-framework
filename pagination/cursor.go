package pagination

import (
	"cmp"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Cursor marks the boundary row where a cursor page starts by storing the
// ordering column values of that row. By default, the page contains rows after
// the cursor; when Before is true, it contains rows before the cursor. The zero
// Cursor reads the first page.
type Cursor struct {
	// Values maps each ordering column name (such as "posts.id") to that row's
	// value. Supported types are bool, integers, floats, string, []byte, and
	// time.Time.
	Values map[string]any
	// Before selects rows preceding the cursor instead of rows following it.
	Before bool
}

// IsZero reports whether c is the zero [Cursor], which starts at the first
// page.
func (c Cursor) IsZero() bool {
	return len(c.Values) == 0
}

var errCursor = errors.New("pagination: the text isn't a cursor")

// ParseCursor decodes a cursor string produced by [Cursor.String], such as a
// query parameter from a page URL. It returns an error if text is not a valid
// encoded cursor.
func ParseCursor(text string) (Cursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(text, "="))
	if err != nil {
		return Cursor{}, errCursor
	}

	var fields map[string]jsontext.Value
	if err := json.Unmarshal(decoded, &fields); err != nil {
		return Cursor{}, errCursor
	}
	next, ok := fields["_pointsToNextItems"]
	if !ok || next.Kind() != 't' && next.Kind() != 'f' {
		return Cursor{}, errCursor
	}
	delete(fields, "_pointsToNextItems")
	if len(fields) == 0 {
		return Cursor{}, errCursor
	}

	c := Cursor{Values: make(map[string]any, len(fields)), Before: next.Kind() == 'f'}
	for column, field := range fields {
		value, ok := decodeValue(field)
		if !ok {
			return Cursor{}, errCursor
		}
		c.Values[column] = value
	}

	return c, nil
}

// decodeValue returns the value that encodeValue wrote.
func decodeValue(field jsontext.Value) (any, bool) {
	switch field.Kind() {
	case 't', 'f':
		return field.Kind() == 't', true
	case '"':
		var s string
		err := json.Unmarshal(field, &s)
		return s, err == nil
	case '0':
		number := string(field)
		if !strings.ContainsAny(number, ".eE") {
			if n, err := strconv.ParseInt(number, 10, 64); err == nil {
				return n, true
			}
			if n, err := strconv.ParseUint(number, 10, 64); err == nil {
				return n, true
			}
		}
		f, err := strconv.ParseFloat(number, 64)
		return f, err == nil
	case '{':
		var tagged map[string]string
		if err := json.Unmarshal(field, &tagged); err != nil || len(tagged) != 1 {
			return nil, false
		}
		if text, ok := tagged["time"]; ok {
			t, err := time.Parse(time.RFC3339Nano, text)
			return t, err == nil
		}
		if text, ok := tagged["bytes"]; ok {
			b, err := base64.StdEncoding.DecodeString(text)
			return b, err == nil
		}
	}

	return nil, false
}

// String encodes the cursor as URL-safe base64 JSON containing each column's
// value and the direction flag _pointsToNextItems. Values of type time.Time and
// []byte are wrapped in tagged objects so [ParseCursor] restores their types.
// The zero [Cursor] encodes as an empty string.
//
// String panics if any value in c.Values cannot be marshaled to JSON.
func (c Cursor) String() string {
	if c.IsZero() {
		return ""
	}

	fields := make(map[string]any, len(c.Values)+1)
	for column, value := range c.Values {
		fields[column] = encodeValue(value)
	}
	fields["_pointsToNextItems"] = !c.Before
	encoded, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		panic("pagination: a cursor holds a value JSON can't encode: " + err.Error())
	}

	return base64.RawURLEncoding.EncodeToString(encoded)
}

func encodeValue(value any) any {
	switch value := value.(type) {
	case time.Time:
		return map[string]string{"time": value.Format(time.RFC3339Nano)}
	case []byte:
		return map[string]string{"bytes": base64.StdEncoding.EncodeToString(value)}
	}

	return value
}

// CursorPaginator holds one page of cursor-paginated items along with cursors
// and URLs for the previous and next pages. A query's CursorPaginate method
// returns one.
//
// CursorPaginator marshals to JSON with items under data alongside path,
// per_page, next_cursor, next_page_url, prev_cursor, and prev_page_url.
type CursorPaginator[T any] struct {
	items    []T
	size     int
	cursor   Cursor
	previous Cursor
	next     Cursor
	links    links
}

// NewCursor creates a [CursorPaginator] for the requested page with previous
// and next as the cursors for neighboring pages. Pass the zero [Cursor] for
// previous or next when no neighboring page exists in that direction.
func NewCursor[T any](items []T, page Page, previous, next Cursor) *CursorPaginator[T] {
	return &CursorPaginator[T]{
		items:    items,
		size:     page.size(),
		cursor:   page.Cursor,
		previous: previous,
		next:     next,
		links:    newLinks(page, cmp.Or(page.Name, "cursor")),
	}
}

// Items returns the items on the current page.
func (p *CursorPaginator[T]) Items() []T {
	return p.items
}

// Map returns a new [CursorPaginator] with each item transformed by fn while
// keeping the same cursors, page size, and links.
func (p *CursorPaginator[T]) Map[U any](fn func(T) U) *CursorPaginator[U] {
	return &CursorPaginator[U]{items: mapItems(p.items, fn), size: p.size, cursor: p.cursor, previous: p.previous, next: p.next, links: p.links}
}

// PerPage returns the maximum number of items per page.
func (p *CursorPaginator[T]) PerPage() int {
	return p.size
}

// PageName returns the query parameter name used in generated page URLs.
func (p *CursorPaginator[T]) PageName() string {
	return p.links.name
}

// OnFirstPage reports whether no page precedes the current page.
func (p *CursorPaginator[T]) OnFirstPage() bool {
	return p.previous.IsZero()
}

// HasMorePages reports whether at least one page follows the current page.
func (p *CursorPaginator[T]) HasMorePages() bool {
	return !p.next.IsZero()
}

// PreviousCursor returns the [Cursor] for the previous page, or the zero
// [Cursor] on the first page.
func (p *CursorPaginator[T]) PreviousCursor() Cursor {
	return p.previous
}

// NextCursor returns the [Cursor] for the next page, or the zero [Cursor] on
// the last page.
func (p *CursorPaginator[T]) NextCursor() Cursor {
	return p.next
}

// PreviousPageURL returns the URL for the previous page, or an empty string on
// the first page.
func (p *CursorPaginator[T]) PreviousPageURL() string {
	return deref(p.url(p.previous))
}

// NextPageURL returns the URL for the next page, or an empty string on the last
// page.
func (p *CursorPaginator[T]) NextPageURL() string {
	return deref(p.url(p.next))
}

func (p *CursorPaginator[T]) url(c Cursor) *string {
	if c.IsZero() {
		return nil
	}
	link := p.links.url(c.String())

	return &link
}

// WithQueryString returns a copy of the paginator that preserves the request's
// existing query parameters in generated page URLs.
func (p *CursorPaginator[T]) WithQueryString() *CursorPaginator[T] {
	c := *p
	c.links = p.links.with(p.links.request)

	return &c
}

// Appends returns a copy of the paginator with values added to generated page
// URLs. Each key replaces any value set for that key by an earlier call, and
// empty values are omitted.
func (p *CursorPaginator[T]) Appends(values url.Values) *CursorPaginator[T] {
	c := *p
	c.links = p.links.with(values)

	return &c
}

// WithPath returns a copy of the paginator whose page URLs are built from path
// instead of the request URL.
func (p *CursorPaginator[T]) WithPath(path string) *CursorPaginator[T] {
	c := *p
	c.links.path = path

	return &c
}

// MarshalJSON encodes the paginator as JSON with its items under data and its
// cursors and navigation URLs alongside it.
func (p *CursorPaginator[T]) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Data        []T     `json:"data"`
		Path        string  `json:"path"`
		PerPage     int     `json:"per_page"`
		NextCursor  *string `json:"next_cursor"`
		NextPageURL *string `json:"next_page_url"`
		PrevCursor  *string `json:"prev_cursor"`
		PrevPageURL *string `json:"prev_page_url"`
	}{
		Data:        p.items,
		Path:        p.links.path,
		PerPage:     p.size,
		NextCursor:  encoded(p.next),
		NextPageURL: p.url(p.next),
		PrevCursor:  encoded(p.previous),
		PrevPageURL: p.url(p.previous),
	})
}

func encoded(c Cursor) *string {
	if c.IsZero() {
		return nil
	}
	text := c.String()

	return &text
}

// ScrollMetadata returns the page positions used by Inertia infinite scroll.
// CurrentPage holds the encoded cursor string, or 1 on the first page.
func (p *CursorPaginator[T]) ScrollMetadata() ScrollMetadata {
	metadata := ScrollMetadata{PageName: p.links.name, CurrentPage: 1}
	if !p.OnFirstPage() {
		metadata.CurrentPage = p.cursor.String()
	}
	if !p.previous.IsZero() {
		metadata.PreviousPage = p.previous.String()
	}
	if !p.next.IsZero() {
		metadata.NextPage = p.next.String()
	}

	return metadata
}
