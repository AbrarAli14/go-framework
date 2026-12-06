// Package sqlite provides Laravel's SQLite driver, built on modernc.org/sqlite,
// a pure Go implementation that needs no C compiler. Register [Driver] in your
// application options to connect to sqlite: URLs:
//
//	laravel.Options{
//		Drivers: []db.Driver{sqlite.Driver},
//	}
//
// Relative paths such as sqlite:storage/database.sqlite resolve against the
// application's base path. Absolute paths such as sqlite:///var/data/app.sqlite
// open directly, and sqlite::memory: opens an in-memory database that lasts for
// the lifetime of the pool. An in-memory pool holds one connection, so a query
// outside an active transaction waits until that transaction ends or its
// context is canceled.
//
// Connections enable foreign key enforcement, a five-second busy timeout, UTC
// timestamp formatting, immediate write transactions, and WAL journaling for
// file-backed databases. A double-quoted name is always an identifier, so a
// misspelled column fails instead of reading as text.
package sqlite

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"

	"go.laravel.com/db"
)

// Driver is the [db.Driver] implementation for SQLite databases.
var Driver db.Driver = driver{}

type driver struct{}

func (driver) Schemes() []string {
	return []string{"sqlite"}
}

// Open creates the database file when it doesn't exist, but not its
// directory. Connections enforce foreign keys, wait up to five seconds for
// a lock, and start transactions that write with a write lock, so two
// transactions don't deadlock upgrading their locks. Times are written in
// UTC, since SQLite compares them as text.
func (driver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	rest := strings.TrimPrefix(cfg.URL[len("sqlite:"):], "//")
	path, query, _ := strings.Cut(rest, "?")

	params, err := url.ParseQuery(query)
	if err != nil {
		return nil, 0, err
	}
	params.Add("_pragma", "foreign_keys(1)")
	params.Add("_pragma", "busy_timeout(5000)")
	params.Set("_time_format", "sqlite")
	params.Set("_timezone", "UTC")
	params.Set("_txlock", "immediate")
	// A double-quoted name is an identifier, never text: by default SQLite
	// reads an unknown "column" as the string 'column'.
	params.Set("_dqs", "0")

	memory := path == ":memory:"
	if !memory {
		params.Add("_pragma", "journal_mode(wal)")
	}
	if !memory && !filepath.IsAbs(path) && cfg.BasePath != "" {
		path = filepath.Join(cfg.BasePath, path)
	}

	connector, err := sqlite.NewConnector(path + "?" + params.Encode())
	if err != nil {
		return nil, 0, err
	}
	pool := sql.OpenDB(cfg.WrapConnector(connector))
	cfg.Apply(pool)
	if memory {
		// Each connection to :memory: is a database of its own, so the pool
		// keeps one connection open for as long as it lives, whatever the
		// config's pool settings.
		pool.SetMaxOpenConns(1)
		pool.SetMaxIdleConns(1)
		pool.SetConnMaxIdleTime(0)
		pool.SetConnMaxLifetime(0)
	}

	return pool, db.SQLite, nil
}

// Code returns "": SQLite's errors have no SQLSTATE.
func (driver) Code(error) string { return "" }

func (driver) Failure(err error) db.Failure {
	sqliteErr, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return db.OtherFailure
	}

	switch sqliteErr.Code() {
	case 2067, 1555: // SQLITE_CONSTRAINT_UNIQUE, SQLITE_CONSTRAINT_PRIMARYKEY
		return db.UniqueViolation
	case 787: // SQLITE_CONSTRAINT_FOREIGNKEY
		return db.ForeignKeyViolation
	case 275: // SQLITE_CONSTRAINT_CHECK
		return db.CheckViolation
	case 5, 6, 517: // SQLITE_BUSY, SQLITE_LOCKED, SQLITE_BUSY_SNAPSHOT
		return db.LockTimeout
	}
	if sqliteErr.Code()&0xff == 14 { // SQLITE_CANTOPEN and its extended codes
		return db.ConnectionFailure
	}

	return db.OtherFailure
}
