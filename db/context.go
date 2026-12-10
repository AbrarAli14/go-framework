package db

import (
	"context"
	"database/sql"
	"iter"

	"go.laravel.com/internal/scope"
)

// connectionKey is the context key of the connection or transaction that a
// context's queries run on, in place of the application's database.
type connectionKey struct{}

// application is what package db reads from the application that a
// context carries.
type application interface {
	DB() *DB
	Connection(name string) *DB
}

// From returns the [*DB] that ctx's queries run on: the active transaction,
// the named connection selected with [Connection], or the application's default
// database. Use From when passing a connection to a library that expects
// [database/sql] methods or calling [DB.Schema] directly:
//
//	post, err := queries.New(db.From(ctx)).FindPost(ctx, id)
//
// From panics if ctx carries neither an application nor a database connection,
// such as [context.Background].
func From(ctx context.Context) *DB {
	return connection(ctx, "db.From")
}

// connection returns the connection that ctx's queries run on. function
// names the exported function that needed it, for the panic.
func connection(ctx context.Context, function string) *DB {
	if conn := inside(ctx); conn != nil {
		return conn
	}

	return scope.Get[application](ctx, function).DB()
}

// inside returns the connection that [DB.Context] gave ctx, or nil.
func inside(ctx context.Context) *DB {
	conn, _ := ctx.Value(connectionKey{}).(*DB)

	return conn
}

// InTransaction reports whether ctx currently runs inside an active
// transaction, such as inside a [Transaction] callback.
func InTransaction(ctx context.Context) bool {
	conn := inside(ctx)

	return conn != nil && conn.InTransaction() && conn.tx.frame != nil
}

// Context returns a copy of ctx bound to d so top-level helpers and models run
// their queries against d. Use Context when working with a standalone [*DB]
// from [Open] outside an application context:
//
//	ctx = conn.Context(ctx)
//	user, err := model.Find[User](ctx, 42)
//
// [Transaction] binds its callback's context to the transaction using Context.
func (d *DB) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, connectionKey{}, d)
}

// Within returns the active transaction carried by ctx if that transaction
// started on d, or d otherwise. Stores that hold a [*DB] (such as a database
// cache) call Within so their writes commit and roll back with the caller's
// transaction instead of blocking on its locks:
//
//	err := db.Table("cache").On(s.conn.Within(ctx)).Insert(ctx, values)
func (d *DB) Within(ctx context.Context) *DB {
	conn := inside(ctx)
	if conn == nil || conn.tx == nil || conn.pool != d.pool {
		return d
	}
	if d.tx != nil && (conn.tx.Tx != d.tx.Tx || conn.tx.depth < d.tx.depth) {
		return d
	}

	return conn
}

// Connection returns a copy of ctx bound to the named database connection
// configured in config.Database.Connections:
//
//	reporting := db.Connection(r, "reporting")
//	totals, err := db.Table("sales").GroupBy("region").Get[RegionTotal](reporting)
//
// Models, [Transaction], and [From] all respect the selected connection. If ctx
// is already inside a transaction on that connection, Connection keeps the
// active transaction. Connection panics if ctx carries no application or if no
// connection with that name is configured.
func Connection(ctx context.Context, name string) context.Context {
	return scope.Get[application](ctx, "db.Connection").Connection(name).Within(ctx).Context(ctx)
}

// Outside returns a copy of ctx bound to the underlying connection pool outside
// any active transaction. Use Outside for writes that must persist even when
// the enclosing transaction rolls back, such as an audit log:
//
//	err := db.Transaction(r, func(ctx context.Context) error {
//		if err := model.Create(db.Outside(ctx), &models.Attempt{UserID: user.ID}); err != nil {
//			return err
//		}
//		// ...
//	})
//
// SQLite allows only one writer at a time and acquires the write lock as soon
// as a transaction begins. Writing through Outside while a SQLite transaction
// is open blocks until the transaction ends and fails with [LockTimeout] after
// five seconds.
//
// Outside returns ctx unchanged when ctx is not in a transaction. Background
// tasks, [AfterCommit] callbacks, and dispatched jobs use Outside so they do
// not inherit the caller's transaction.
func Outside(ctx context.Context) context.Context {
	conn := inside(ctx)
	if conn == nil || conn.tx == nil || conn.tx.outside == nil {
		return ctx
	}

	return conn.tx.outside.Context(ctx)
}

// Exec runs a SQL statement with ? placeholders on ctx's connection (see
// [From]) and returns its [sql.Result]:
//
//	_, err := db.Exec(ctx, "update orders set status = 'shipped' where id = ?", id)
//
// Exec panics if ctx carries neither an application nor a database connection.
func Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return connection(ctx, "db.Exec").Exec(ctx, query, args...)
}

// Unprepared runs one or more semicolon-separated SQL statements on ctx's
// connection without preparing them or binding parameters, delegating to
// [DB.Unprepared]:
//
//	_, err := db.Unprepared(ctx, `
//		create table audit_logs (id integer primary key, message text);
//		create index audit_logs_message_index on audit_logs (message);
//	`)
//
// Unprepared panics if ctx carries neither an application nor a database
// connection.
func Unprepared(ctx context.Context, query string) (sql.Result, error) {
	return connection(ctx, "db.Unprepared").Unprepared(ctx, query)
}

// Select runs a query with ? placeholders on ctx's connection (see [From]) and
// returns every row scanned as T:
//
//	titles, err := db.Select[string](ctx, "select title from posts where user_id = ?", id)
//
// Select panics if ctx carries no database connection.
func Select[T any](ctx context.Context, query string, args ...any) ([]T, error) {
	return connection(ctx, "db.Select").Select[T](ctx, query, args...)
}

// SelectInto runs a query with ? placeholders on ctx's connection (see [From])
// and scans every row into dst, which must be a pointer to a slice of structs
// or scalar values. SelectInto panics if ctx carries no database connection or
// if dst is not a pointer to a slice.
func SelectInto(ctx context.Context, dst any, query string, args ...any) error {
	return connection(ctx, "db.SelectInto").SelectInto(ctx, dst, query, args...)
}

// SelectOne runs a query with ? placeholders on ctx's connection (see [From])
// and returns the first row scanned as T. If no row matches, SelectOne returns
// a [*NotFoundError], which maps to HTTP 404:
//
//	count, err := db.SelectOne[int](ctx, "select count(*) from posts where active = ?", true)
//
// SelectOne panics if ctx carries no database connection.
func SelectOne[T any](ctx context.Context, query string, args ...any) (T, error) {
	return connection(ctx, "db.SelectOne").SelectOne[T](ctx, query, args...)
}

// SelectOneInto runs a query with ? placeholders on ctx's connection (see
// [From]) and scans the first row into dst, which must be a pointer to a
// struct or scalar value. If no row matches, SelectOneInto returns a
// [*NotFoundError], which maps to HTTP 404. SelectOneInto panics if ctx
// carries no database connection.
func SelectOneInto(ctx context.Context, dst any, query string, args ...any) error {
	return connection(ctx, "db.SelectOneInto").SelectOneInto(ctx, dst, query, args...)
}

// SelectSets runs a query that returns multiple result sets on ctx's connection
// (see [From]) and scans each set into the corresponding slice pointer in dsts,
// delegating to [DB.SelectSets].
//
// SelectSets panics if ctx carries no database connection.
func SelectSets(ctx context.Context, dsts []any, query string, args ...any) error {
	return connection(ctx, "db.SelectSets").SelectSets(ctx, dsts, query, args...)
}

// Cursor runs a query on ctx's connection (see [From]) and yields rows one at a
// time scanned into T, so large result sets never load into memory all at once:
//
//	for subscriber, err := range db.Cursor[Subscriber](ctx, "select id, email from subscribers order by id") {
//		if err != nil {
//			return err
//		}
//		// Send the newsletter.
//	}
//
// Cursor holds a database connection open until iteration ends, so keep slow
// work out of the loop. Inside a transaction, running another query while
// iterating fails with [ErrCursorOpen] because the cursor holds the
// transaction's connection. Cursor panics if ctx carries no database
// connection.
func Cursor[T any](ctx context.Context, query string, args ...any) iter.Seq2[T, error] {
	conn := connection(ctx, "db.Cursor")

	return func(yield func(T, error) bool) {
		rows, err := conn.query(ctx, cursorHold, query, args)
		yieldRows(rows, source{}, err, yield)
	}
}

// Table starts a [Query] against the named table, such as "users" or "users as
// u". The query executes on the connection carried by the ctx passed to its
// terminal method (see [From]):
//
//	users, err := db.Table("users").Where("votes", ">", 100).OrderBy("name").Get[User](ctx)
//
// Call [Query.On] to target a specific [*DB] instead.
func Table(name string) *Query {
	return &Query{table: name}
}
