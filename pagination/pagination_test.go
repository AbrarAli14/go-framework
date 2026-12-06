package pagination_test

import (
	"encoding/base64"
	"encoding/json/v2"
	"math"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/pagination"
)

func page(t *testing.T, number, size int, rawURL string) pagination.Page {
	t.Helper()

	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}

	return pagination.Page{Number: number, Size: size, URL: u}
}

func encode(t *testing.T, value any) any {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}

	return decoded
}

func TestAPaginatorEncodesInLaravelsShape(t *testing.T) {
	users := pagination.New([]map[string]any{{"id": 16, "name": "Taylor"}}, 45, page(t, 2, 15, "https://example.com/users?sort=name"))

	want := map[string]any{
		"current_page":   2.0,
		"data":           []any{map[string]any{"id": 16.0, "name": "Taylor"}},
		"first_page_url": "https://example.com/users?page=1",
		"from":           16.0,
		"last_page":      3.0,
		"last_page_url":  "https://example.com/users?page=3",
		"links": []any{
			map[string]any{"url": "https://example.com/users?page=1", "label": "&laquo; Previous", "page": 1.0, "active": false},
			map[string]any{"url": "https://example.com/users?page=1", "label": "1", "page": 1.0, "active": false},
			map[string]any{"url": "https://example.com/users?page=2", "label": "2", "page": 2.0, "active": true},
			map[string]any{"url": "https://example.com/users?page=3", "label": "3", "page": 3.0, "active": false},
			map[string]any{"url": "https://example.com/users?page=3", "label": "Next &raquo;", "page": 3.0, "active": false},
		},
		"next_page_url": "https://example.com/users?page=3",
		"path":          "https://example.com/users",
		"per_page":      15.0,
		"prev_page_url": "https://example.com/users?page=1",
		"to":            16.0,
		"total":         45.0,
	}
	if diff := cmp.Diff(want, encode(t, users)); diff != "" {
		t.Error(diff)
	}
}

func TestAnEmptyPageHasNoRangeAndNoNeighbors(t *testing.T) {
	var none []string
	got := encode(t, pagination.New(none, 0, pagination.Page{Size: 15})).(map[string]any)

	want := map[string]any{
		"current_page": 1.0, "data": []any{}, "from": nil, "to": nil, "last_page": 1.0, "total": 0.0,
		"prev_page_url": nil, "next_page_url": nil, "first_page_url": "/?page=1", "path": "/",
	}
	for key, value := range want {
		if diff := cmp.Diff(value, got[key]); diff != "" {
			t.Errorf("%s: %s", key, diff)
		}
	}
	wantLinks := []any{
		map[string]any{"url": nil, "label": "&laquo; Previous", "page": nil, "active": false},
		map[string]any{"url": "/?page=1", "label": "1", "page": 1.0, "active": true},
		map[string]any{"url": nil, "label": "Next &raquo;", "page": nil, "active": false},
	}
	if diff := cmp.Diff(wantLinks, got["links"]); diff != "" {
		t.Error(diff)
	}
}

// labels returns the labels of the page links, without previous and next.
func labels(links []pagination.Link) string {
	var out []string
	for _, link := range links[1 : len(links)-1] {
		out = append(out, link.Label)
	}

	return strings.Join(out, " ")
}

func TestLinksShowAWindowAroundTheCurrentPage(t *testing.T) {
	items := make([]int, 10)
	for _, tc := range []struct {
		current, side int
		want          string
	}{
		{1, 3, "1 2 3 4 5 6 7 8 9 10 ... 19 20"},
		{10, 3, "1 2 ... 7 8 9 10 11 12 13 ... 19 20"},
		{10, 1, "1 2 ... 9 10 11 ... 19 20"},
		{17, 3, "1 2 ... 11 12 13 14 15 16 17 18 19 20"},
	} {
		p := pagination.New(items, 200, pagination.Page{Number: tc.current, Size: 10}).OnEachSide(tc.side)
		if got := labels(p.Links()); got != tc.want {
			t.Errorf("page %d, %d on each side: got %s, want %s", tc.current, tc.side, got, tc.want)
		}
	}

	// Views display the labels as text, which JSON writes as Laravel does.
	links := pagination.New(items, 200, pagination.Page{Number: 10, Size: 10}).Links()
	if first, last := links[0].Label, links[len(links)-1].Label; first != "« Previous" || last != "Next »" {
		t.Errorf("the previous and next labels are %q and %q", first, last)
	}

	encodedGap := encode(t, pagination.New(items, 200, pagination.Page{Number: 10, Size: 10})).(map[string]any)["links"].([]any)[3]
	if diff := cmp.Diff(map[string]any{"url": nil, "label": "...", "active": false}, encodedGap); diff != "" {
		t.Error(diff)
	}
}

func TestPageURLsKeepTheQueryStringOrAppendedValues(t *testing.T) {
	p := page(t, 1, 15, "https://example.com/users?search=tay+lor&page=1&sort=name")
	users := pagination.New([]string{"Taylor"}, 30, p)

	if got, want := users.NextPageURL(), "https://example.com/users?page=2"; got != want {
		t.Errorf("without the query string: got %s, want %s", got, want)
	}
	if got, want := users.WithQueryString().NextPageURL(), "https://example.com/users?search=tay+lor&sort=name&page=2"; got != want {
		t.Errorf("with the query string: got %s, want %s", got, want)
	}
	// The links keep the request's order, which isn't alphabetical.
	searched := pagination.New([]string{"Taylor"}, 30, page(t, 1, 15, "https://example.com/posts?q=digest&category=digest&sort=newest&q=more"))
	if got, want := searched.WithQueryString().Appends(url.Values{"view": {"grid"}}).NextPageURL(), "https://example.com/posts?q=digest&q=more&category=digest&sort=newest&view=grid&page=2"; got != want {
		t.Errorf("with an unsorted query string: got %s, want %s", got, want)
	}
	appended := users.Appends(url.Values{"view": {"grid"}, "page": {"9"}}).Appends(url.Values{"view": {"list"}})
	if got, want := appended.NextPageURL(), "https://example.com/users?view=list&page=2"; got != want {
		t.Errorf("appended: got %s, want %s", got, want)
	}
	// A filter the request didn't send, read as "", stays out of the URLs, as
	// a null does in Laravel's appends.
	filtered := users.Appends(url.Values{"search": {"tay"}, "tag": {"go"}}).Appends(url.Values{"search": {""}, "tag": {"go"}, "sort": {""}})
	if got, want := filtered.NextPageURL(), "https://example.com/users?tag=go&page=2"; got != want {
		t.Errorf("appended empty values: got %s, want %s", got, want)
	}
	if got, want := users.WithPath("/admin/users?team=1").URL(3), "/admin/users?team=1&page=3"; got != want {
		t.Errorf("with a path: got %s, want %s", got, want)
	}
	if got := users.NextPageURL(); got != "https://example.com/users?page=2" {
		t.Errorf("the options changed the original paginator: %s", got)
	}

	named := pagination.New([]string{"Taylor"}, 30, pagination.Page{Name: "users", Size: 15})
	if got, want := named.NextPageURL(), "/?users=2"; got != want {
		t.Errorf("a named page: got %s, want %s", got, want)
	}
}

func TestWithPathKeepsFragmentsAfterPaginationParameters(t *testing.T) {
	page := pagination.Page{Number: 1, Size: 1}
	items := []int{1, 2}
	paginator := pagination.New(items[:1], 2, page)
	simple := pagination.NewSimple(items, page)
	next := pagination.Cursor{Values: map[string]any{"id": 1}}
	cursor := pagination.NewCursor(items[:1], page, pagination.Cursor{}, next)

	for _, tc := range []struct {
		path string
		base string
	}{
		{"/users#results", "/users?"},
		{"/users?team=1#results", "/users?team=1&"},
		{"/users#results?tab=all", "/users?"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			_, fragment, _ := strings.Cut(tc.path, "#")
			want := tc.base + "page=2#" + fragment
			if got := paginator.WithPath(tc.path).NextPageURL(); got != want {
				t.Errorf("paginator link = %q, want %q", got, want)
			}
			if got := simple.WithPath(tc.path).NextPageURL(); got != want {
				t.Errorf("simple paginator link = %q, want %q", got, want)
			}
			if got, want := cursor.WithPath(tc.path).NextPageURL(), tc.base+"cursor="+next.String()+"#"+fragment; got != want {
				t.Errorf("cursor paginator link = %q, want %q", got, want)
			}
		})
	}
}

func TestPagesStayWithinRange(t *testing.T) {
	for _, tc := range []struct {
		page pagination.Page
		want int
	}{
		{pagination.Page{Number: 0, Size: 15}, 0},
		{pagination.Page{Number: -4, Size: 0}, 0},
		{pagination.Page{Number: 3, Size: 15}, 30},
		{pagination.Page{Number: math.MaxInt, Size: 15}, (math.MaxUint32 - 1) * 15},
		{pagination.Page{Number: math.MaxInt, Size: math.MaxInt}, math.MaxInt},
	} {
		if got := tc.page.Offset(); got != tc.want {
			t.Errorf("%+v: got offset %d, want %d", tc.page, got, tc.want)
		}
	}

	if got := pagination.New([]int{}, 10, pagination.Page{Number: 0, Size: 0}).CurrentPage(); got != 1 {
		t.Errorf("page 0 is page %d", got)
	}
}

func TestASimplePaginatorKnowsOnlyWhetherMoreFollow(t *testing.T) {
	more := pagination.NewSimple([]int{4, 5, 6}, pagination.Page{Number: 2, Size: 2})
	if got := more.Items(); !cmp.Equal(got, []int{4, 5}) || !more.HasMorePages() {
		t.Errorf("got %v and more %v", got, more.HasMorePages())
	}

	want := map[string]any{
		"current_page": 2.0, "current_page_url": "/?page=2", "data": []any{4.0, 5.0}, "first_page_url": "/?page=1",
		"from": 3.0, "next_page_url": "/?page=3", "path": "/", "per_page": 2.0, "prev_page_url": "/?page=1", "to": 4.0,
	}
	if diff := cmp.Diff(want, encode(t, more)); diff != "" {
		t.Error(diff)
	}

	last := pagination.NewSimple([]int{7, 8}, pagination.Page{Number: 3, Size: 2})
	if last.HasMorePages() || last.NextPageURL() != "" {
		t.Errorf("the last page links to %q", last.NextPageURL())
	}
}

func TestACursorKeepsTheTypeOfEachValue(t *testing.T) {
	at := time.Date(2026, 11, 4, 2, 41, 0, 500, time.FixedZone("CST", -6*60*60))
	cursor := pagination.Cursor{
		Values: map[string]any{"created_at": at, "id": int64(42), "slug": "a/b c", "score": 2.5, "pinned": true, "key": []byte{0xff, 0}},
		Before: true,
	}

	text := cursor.String()
	if strings.ContainsAny(text, "+/=") {
		t.Errorf("%s isn't URL-safe base64 without padding", text)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(decoded, &fields); err != nil {
		t.Fatal(err)
	}
	wantFields := map[string]any{
		"created_at":         map[string]any{"time": "2026-11-04T02:41:00.0000005-06:00"},
		"id":                 42.0,
		"slug":               "a/b c",
		"score":              2.5,
		"pinned":             true,
		"key":                map[string]any{"bytes": "/wA="},
		"_pointsToNextItems": false,
	}
	if diff := cmp.Diff(wantFields, fields); diff != "" {
		t.Error(diff)
	}

	parsed, err := pagination.ParseCursor(text)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Values["created_at"].(time.Time).Equal(at) {
		t.Errorf("got time %v, want %v", parsed.Values["created_at"], at)
	}
	parsed.Values["created_at"] = at
	if diff := cmp.Diff(cursor, parsed); diff != "" {
		t.Error(diff)
	}
}

func TestACursorReadsLaravelsPaddedOrUnpaddedBase64(t *testing.T) {
	for _, text := range []string{"eyJpZCI6MTUsIl9wb2ludHNUb05leHRJdGVtcyI6dHJ1ZX0", "eyJpZCI6MTUsIl9wb2ludHNUb05leHRJdGVtcyI6dHJ1ZX0="} {
		cursor, err := pagination.ParseCursor(text)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(pagination.Cursor{Values: map[string]any{"id": int64(15)}}, cursor); diff != "" {
			t.Error(diff)
		}
	}
}

func TestTextThatIsntACursorIsAnError(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, text := range []string{
		"",
		"not a cursor!",
		b64(`[]`),
		b64(`{"id":1}`),
		b64(`{"_pointsToNextItems":true}`),
		b64(`{"id":1,"_pointsToNextItems":"yes"}`),
		b64(`{"id":null,"_pointsToNextItems":true}`),
		b64(`{"id":[1],"_pointsToNextItems":true}`),
		b64(`{"at":{"time":"yesterday"},"_pointsToNextItems":true}`),
		b64(`{"at":{"date":"2026-11-10"},"_pointsToNextItems":true}`),
	} {
		if cursor, err := pagination.ParseCursor(text); err == nil || !cursor.IsZero() {
			t.Errorf("%q parsed as %+v", text, cursor)
		}
	}
}

func TestACursorPaginatorLinksByCursor(t *testing.T) {
	previous := pagination.Cursor{Values: map[string]any{"id": int64(16)}, Before: true}
	next := pagination.Cursor{Values: map[string]any{"id": int64(30)}}
	posts := pagination.NewCursor([]int{16, 30}, page(t, 0, 2, "https://example.com/posts?cursor=abc"), previous, next)

	want := map[string]any{
		"data":          []any{16.0, 30.0},
		"path":          "https://example.com/posts",
		"per_page":      2.0,
		"next_cursor":   next.String(),
		"next_page_url": "https://example.com/posts?cursor=" + next.String(),
		"prev_cursor":   previous.String(),
		"prev_page_url": "https://example.com/posts?cursor=" + previous.String(),
	}
	if diff := cmp.Diff(want, encode(t, posts)); diff != "" {
		t.Error(diff)
	}

	first := pagination.NewCursor([]int{1}, pagination.Page{Size: 2}, pagination.Cursor{}, pagination.Cursor{})
	got := encode(t, first).(map[string]any)
	if got["prev_cursor"] != nil || got["next_page_url"] != nil || !first.OnFirstPage() || first.HasMorePages() {
		t.Errorf("a lone first page encodes as %v", got)
	}
}

func TestScrollMetadataNamesTheNeighboringPages(t *testing.T) {
	items := []int{1}
	cursor := pagination.Cursor{Values: map[string]any{"id": int64(3)}}
	previous := pagination.Cursor{Values: map[string]any{"id": int64(4)}, Before: true}
	for _, tc := range []struct {
		name string
		got  pagination.ScrollMetadata
		want pagination.ScrollMetadata
	}{
		{"first page", pagination.New(items, 30, pagination.Page{Size: 10}).ScrollMetadata(), pagination.ScrollMetadata{PageName: "page", CurrentPage: 1, NextPage: 2}},
		{"past the last page", pagination.New(items, 30, pagination.Page{Number: 7, Size: 10, Name: "users"}).ScrollMetadata(), pagination.ScrollMetadata{PageName: "users", PreviousPage: 3, CurrentPage: 7}},
		{"simple", pagination.NewSimple([]int{1, 2}, pagination.Page{Number: 2, Size: 1}).ScrollMetadata(), pagination.ScrollMetadata{PageName: "page", PreviousPage: 1, CurrentPage: 2, NextPage: 3}},
		{"first cursor page", pagination.NewCursor(items, pagination.Page{Size: 1}, pagination.Cursor{}, cursor).ScrollMetadata(), pagination.ScrollMetadata{PageName: "cursor", CurrentPage: 1, NextPage: cursor.String()}},
		{"later cursor page", pagination.NewCursor(items, pagination.Page{Size: 1, Cursor: cursor}, previous, pagination.Cursor{}).ScrollMetadata(), pagination.ScrollMetadata{PageName: "cursor", PreviousPage: previous.String(), CurrentPage: cursor.String()}},
	} {
		if diff := cmp.Diff(tc.want, tc.got); diff != "" {
			t.Errorf("%s: %s", tc.name, diff)
		}
	}
}

func TestMapKeepsThePages(t *testing.T) {
	posts := pagination.New([]int{1, 2}, 5, pagination.Page{Number: 2, Size: 2}).Map(func(id int) string { return "post " + string(rune('0'+id)) })
	if !cmp.Equal(posts.Items(), []string{"post 1", "post 2"}) || posts.CurrentPage() != 2 || posts.LastPage() != 3 {
		t.Errorf("got %v on page %d of %d", posts.Items(), posts.CurrentPage(), posts.LastPage())
	}
}
