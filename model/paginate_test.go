package model_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/pagination"
)

func TestModelQueriesPaginate(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		popular := model.Query[Post]().Scope(Published).OrderByDesc("votes")

		second, err := popular.Paginate(ctx, pagination.Page{Number: 2, Size: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got := titles(second.Items()); !cmp.Equal(got, []string{"Hello"}) || second.Total() != 2 {
			t.Errorf("page 2 holds %v of %d, want [Hello] of 2", got, second.Total())
		}

		first, err := popular.SimplePaginate(ctx, pagination.Page{Size: 1})
		if err != nil || !cmp.Equal(titles(first.Items()), []string{"Popular"}) || !first.HasMorePages() {
			t.Errorf("the simple first page holds %v, more: %v (%v)", titles(first.Items()), first.HasMorePages(), err)
		}
	})
}

func TestModelQueriesCursorPaginateByQualifiedColumns(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		// Create stamps every post in the same second, so the ID decides.
		newest := model.Query[Post]().Latest("created_at").Latest("id")

		first, err := newest.CursorPaginate(ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatal(err)
		}
		next, err := pagination.ParseCursor(first.NextCursor().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := next.Values["modeltest_posts.created_at"]; !ok {
			t.Errorf("the cursor holds %v, want columns named as the order names them", next.Values)
		}

		second, err := newest.CursorPaginate(ctx, pagination.Page{Size: 2, Cursor: next})
		if err != nil {
			t.Fatal(err)
		}
		if got := [][]string{titles(first.Items()), titles(second.Items())}; !cmp.Equal(got, [][]string{{"Draft", "Popular"}, {"Hello"}}) {
			t.Errorf("the pages hold %v", got)
		}

		back, err := newest.CursorPaginate(ctx, pagination.Page{Size: 2, Cursor: second.PreviousCursor()})
		if err != nil || !cmp.Equal(titles(back.Items()), []string{"Draft", "Popular"}) || !back.OnFirstPage() {
			t.Errorf("the page before holds %v, first: %v (%v)", titles(back.Items()), back.OnFirstPage(), err)
		}

		// A model query without an order pages by ID.
		byID, err := model.Query[Post]().CursorPaginate(ctx, pagination.Page{Size: 2})
		if err != nil || !cmp.Equal(titles(byID.Items()), []string{"Hello", "Popular"}) {
			t.Errorf("an unordered query's first page holds %v (%v)", titles(byID.Items()), err)
		}
	})
}

func TestModelQueriesCursorPaginateByCustomPrimaryKeyColumn(t *testing.T) {
	type customKeyPost struct {
		ID    int64  `db:"post_id"`
		Title string `db:"title"`
	}

	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		for _, stmt := range []string{
			"drop table if exists custom_key_posts",
			"create table custom_key_posts (post_id integer primary key, title text not null)",
		} {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		for _, row := range []customKeyPost{{ID: 1, Title: "Alpha"}, {ID: 2, Title: "Beta"}, {ID: 3, Title: "Gamma"}} {
			if err := model.Create(ctx, &row); err != nil {
				t.Fatal(err)
			}
		}

		first, err := model.Query[customKeyPost]().CursorPaginate(ctx, pagination.Page{Size: 2})
		if err != nil {
			t.Fatalf("first page failed: %v", err)
		}
		if got := []string{first.Items()[0].Title, first.Items()[1].Title}; !cmp.Equal(got, []string{"Alpha", "Beta"}) {
			t.Errorf("first page = %v, want [Alpha Beta]", got)
		}

		second, err := model.Query[customKeyPost]().CursorPaginate(ctx, pagination.Page{Size: 2, Cursor: first.NextCursor()})
		if err != nil {
			t.Fatalf("second page failed: %v", err)
		}
		if len(second.Items()) != 1 || second.Items()[0].Title != "Gamma" {
			t.Errorf("second page = %+v, want [Gamma]", second.Items())
		}

		back, err := model.Query[customKeyPost]().OrderBy("title").Reorder().CursorPaginate(ctx, pagination.Page{Size: 2, Cursor: second.PreviousCursor()})
		if err != nil {
			t.Fatalf("previous page after Reorder failed: %v", err)
		}
		if len(back.Items()) != 2 || back.Items()[0].Title != "Alpha" || back.Items()[1].Title != "Beta" {
			t.Errorf("previous page = %+v, want [Alpha Beta]", back.Items())
		}
	})
}
