package search_test

import (
	"context"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/search"
)

// task is a team's task, which searches filter by team, owner, category,
// rating, and due date.
type task struct {
	ID        int64     `json:"id"`
	TeamID    int64     `json:"team_id" search:"filterable"`
	OwnerID   int64     `json:"owner_id" search:"filterable"`
	Title     string    `json:"title" search:"text"`
	Category  string    `json:"category" search:"filterable"`
	Rating    *int64    `json:"rating" search:"filterable"`
	DueAt     time.Time `json:"due_at" search:"filterable"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (task) TableName() string { return "searchtest_tasks" }

func createTasks(t *testing.T, conn *db.DB) {
	t.Helper()
	schema := conn.Schema()
	if err := schema.DropIfExists(t.Context(), "searchtest_tasks"); err != nil {
		t.Fatal(err)
	}
	if err := schema.Create(t.Context(), "searchtest_tasks", func(table *db.Blueprint) {
		table.ID()
		table.BigInteger("team_id")
		table.BigInteger("owner_id")
		table.String("title")
		table.String("category")
		table.BigInteger("rating").Nullable()
		table.Timestamp("due_at")
		table.Timestamps()
	}); err != nil {
		t.Fatal(err)
	}
}

func seedTasks(t *testing.T, ctx context.Context) {
	t.Helper()
	rating := func(n int64) *int64 { return &n }
	for i, row := range []task{
		{TeamID: 1, OwnerID: 5, Title: "Grind coffee task", Category: "coffee", Rating: rating(5)},
		{TeamID: 1, OwnerID: 5, Title: "Brew tea task", Category: "tea"},
		{TeamID: 2, OwnerID: 7, Title: "Coffee review task", Category: "coffee", Rating: rating(3)},
		{TeamID: 1, OwnerID: 7, Title: "Write notes task", Category: "notes", Rating: rating(1)},
	} {
		row.DueAt = time.Date(2026, 11, 1+i, 0, 0, 0, 0, time.UTC)
		if err := model.Create(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
}

// filterCase is a search of the seeded tasks and the titles it finds.
type filterCase struct {
	name  string
	query *search.Builder[task]
	want  []string
}

func filterCases() []filterCase {
	tasks := search.Query[task]("task")
	due := func(day int) time.Time { return time.Date(2026, 11, day, 0, 0, 0, 0, time.UTC) }
	return []filterCase{
		{"team 1 and coffee", tasks.WhereEq("team_id", 1).WhereEq("category", "coffee"), []string{"Grind coffee task"}},
		{"not coffee", tasks.WhereNe("category", "coffee"), []string{"Brew tea task", "Write notes task"}},
		{"coffee or tea", tasks.WhereIn("category", []string{"coffee", "tea"}), []string{"Brew tea task", "Coffee review task", "Grind coffee task"}},
		{"not owner 5", tasks.WhereNotIn("owner_id", []int64{5}), []string{"Coffee review task", "Write notes task"}},
		{"rated 2 to 4", tasks.WhereGe("rating", 2).WhereLt("rating", 5), []string{"Coffee review task"}},
		{"due by November 2", tasks.WhereLe("due_at", due(2)), []string{"Brew tea task", "Grind coffee task"}},
		{"due after November 2", tasks.WhereGt("due_at", due(2)), []string{"Coffee review task", "Write notes task"}},
		{"due before November 2", tasks.WhereLt("due_at", due(2)), []string{"Grind coffee task"}},
	}
}

func TestFiltersKeepTheTasksThatPassEveryOne(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		createTasks(t, conn)
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{task{}}})
		ctx := client.Context()
		seedTasks(t, ctx)

		for _, test := range filterCases() {
			found, err := test.query.Get(ctx)
			if got := sortedTitles(found); err != nil || !slices.Equal(got, test.want) {
				t.Errorf("%s found %q (%v), want %q", test.name, got, err, test.want)
			}
		}
	})
}

// TestEnginesFilterForReal checks the filter cases on each live engine, which
// refuse text ranges on Typesense.
func TestEnginesFilterForReal(t *testing.T) {
	for _, engine := range liveEngines {
		t.Run(engine.name, func(t *testing.T) {
			if !engine.available() {
				t.Skip("the engine's URL or key isn't set, or Turbopuffer runs without -v")
			}
			prefix := randomPrefix()
			cfg := sqliteConfig(t, createTables, createTasks)
			cfg.Search.Engine, cfg.Search.Prefix = engine.name, prefix
			engine.configure(cfg)
			client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{task{}}})
			ctx := client.Context()
			cleanUp(t, ctx, engine.name, engine.engine(cfg), prefix+"searchtest_tasks")
			client.Command("search:index").AssertSuccessful()
			seedTasks(t, ctx)

			for _, test := range filterCases() {
				eventuallySorted(t, ctx, test.name, test.query, test.want)
			}
			// Meilisearch and Turbopuffer compare text ranges; Typesense only
			// compares text for equality.
			categories := search.Query[task]("task").WhereGt("category", "m")
			if engine.name == "typesense" {
				if _, err := categories.Get(ctx); err == nil || !strings.Contains(err.Error(), "only for equality") {
					t.Errorf("a text range returned %v, want Typesense's equality error", err)
				}
			} else {
				eventuallySorted(t, ctx, "the categories after m", categories, []string{"Brew tea task", "Write notes task"})
			}
		})
	}
}

// uuid is a UUID, such as 0193b000-7cc3-7a10-8f00-000000000001, which marshals
// to its canonical text.
type uuid [16]byte

func (u uuid) MarshalText() ([]byte, error) {
	h := hex.EncodeToString(u[:])
	return []byte(h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]), nil
}

func (u *uuid) UnmarshalText(text []byte) error {
	plain := strings.ReplaceAll(string(text), "-", "")
	if len(text) != 36 || len(plain) != 32 {
		return fmt.Errorf("%q isn't a UUID", text)
	}
	_, err := hex.Decode(u[:], []byte(plain))
	return err
}

func (u uuid) Value() (driver.Value, error) {
	text, err := u.MarshalText()
	return string(text), err
}

func (u *uuid) Scan(src any) error {
	switch src := src.(type) {
	case string:
		return u.UnmarshalText([]byte(src))
	case []byte:
		return u.UnmarshalText(src)
	}

	return fmt.Errorf("can't scan %T into a uuid", src)
}

func (u uuid) String() string {
	text, _ := u.MarshalText()
	return string(text)
}

// uuidv7 returns a version 7 UUID of the millisecond ms whose random bits
// end with n, as two UUIDs made a moment apart share all but their last
// group.
func uuidv7(ms uint64, n byte) uuid {
	var u uuid
	for i := range 6 {
		u[i] = byte(ms >> (40 - 8*i))
	}
	u[6], u[7], u[8], u[15] = 0x7a, 0x10, 0x8f, n

	return u
}

// ticket has a UUID key.
type ticket struct {
	ID        uuid      `json:"id"`
	Subject   string    `json:"subject" search:"text"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (ticket) TableName() string { return "searchtest_tickets" }

// documented is a ticket whose document struct tags its key text, which a
// search doesn't match.
type documented struct {
	ID        uuid      `json:"id"`
	Subject   string    `json:"subject"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ticketDocument struct {
	ID      uuid   `search:"text"`
	Subject string `search:"text"`
}

func (documented) TableName() string   { return "searchtest_tickets" }
func (documented) SearchIndex() string { return "documented_tickets" }

func (d documented) SearchDocument(context.Context) (ticketDocument, error) {
	return ticketDocument{ID: d.ID, Subject: d.Subject}, nil
}

func TestUUIDKeysFilterAndComeBackTyped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		a, b := uuidv7(1733000000000, 1), uuidv7(1733000000000, 2)
		if err := conn.Schema().DropIfExists(t.Context(), "searchtest_tickets"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(t.Context(), "searchtest_tickets", func(table *db.Blueprint) {
			table.String("id").Primary()
			table.String("subject")
			table.Timestamps()
		}); err != nil {
			t.Fatal(err)
		}
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: drivers, Searchable: []any{ticket{}}})
		ctx := client.Context()
		for _, row := range []ticket{{ID: a, Subject: "Printer jammed"}, {ID: b, Subject: "Printer offline"}, {ID: uuidv7(1733000000001, 1), Subject: "Duplicate of " + b.String()}} {
			if err := model.Create(ctx, &row); err != nil {
				t.Fatal(err)
			}
		}

		found, err := search.Query[ticket]("printer").WhereIn("id", []uuid{a}).Get(ctx)
		if got := subjects(found); err != nil || !slices.Equal(got, []string{"Printer jammed"}) {
			t.Errorf("the printer tickets with a's key are %q, %v, want a's", got, err)
		}
		keys, err := search.Query[ticket]("printer").Keys(ctx)
		if err != nil || !slices.Equal(keys, []any{b, a}) {
			t.Errorf("the printer tickets' keys are %v, %v, want b's and a's uuids", keys, err)
		}
		// Searching a key's text matches only text fields, not the key itself.
		found, err = search.Query[ticket](b.String()).Get(ctx)
		if got := subjects(found); err != nil || !slices.Equal(got, []string{"Duplicate of " + b.String()}) {
			t.Errorf("searching b's key found %q, %v, want only the ticket whose subject holds it", got, err)
		}
	})
}

func subjects(tickets []ticket) []string {
	got := []string{}
	for _, row := range tickets {
		got = append(got, row.Subject)
	}

	return got
}
