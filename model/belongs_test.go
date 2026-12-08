package model_test

import (
	"database/sql/driver"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/model"
)

func TestWhereBelongsToKeepsTheParentsModels(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		b := related(t, conn)
		ctx := conn.Context(t.Context())

		articles, err := model.Query[Article]().WhereBelongsTo("user", &b.abigail).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Guest"}, names(articles, articleTitle)); diff != "" {
			t.Errorf("Abigail's articles differ (-want +got):\n%s", diff)
		}

		// A belongs_to with an owner key compares with that column.
		authored, err := model.Query[Article]().WhereBelongsTo("author", &b.abigail).OrWhereBelongsTo("author", &b.nuno).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Second"}, names(authored, articleTitle)); diff != "" {
			t.Errorf("the articles authored by Abigail or Nuno differ (-want +got):\n%s", diff)
		}
	})
}

func TestWhereBelongsToAMorphParentComparesItsType(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		conn, b := morphed(t, conn)
		ctx := conn.Context(t.Context())

		// Intro and the clip share an ID, so only the type tells them apart.
		onIntro, err := model.Query[Remark]().WhereBelongsTo("commentable", &b.intro).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"First", "Second"}, names(onIntro, remarkBody)); diff != "" {
			t.Errorf("the remarks on Intro differ (-want +got):\n%s", diff)
		}
		onClip, err := model.Query[Remark]().WhereBelongsTo("commentable", &b.clip).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Nice"}, names(onClip, remarkBody)); diff != "" {
			t.Errorf("the remarks on the clip differ (-want +got):\n%s", diff)
		}
	})
}

func TestWhereBelongsToPanicsOnTheWrongParent(t *testing.T) {
	for name, call := range map[string]func(){
		"another model":  func() { model.Query[Article]().WhereBelongsTo("user", &Tag{ID: 1}) },
		"has_many":       func() { model.Query[User]().WhereBelongsTo("articles", &Article{ID: 1}) },
		"not a pointer":  func() { model.Query[Article]().WhereBelongsTo("user", User{ID: 1}) },
		"no morph model": func() { model.Query[Remark]().WhereBelongsTo("commentable", &Tag{ID: 1}) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("WhereBelongsTo didn't panic")
				}
			}()
			call()
		})
	}
}

func TestOrHasJoinsTheExistenceConditionWithOr(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		b := related(t, conn)
		ctx := conn.Context(t.Context())

		// Nuno has no articles, Abigail has one, and only Taylor a profile.
		users, err := model.Query[User]().Where("name", "=", "Nuno").OrHas("profile").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Nuno", "Taylor"}, names(users, userName)); diff != "" {
			t.Errorf("Nuno or the users with a profile differ (-want +got):\n%s", diff)
		}

		popular := func(q *model.Builder[Article]) *model.Builder[Article] { return q.Where("votes", ">", 20) }
		users, err = model.Query[User]().Where("id", "=", b.abigail.ID).OrWhereHas("articles", popular).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Taylor"}, names(users, userName)); diff != "" {
			t.Errorf("Abigail or the users with a popular article differ (-want +got):\n%s", diff)
		}

		users, err = model.Query[User]().Where("id", "=", b.taylor.ID).OrDoesntHave("articles").Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Nuno", "Taylor"}, names(users, userName)); diff != "" {
			t.Errorf("Taylor or the users without articles differ (-want +got):\n%s", diff)
		}

		users, err = model.Query[User]().Where("id", "=", b.nuno.ID).OrWhereDoesntHave("articles", popular).Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Abigail", "Nuno"}, names(users, userName)); diff != "" {
			t.Errorf("Nuno or the users without a popular article differ (-want +got):\n%s", diff)
		}
	})
}

func TestFindManyReturnsTheModelsWithTheKeys(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		hello, draft := find(t, conn, "hello"), find(t, conn, "draft")

		posts, err := model.Query[Post]().OrderBy("title").FindMany(ctx, []int64{draft.ID, hello.ID, 9999})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{"Draft", "Hello"}, titles(posts)); diff != "" {
			t.Errorf("FindMany's posts differ (-want +got):\n%s", diff)
		}
		none, err := model.FindMany[Post](ctx, []int64{})
		if err != nil || len(none) != 0 {
			t.Errorf("FindMany of no keys returned %v (%v), want none", none, err)
		}
	})
}

type Settings struct {
	Theme         string `json:"theme"`
	Notifications bool   `json:"notifications"`
}

type Member struct {
	ID          int64
	Name        string
	Preferences db.JSON[Settings]
	UpdatedAt   *time.Time
}

func (Member) TableName() string { return "modeltest_members" }

func TestUpdateWritesOneKeyOfAJSONColumn(t *testing.T) {
	each(t, func(t *testing.T, conn *db.DB) {
		ctx := conn.Context(t.Context())
		schema := conn.Schema()
		if err := schema.DropIfExists(ctx, "modeltest_members"); err != nil {
			t.Fatal(err)
		}
		err := schema.Create(ctx, "modeltest_members", func(table *db.Blueprint) {
			table.ID()
			table.String("name")
			table.JSON("preferences")
			table.Timestamp("updated_at").Nullable()
		})
		if err != nil {
			t.Fatal(err)
		}

		taylor := Member{Name: "Taylor", Preferences: db.JSON[Settings]{V: Settings{Theme: "light", Notifications: true}}}
		other := Member{Name: "Abigail", Preferences: db.JSON[Settings]{V: Settings{Theme: "light", Notifications: true}}}
		for _, m := range []*Member{&taylor, &other} {
			if err := model.Create(ctx, m); err != nil {
				t.Fatal(err)
			}
		}

		if err := model.Update(ctx, &taylor, db.Values{"preferences->theme": "dark", "name": "Taylor Otwell"}); err != nil {
			t.Fatal(err)
		}
		want := Settings{Theme: "dark", Notifications: true}
		if taylor.Preferences.V != want || taylor.Name != "Taylor Otwell" || taylor.UpdatedAt == nil {
			t.Errorf("after the update, the model holds %+v, want the dark theme kept with notifications", taylor)
		}
		stored, err := model.Fresh(ctx, &taylor)
		if err != nil || stored.Preferences.V != want {
			t.Errorf("the stored preferences are %+v (%v), want %+v", stored.Preferences.V, err, want)
		}
		if untouched, _ := model.Fresh(ctx, &other); untouched.Preferences.V.Theme != "light" {
			t.Errorf("the update changed another member's theme to %q", untouched.Preferences.V.Theme)
		}

		// A query writes the key on every matching row.
		if _, err := model.Query[Member]().Update(ctx, db.Values{"preferences->notifications": false}); err != nil {
			t.Fatal(err)
		}
		if fresh, _ := model.Fresh(ctx, &other); fresh.Preferences.V != (Settings{Theme: "light"}) {
			t.Errorf("after the query update, Abigail's preferences are %+v", fresh.Preferences.V)
		}

		defer func() {
			if recover() == nil {
				t.Error("a JSON path on a column the model doesn't have didn't panic")
			}
		}()
		_ = model.Update(ctx, &taylor, db.Values{"prefs->theme": "dark"})
	})
}

// AccountID is a key that the database stores as text, as a UUID type
// does.
type AccountID [4]byte

func (id AccountID) Value() (driver.Value, error) { return hex.EncodeToString(id[:]), nil }

type Account struct {
	ID AccountID
}

type Invoice struct {
	ID        int64
	AccountID AccountID
	Account   *Account `model:"belongs_to"`
}

func TestAssociateCopiesAKeyThatIsADriverValuer(t *testing.T) {
	account := Account{ID: AccountID{0xca, 0xfe, 0xf0, 0x0d}}
	var invoice Invoice
	model.Associate(&invoice, "account", &account)

	if invoice.AccountID != account.ID || invoice.Account == nil || *invoice.Account != account {
		t.Errorf("the invoice is %+v, want account_id %v and the account", invoice, account.ID)
	}
}

type TeamCode string

type CoercedTeam struct {
	ID   int
	Code TeamCode
}

type CoercedMember struct {
	ID       int64
	TeamID   *int64
	Team     *CoercedTeam `model:"belongs_to"`
	TeamCode *string
	ByCode   *CoercedTeam `model:"belongs_to,foreign_key=team_code,owner_key=code"`
}

func TestAssociateCoercesKeysIntoNullablePointerFields(t *testing.T) {
	team := CoercedTeam{ID: 7, Code: "core"}
	var member CoercedMember

	model.Associate(&member, "team", &team)
	if member.TeamID == nil || *member.TeamID != 7 {
		t.Errorf("TeamID = %v, want *7", member.TeamID)
	}

	model.Associate(&member, "by_code", &team)
	if member.TeamCode == nil || *member.TeamCode != "core" {
		t.Errorf("TeamCode = %v, want *\"core\"", member.TeamCode)
	}
}
