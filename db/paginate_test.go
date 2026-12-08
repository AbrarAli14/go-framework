package db_test

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/pagination"
)

func postTitles(posts []Post) []string {
	titles := make([]string, len(posts))
	for i, post := range posts {
		titles[i] = post.Title
	}

	return titles
}

func TestPaginateCountsEveryRowAndReadsOnePage(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		// The page replaces the query's limit, and the count leaves it out.
		posts := db.Table("dbtest_posts").On(conn).OrderBy("votes").Limit(1)

		second, err := posts.Paginate[Post](ctx, pagination.Page{Number: 2, Size: 2})
		if err != nil {
			t.Fatal(err)
		}
		if got := postTitles(second.Items()); !cmp.Equal(got, []string{"Draft"}) || second.Total() != 3 || second.LastPage() != 2 {
			t.Errorf("page 2 holds %v of %d on %d pages, want [Draft] of 3 on 2", got, second.Total(), second.LastPage())
		}

		past, err := posts.Paginate[Post](ctx, pagination.Page{Number: 9, Size: 2})
		if err != nil || len(past.Items()) != 0 || past.Total() != 3 {
			t.Errorf("page 9 holds %v of %d (%v), want nothing of 3", past.Items(), past.Total(), err)
		}

		groups, err := db.Table("dbtest_posts").On(conn).Select("user_id").GroupBy("user_id").OrderBy("user_id").Paginate[int64](ctx, pagination.Page{Size: 10})
		if err != nil || groups.Total() != 1 || len(groups.Items()) != 1 {
			t.Errorf("grouped rows paginate as %v of %d (%v), want one group", groups.Items(), groups.Total(), err)
		}

		first, err := posts.SimplePaginate[Post](ctx, pagination.Page{Number: 1, Size: 2})
		if err != nil || !cmp.Equal(postTitles(first.Items()), []string{"Hello", "Popular"}) || !first.HasMorePages() {
			t.Errorf("simple page 1 holds %v, more: %v (%v)", postTitles(first.Items()), first.HasMorePages(), err)
		}
		last, err := posts.SimplePaginate[Post](ctx, pagination.Page{Number: 2, Size: 2})
		if err != nil || !cmp.Equal(postTitles(last.Items()), []string{"Draft"}) || last.HasMorePages() {
			t.Errorf("simple page 2 holds %v, more: %v (%v)", postTitles(last.Items()), last.HasMorePages(), err)
		}
	})
}

func TestCursorPaginateUsesTheReturnedIntegerCursor(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		votes := db.Table("dbtest_posts").Select("votes").OrderBy("votes")
		page, err := votes.CursorPaginate[int](ctx, pagination.Page{Size: 1})
		if err != nil {
			t.Fatal(err)
		}
		next, err := votes.CursorPaginate[int](ctx, pagination.Page{Size: 1, Cursor: page.NextCursor()})
		if err != nil {
			t.Fatal(err)
		}
		if got := next.Items(); !cmp.Equal(got, []int{99}) {
			t.Errorf("next page = %v, want [99]", got)
		}
	})
}

func TestCursorPaginateWalksTiedRowsForwardAndBack(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		user, err := db.Table("dbtest_users").On(conn).Value[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		for _, post := range []struct {
			title string
			at    time.Time
		}{{"A", published}, {"B", published.Add(-time.Hour)}, {"C", published.Add(-time.Hour)}, {"D", published.Add(time.Hour)}} {
			insert(t, conn, "dbtest_posts", db.Values{"user_id": user, "title": post.title, "published_at": post.at})
		}
		ids := map[string]int64{}
		all, err := db.Table("dbtest_posts").On(conn).Get[Post](ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, post := range all {
			ids[post.Title] = post.ID
		}

		// Hello, Popular, and A share a time, and B and C share another, so
		// the id decides their order. A and C have larger ids than the posts
		// they tie with.
		posts := db.Table("dbtest_posts").On(conn).WhereNotNull("published_at").OrWhere("title", "=", "nothing").Latest("published_at").OrderByDesc("id")
		read := func(cursor pagination.Cursor) *pagination.CursorPaginator[Post] {
			t.Helper()
			// A cursor reaches the next request as text in a URL.
			parsed, err := pagination.ParseCursor(cursor.String())
			if !cursor.IsZero() && err != nil {
				t.Fatal(err)
			}
			page, err := posts.CursorPaginate[Post](ctx, pagination.Page{Size: 2, Cursor: parsed})
			if err != nil {
				t.Fatal(err)
			}
			return page
		}

		var forward [][]string
		page := read(pagination.Cursor{})
		for {
			forward = append(forward, postTitles(page.Items()))
			if !page.HasMorePages() {
				break
			}
			page = read(page.NextCursor())
		}
		want := [][]string{{"D", "A"}, {"Popular", "Hello"}, {"C", "B"}}
		if diff := cmp.Diff(want, forward); diff != "" {
			t.Fatalf("pages forward differ (-want +got):\n%s", diff)
		}
		if page.NextPageURL() != "" || page.OnFirstPage() {
			t.Errorf("the last page links to %q, and is first: %v", page.NextPageURL(), page.OnFirstPage())
		}
		if got := page.PreviousCursor(); got.Values["id"] != ids["C"] || !got.Before {
			t.Errorf("the last page's previous cursor is %+v, want C's values pointing back", got)
		}

		var back [][]string
		for !page.OnFirstPage() {
			page = read(page.PreviousCursor())
			back = append(back, postTitles(page.Items()))
			if !page.HasMorePages() {
				t.Errorf("page %v read back has no next page", postTitles(page.Items()))
			}
		}
		if diff := cmp.Diff([][]string{{"Popular", "Hello"}, {"D", "A"}}, back); diff != "" {
			t.Errorf("pages back differ (-want +got):\n%s", diff)
		}
		if !strings.Contains(read(pagination.Cursor{}).NextPageURL(), "/?cursor=") {
			t.Errorf("the next page's URL is %q", read(pagination.Cursor{}).NextPageURL())
		}
	})
}

func TestCursorPaginateFiltersEveryQueryOfAUnion(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).Select("id", "title")
		for _, test := range []struct {
			union         *db.Query
			forward, back [][]string
		}{
			{
				union:   posts.Where("title", "=", "Popular").Union(posts.Where("title", "<>", "Popular")).OrderBy("id"),
				forward: [][]string{{"Hello"}, {"Popular"}, {"Draft"}},
				back:    [][]string{{"Popular"}, {"Hello"}},
			},
			{
				// The limit picks the two posts with the fewest votes before
				// the cursor leaves out the ones before it.
				union:   posts.Where("title", "=", "Popular").Union(posts.OrderBy("votes").Limit(2)).OrderBy("id"),
				forward: [][]string{{"Hello"}, {"Popular"}},
				back:    [][]string{{"Hello"}},
			},
		} {
			var forward, back [][]string
			page, err := test.union.CursorPaginate[Post](ctx, pagination.Page{Size: 1})
			for range 5 {
				if err != nil {
					t.Fatal(err)
				}
				forward = append(forward, postTitles(page.Items()))
				if !page.HasMorePages() {
					break
				}
				page, err = test.union.CursorPaginate[Post](ctx, pagination.Page{Size: 1, Cursor: page.NextCursor()})
			}
			for range 5 {
				if page.OnFirstPage() {
					break
				}
				if page, err = test.union.CursorPaginate[Post](ctx, pagination.Page{Size: 1, Cursor: page.PreviousCursor()}); err != nil {
					t.Fatal(err)
				}
				back = append(back, postTitles(page.Items()))
			}
			if diff := cmp.Diff(test.forward, forward); diff != "" {
				t.Errorf("pages forward differ (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(test.back, back); diff != "" {
				t.Errorf("pages back differ (-want +got):\n%s", diff)
			}
		}
	})
}

func TestCursorPaginateReadsTheFirstPageForAValueTheColumnRefuses(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		uuid, date := "char(36)", "date"
		if conn.Dialect() == db.Postgres {
			uuid = "uuid"
		}
		for _, statement := range []string{
			"drop table if exists dbtest_tokens",
			"create table dbtest_tokens (id " + uuid + " primary key, issued_on " + date + " not null)",
		} {
			if _, err := conn.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		for i, id := range []string{"0b5e9c1a-6d0f-4a5b-9a3e-1f2d3c4b5a61", "0b5e9c1a-6d0f-4a5b-9a3e-1f2d3c4b5a62", "0b5e9c1a-6d0f-4a5b-9a3e-1f2d3c4b5a63"} {
			if err := db.Table("dbtest_tokens").On(conn).Insert(ctx, db.Values{"id": id, "issued_on": time.Date(2026, 11, 1+i, 0, 0, 0, 0, time.UTC)}); err != nil {
				t.Fatal(err)
			}
		}

		// The rows read both columns into strings, so each cursor value
		// fits its field, but PostgreSQL refuses "abc" as a uuid or a date.
		type token struct {
			ID       string
			IssuedOn string
		}
		for _, cursor := range []map[string]any{{"id": "abc"}, {"issued_on": "abc", "id": "abc"}} {
			// In a transaction, the refused query mustn't abort the
			// transaction's later queries.
			err := db.Transaction(ctx, func(ctx context.Context) error {
				query := db.Table("dbtest_tokens").OrderBy("id")
				if len(cursor) == 2 {
					query = db.Table("dbtest_tokens").OrderBy("issued_on").OrderBy("id")
				}
				page, err := query.CursorPaginate[token](ctx, pagination.Page{Size: 2, Cursor: pagination.Cursor{Values: cursor}})
				if err != nil {
					return err
				}
				if conn.Dialect() == db.Postgres && (len(page.Items()) != 2 || page.Items()[0].ID != "0b5e9c1a-6d0f-4a5b-9a3e-1f2d3c4b5a61" || !page.OnFirstPage()) {
					t.Errorf("the cursor %v read %v, want the first page", cursor, page.Items())
				}

				_, err = db.Table("dbtest_tokens").Count(ctx)
				return err
			})
			if err != nil {
				t.Errorf("the cursor %v failed: %v", cursor, err)
			}
		}
	})
}

func TestCursorPaginateNeedsColumnsWithoutNull(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn)
		page := pagination.Page{Size: 10}

		if _, err := posts.Latest("published_at").CursorPaginate[Post](ctx, page); err == nil || !strings.Contains(err.Error(), "NULL") {
			t.Errorf("ordering by a column with NULL returned %v, want an error", err)
		}
		if _, err := posts.OrderByRaw("votes * 2").CursorPaginate[Post](ctx, page); err == nil || !strings.Contains(err.Error(), "columns only") {
			t.Errorf("a raw order returned %v, want an error", err)
		}
		// The page reads its keys itself, so a row needn't hold them.
		byVotes := posts.Select("title").OrderBy("votes")
		titled, err := byVotes.CursorPaginate[struct{ Title string }](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatal(err)
		}
		rest, err := byVotes.CursorPaginate[struct{ Title string }](ctx, pagination.Page{Size: 2, Cursor: titled.NextCursor()})
		if err != nil || len(rest.Items()) != 1 || rest.Items()[0].Title != "Draft" || titled.NextCursor().Values["votes"] != int64(99) {
			t.Errorf("rows without the ordered column paged to %v after %v (%v), want [Draft] after votes 99", rest, titled.NextCursor().Values, err)
		}

		// A query without an order pages by id, and a cursor of another
		// order reads the first page.
		other := pagination.Cursor{Values: map[string]any{"title": "Hello"}}
		first, err := posts.CursorPaginate[Post](ctx, pagination.Page{Size: 2, Cursor: other})
		if err != nil {
			t.Fatal(err)
		}
		if got := postTitles(first.Items()); !cmp.Equal(got, []string{"Hello", "Popular"}) || !first.OnFirstPage() {
			t.Errorf("a cursor of another order read %v, want the first page", got)
		}

		titles, err := posts.Select("title").OrderBy("title").CursorPaginate[string](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatal(err)
		}
		next, err := posts.Select("title").OrderBy("title").CursorPaginate[string](ctx, pagination.Page{Size: 2, Cursor: titles.NextCursor()})
		if err != nil || !cmp.Equal(next.Items(), []string{"Popular"}) {
			t.Errorf("single values page as %v then %v (%v)", titles.Items(), next.Items(), err)
		}
	})
}

func TestCursorPaginateAppliesAUnionQuerysOwnLimitFirst(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		posts := db.Table("dbtest_posts").On(conn).Select("id", "title")
		union := posts.Where("votes", "<", 100).Union(posts.Where("votes", ">", 50)).OrderBy("id")

		type row struct {
			ID    int64
			Title string
		}
		first, err := union.CursorPaginate[row](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatal(err)
		}
		second, err := union.CursorPaginate[row](ctx, pagination.Page{Size: 2, Cursor: first.NextCursor()})
		if err != nil {
			t.Fatal(err)
		}
		if got := []row{{3, "Draft"}}; !cmp.Equal(second.Items(), got) || second.HasMorePages() {
			t.Errorf("page 2 holds %v, more: %v, want %v alone", second.Items(), second.HasMorePages(), got)
		}

		back, err := union.CursorPaginate[row](ctx, pagination.Page{Size: 2, Cursor: second.PreviousCursor()})
		if got := []row{{1, "Hello"}, {2, "Popular"}}; err != nil || !cmp.Equal(back.Items(), got) {
			t.Errorf("the page before page 2 holds %v (%v), want %v", back.Items(), err, got)
		}

		nested := posts.Where("votes", ">", 400).Union(posts.Where("votes", "=", 99).Union(posts.Where("votes", "=", 12))).OrderBy("id")
		page, err := nested.CursorPaginate[row](ctx, pagination.Page{Size: 2, Cursor: first.NextCursor()})
		if got := []row{{3, "Draft"}}; err != nil || !cmp.Equal(page.Items(), got) {
			t.Errorf("page 2 of a nested union holds %v (%v), want %v", page.Items(), err, got)
		}
	})
}

func TestPaginateCountsALockedQuery(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		err := db.Transaction(ctx, func(ctx context.Context) error {
			page, err := db.Table("dbtest_posts").On(db.From(ctx)).Select("title").OrderBy("id").LockForUpdate().
				Paginate[string](ctx, pagination.Page{Number: 1, Size: 2})
			if err != nil {
				return err
			}
			if page.Total() != 3 || !cmp.Equal(page.Items(), []string{"Hello", "Popular"}) {
				t.Errorf("a locked page read %v of %d, want [Hello Popular] of 3", page.Items(), page.Total())
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestCursorPaginatePagesTextualTypesAndJSONPaths(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if err := conn.Schema().DropIfExists(ctx, "dbtest_cursor_events"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(ctx, "dbtest_cursor_events", func(table *db.Blueprint) {
			table.UUID("id").Primary()
			table.IPAddress("ip_address")
			table.JSON("meta")
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Schema().DropIfExists(context.Background(), "dbtest_cursor_events") })

		ids := []uuid.UUID{
			uuid.MustParse("019a6c1e-0001-7000-8000-000000000001"),
			uuid.MustParse("019a6c1e-0002-7000-8000-000000000002"),
			uuid.MustParse("019a6c1e-0003-7000-8000-000000000003"),
		}
		ips := []netip.Addr{
			netip.MustParseAddr("10.0.0.1"),
			netip.MustParseAddr("10.0.0.2"),
			netip.MustParseAddr("10.0.0.3"),
		}
		tiers := []string{"alpha", "beta", "gamma"}
		for i := range ids {
			if err := db.Table("dbtest_cursor_events").Insert(ctx, db.Values{
				"id":         ids[i],
				"ip_address": ips[i],
				"meta":       `{"tier":"` + tiers[i] + `"}`,
			}); err != nil {
				t.Fatal(err)
			}
		}

		type Event struct {
			ID        uuid.UUID
			IPAddress netip.Addr
		}

		// Forward and backward cursor pagination by uuid.UUID primary key.
		byID := db.Table("dbtest_cursor_events").OrderBy("id")
		first, err := byID.CursorPaginate[Event](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatalf("first page by uuid failed: %v", err)
		}
		nextCursor, err := pagination.ParseCursor(first.NextCursor().String())
		if err != nil {
			t.Fatal(err)
		}
		second, err := byID.CursorPaginate[Event](ctx, pagination.Page{Size: 2, Cursor: nextCursor})
		if err != nil {
			t.Fatalf("second page by uuid failed: %v", err)
		}
		if len(second.Items()) != 1 || second.Items()[0].ID != ids[2] {
			t.Fatalf("second page = %+v, want [%v]", second.Items(), ids[2])
		}
		prevCursor, err := pagination.ParseCursor(second.PreviousCursor().String())
		if err != nil {
			t.Fatal(err)
		}
		back, err := byID.CursorPaginate[Event](ctx, pagination.Page{Size: 2, Cursor: prevCursor})
		if err != nil {
			t.Fatalf("previous page by uuid failed: %v", err)
		}
		if len(back.Items()) != 2 || back.Items()[0].ID != ids[0] || back.Items()[1].ID != ids[1] {
			t.Fatalf("previous page = %+v, want [%v %v]", back.Items(), ids[0], ids[1])
		}

		// A malformed UUID cursor falls back to page 1.
		bad, err := byID.CursorPaginate[Event](ctx, pagination.Page{Size: 2, Cursor: pagination.Cursor{Values: map[string]any{"id": "not-a-uuid"}}})
		if err != nil || !bad.OnFirstPage() || len(bad.Items()) != 2 || bad.Items()[0].ID != ids[0] {
			t.Errorf("invalid uuid cursor read %+v (first=%v, err=%v), want first page", bad, bad != nil && bad.OnFirstPage(), err)
		}

		// Scalar struct textual type (netip.Addr) pages and validates cursors.
		byIP := db.Table("dbtest_cursor_events").Select("ip_address").OrderBy("ip_address")
		ipPage, err := byIP.CursorPaginate[netip.Addr](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatalf("first page by netip.Addr failed: %v", err)
		}
		ipNext, err := byIP.CursorPaginate[netip.Addr](ctx, pagination.Page{Size: 2, Cursor: ipPage.NextCursor()})
		if err != nil || len(ipNext.Items()) != 1 || ipNext.Items()[0] != ips[2] {
			t.Errorf("second page by netip.Addr = %v (%v), want [%v]", ipNext, err, ips[2])
		}
		ipBad, err := byIP.CursorPaginate[netip.Addr](ctx, pagination.Page{Size: 2, Cursor: pagination.Cursor{Values: map[string]any{"ip_address": "not-an-ip"}}})
		if err != nil || !ipBad.OnFirstPage() || len(ipBad.Items()) != 2 || ipBad.Items()[0] != ips[0] {
			t.Errorf("invalid netip.Addr cursor read %v (%v), want first page", ipBad, err)
		}

		// Ordering by a JSON path works with cursor pagination.
		byTier := db.Table("dbtest_cursor_events").OrderBy("meta->tier").OrderBy("id")
		tierFirst, err := byTier.CursorPaginate[Event](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatalf("first page by JSON path failed: %v", err)
		}
		tierSecond, err := byTier.CursorPaginate[Event](ctx, pagination.Page{Size: 2, Cursor: tierFirst.NextCursor()})
		if err != nil || len(tierSecond.Items()) != 1 || tierSecond.Items()[0].ID != ids[2] {
			t.Errorf("second page by JSON path = %v (%v), want [%v]", tierSecond, err, ids[2])
		}
	})
}

func TestCursorPaginateWalksMixedDirectionsForwardAndBack(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_cursor_orders", func(table *db.Blueprint) {
			table.ID()
			table.Integer("total")
		})
		for _, total := range []int{30, 10, 20, 10, 30, 20, 10} {
			insert(t, conn, "dbtest_cursor_orders", db.Values{"total": total})
		}

		orders := db.Table("dbtest_cursor_orders").Select("id").OrderBy("total").OrderByDesc("id")
		want, err := orders.Pluck[int64](ctx, "id")
		if err != nil {
			t.Fatal(err)
		}
		read := func(cursor pagination.Cursor) *pagination.CursorPaginator[int64] {
			t.Helper()
			page, err := orders.CursorPaginate[int64](ctx, pagination.Page{Size: 2, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			return page
		}

		var forward []int64
		page := read(pagination.Cursor{})
		for {
			forward = append(forward, page.Items()...)
			if !page.HasMorePages() {
				break
			}
			page = read(page.NextCursor())
		}
		if diff := cmp.Diff(want, forward); diff != "" {
			t.Fatalf("pages forward differ from the whole order (-want +got):\n%s", diff)
		}

		back := page.Items()
		for !page.OnFirstPage() {
			page = read(page.PreviousCursor())
			back = append(slices.Clone(page.Items()), back...)
		}
		if diff := cmp.Diff(want, back); diff != "" {
			t.Errorf("pages back differ from the whole order (-want +got):\n%s", diff)
		}
	})
}

func TestCursorPaginateReadsOnlyThePageDeepInTheOrderOnPostgres(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		if conn.Dialect() != db.Postgres {
			t.Skip("reads PostgreSQL's statistics for the transaction")
		}
		ctx := conn.Context(t.Context())
		create(t, conn, "dbtest_cursor_orders", func(table *db.Blueprint) {
			table.ID()
			table.Timestamp("placed_at")
			table.String("note")
			table.Index("placed_at", "id")
		})
		if _, err := conn.Exec(ctx, "insert into dbtest_cursor_orders (placed_at, note) select cast(? as timestamp) + n * interval '1 minute', 'note' from generate_series(1, 10000) as n", published); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, "analyze dbtest_cursor_orders"); err != nil {
			t.Fatal(err)
		}

		type Order struct {
			ID       int64
			PlacedAt time.Time
			Note     string
		}
		// The cursor stands halfway down the newest-first order, past 5,000 rows.
		cursor := pagination.Cursor{Values: map[string]any{"placed_at": published.Add(5000 * time.Minute), "id": int64(5000)}}
		err := db.Transaction(ctx, func(ctx context.Context) error {
			page, err := db.Table("dbtest_cursor_orders").Latest("placed_at").OrderByDesc("id").CursorPaginate[Order](ctx, pagination.Page{Size: 10, Cursor: cursor})
			if err != nil {
				return err
			}
			if items := page.Items(); len(items) != 10 || items[0].ID != 4999 || items[9].ID != 4990 {
				t.Errorf("the page holds %+v, want orders 4999 to 4990", items)
			}

			read, err := db.Select[int64](ctx, "select seq_tup_read + idx_tup_fetch from pg_stat_xact_user_tables where relname = ?", "dbtest_cursor_orders")
			if err != nil {
				return err
			}
			// The page's 10 rows, the row that shows another page follows, and
			// the cursor's own row, where the scan starts.
			if len(read) != 1 || read[0] > 12 {
				t.Errorf("reading a page of 10 read %v rows, want 12 rather than the 5,000 before the cursor", read)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestScalarPaginationReadsKeyColumnsByTheirOwnType(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())

		// ChunkByID with a scalar selection whose type differs from the key column.
		var publishedCount int
		for chunk, err := range db.Table("dbtest_posts").Select("published_at").ChunkByID[*time.Time](ctx, 2, "id") {
			if err != nil {
				t.Fatalf("ChunkByID[*time.Time] selecting published_at failed: %v", err)
			}
			publishedCount += len(chunk)
		}
		if publishedCount != 3 {
			t.Errorf("ChunkByID[*time.Time] read %d rows, want 3", publishedCount)
		}

		// ChunkByID[string] with a non-string key column reads and binds the key as its own type.
		var titles []string
		for chunk, err := range db.Table("dbtest_posts").Select("title as label").ChunkByID[string](ctx, 2, "id") {
			if err != nil {
				t.Fatalf("ChunkByID[string] selecting title failed: %v", err)
			}
			titles = append(titles, chunk...)
		}
		if !cmp.Equal(titles, []string{"Hello", "Popular", "Draft"}) {
			t.Errorf("ChunkByID[string] got %v, want [Hello Popular Draft]", titles)
		}

		// ChunkByID[string] chunked by votes (12, 99, 500) preserves numeric ordering instead of comparing "99" > "500".
		var byVotes []string
		for chunk, err := range db.Table("dbtest_posts").Select("title").ChunkByID[string](ctx, 2, "votes") {
			if err != nil {
				t.Fatalf("ChunkByID[string] by votes failed: %v", err)
			}
			byVotes = append(byVotes, chunk...)
		}
		if !cmp.Equal(byVotes, []string{"Hello", "Popular", "Draft"}) {
			t.Errorf("ChunkByID[string] by votes got %v, want [Hello Popular Draft]", byVotes)
		}

		// CursorPaginate selecting a scalar column while ordering by columns of other types.
		timesPage1, err := db.Table("dbtest_posts").Select("published_at").OrderBy("id").CursorPaginate[*time.Time](ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatalf("CursorPaginate[*time.Time] page 1 failed: %v", err)
		}
		timesPage2, err := db.Table("dbtest_posts").Select("published_at").OrderBy("id").CursorPaginate[*time.Time](ctx, pagination.Page{Size: 2, Cursor: timesPage1.NextCursor()})
		if err != nil {
			t.Fatalf("CursorPaginate[*time.Time] page 2 failed: %v", err)
		}
		if len(timesPage1.Items()) != 2 || len(timesPage2.Items()) != 1 || timesPage2.Items()[0] != nil {
			t.Errorf("CursorPaginate[*time.Time] pages = %v, %v, want 2 items then [nil]", timesPage1.Items(), timesPage2.Items())
		}

		// Multi-column order where none matches the scalar row type (votes by title, id).
		votesQuery := db.Table("dbtest_posts").Select("votes").OrderBy("title").OrderBy("id")
		v1, err := votesQuery.CursorPaginate[int](ctx, pagination.Page{Size: 1})
		if err != nil {
			t.Fatalf("votes page 1 failed: %v", err)
		}
		v2, err := votesQuery.CursorPaginate[int](ctx, pagination.Page{Size: 1, Cursor: v1.NextCursor()})
		if err != nil {
			t.Fatalf("votes page 2 failed: %v", err)
		}
		v3, err := votesQuery.CursorPaginate[int](ctx, pagination.Page{Size: 1, Cursor: v2.NextCursor()})
		if err != nil {
			t.Fatalf("votes page 3 failed: %v", err)
		}
		if got := []int{v1.Items()[0], v2.Items()[0], v3.Items()[0]}; !cmp.Equal(got, []int{500, 12, 99}) {
			t.Errorf("CursorPaginate[int] ordered by title, id = %v, want [500 12 99]", got)
		}
		back, err := votesQuery.CursorPaginate[int](ctx, pagination.Page{Size: 1, Cursor: v2.PreviousCursor()})
		if err != nil || !cmp.Equal(back.Items(), []int{500}) {
			t.Errorf("CursorPaginate[int] backward from page 2 = %v (%v), want [500]", back.Items(), err)
		}

		// Multi-column order where the first order column matches the scalar type and id does not.
		titlesQuery := db.Table("dbtest_posts").Select("dbtest_posts.title as heading").OrderBy("title").OrderBy("id")
		t1, err := titlesQuery.CursorPaginate[string](ctx, pagination.Page{Size: 1})
		if err != nil {
			t.Fatalf("titles page 1 failed: %v", err)
		}
		t2, err := titlesQuery.CursorPaginate[string](ctx, pagination.Page{Size: 1, Cursor: t1.NextCursor()})
		if err != nil {
			t.Fatalf("titles page 2 failed: %v", err)
		}
		if !cmp.Equal(t1.Items(), []string{"Draft"}) || !cmp.Equal(t2.Items(), []string{"Hello"}) {
			t.Errorf("CursorPaginate[string] ordered by title, id = %v, %v, want [Draft], [Hello]", t1.Items(), t2.Items())
		}

		// Single matching scalar column still rejects a mismatched tampered cursor.
		tampered, err := db.Table("dbtest_posts").Select("votes").OrderBy("votes").CursorPaginate[int](ctx, pagination.Page{
			Size:   1,
			Cursor: pagination.Cursor{Values: map[string]any{"votes": "abc"}},
		})
		if err != nil || !cmp.Equal(tampered.Items(), []int{12}) {
			t.Errorf("tampered cursor returned %v (%v), want first page [12]", tampered.Items(), err)
		}
	})
}
