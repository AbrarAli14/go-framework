package laravel

import (
	"strings"
	"testing"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
)

// databaseCacheApplication returns an application on an in-memory SQLite
// database that has the cache's tables.
func databaseCacheApplication(t *testing.T) *App {
	t.Helper()
	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.Database.URL = "sqlite::memory:"
	app, err := New(Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := cache.CreateTables(app.Context(t.Context())); err != nil {
		t.Fatal(err)
	}

	return app
}

func TestCacheClearEmptiesTheStoreItIsGiven(t *testing.T) {
	app := databaseCacheApplication(t)
	ctx := app.Context(t.Context())
	if err := cache.Put(ctx, "greeting", "hello", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := cache.Use("database").Put(ctx, "report", "monthly", time.Hour); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runCommand(t, app, "cache:clear", "database")
	if err != nil || stderr != "Cache store `database` cleared.\n" {
		t.Errorf("cache:clear database printed %q (%v), want %q", stderr, err, "Cache store `database` cleared.\n")
	}
	if has, _ := cache.Use("database").Has(ctx, "report"); has {
		t.Error("cache:clear database kept the database store's value")
	}
	if has, _ := cache.Has(ctx, "greeting"); !has {
		t.Error("cache:clear database emptied the memory store too")
	}

	if _, _, err := runCommand(t, app, "cache:clear", "nowhere"); err == nil || !strings.Contains(err.Error(), `"nowhere", which isn't a cache store`) {
		t.Errorf("cache:clear nowhere returned %v, want an error that the store doesn't exist", err)
	}
}

func TestCachePruneDeletesExpiredRows(t *testing.T) {
	app := databaseCacheApplication(t)
	ctx := app.Context(t.Context())
	store := cache.Use("database")
	if err := store.Put(ctx, "stale", "old", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "fresh", "new", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec(t.Context(), `update cache set expiration = '2000-01-01 00:00:00' where "key" like '%stale'`); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runCommand(t, app, "cache:prune", "database")
	if want := "Expired entries pruned from cache store `database`.\n"; err != nil || stderr != want {
		t.Errorf("cache:prune database printed %q (%v), want %q", stderr, err, want)
	}
	rows, err := db.Table("cache").On(app.db).Count(t.Context())
	if err != nil || rows != 1 {
		t.Errorf("the cache table has %d rows (%v), want only the fresh one", rows, err)
	}

	_, stderr, err = runCommand(t, app, "cache:prune")
	if want := "Cache store `memory` expires its entries itself, so there's nothing to prune.\n"; err != nil || stderr != want {
		t.Errorf("cache:prune on the memory store printed %q (%v), want %q", stderr, err, want)
	}
}
