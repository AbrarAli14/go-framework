// Package postgres provides Laravel's PostgreSQL driver, built on pgx. Register
// [Driver] in your application options to connect to postgres:// and
// postgresql:// URLs:
//
//	laravel.Options{
//		Drivers: []db.Driver{postgres.Driver},
//	}
//
// Connections default to the UTC session time zone unless the URL sets a
// timezone parameter, encode timestamps in UTC, and reject fractional floats
// bound to integer parameters instead of silently truncating them.
package postgres

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"go.laravel.com/db"
	"go.laravel.com/internal/dbpool"
)

// Driver is the [db.Driver] implementation for PostgreSQL databases.
var Driver db.Driver = driver{}

type driver struct{}

func (driver) Schemes() []string {
	return []string{"postgres", "postgresql"}
}

// Open reads the URL as psql does. Sessions are in UTC unless the URL sets
// timezone, so CURRENT_TIMESTAMP is the time that Go reads back.
func (driver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	config, err := pgx.ParseConfig(cfg.URL)
	if err != nil {
		return nil, 0, err
	}
	if _, set := config.RuntimeParams["timezone"]; !set {
		config.RuntimeParams["timezone"] = "UTC"
	}
	policy := dbpool.Policy{
		IdleTimeout: cfg.IdleTimeout,
		MaxLifetime: cfg.MaxLifetime,
		PingAfter:   time.Second,
	}
	pgxConnector := stdlib.GetConnector(*config, stdlib.OptionAfterConnect(encodeExactly), stdlib.OptionShouldPing(noPing))
	pool := sql.OpenDB(cfg.WrapConnector(connector{Connector: pgxConnector, policy: policy}))
	cfg.Apply(pool)

	return pool, db.Postgres, nil
}

func noPing(context.Context, stdlib.ShouldPingParams) bool {
	return false
}

// encodeExactly stops pgx from changing a value to fit a parameter's type.
// pgx writes a time to a timestamp as its wall clock in its own location,
// and truncates a float bound to an integer, as in votes < 12.5. Here the
// time is written in UTC, and the float is an error unless it's whole.
func encodeExactly(_ context.Context, conn *pgx.Conn) error {
	types := conn.TypeMap()
	for _, oid := range []uint32{pgtype.TimestampOID, pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID} {
		t, _ := types.TypeForOID(oid)
		types.RegisterType(&pgtype.Type{Name: t.Name, OID: t.OID, Codec: exact{t.Codec}})
	}

	return nil
}

type exact struct{ pgtype.Codec }

func (c exact) PlanEncode(m *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	plan := c.Codec.PlanEncode(m, oid, format, value)
	if plan == nil {
		return nil
	}

	switch value.(type) {
	case pgtype.TimestampValuer:
		return encodePlan(func(value any, buf []byte) ([]byte, error) {
			ts, err := value.(pgtype.TimestampValuer).TimestampValue()
			if err != nil {
				return nil, err
			}
			ts.Time = ts.Time.UTC()
			return plan.Encode(ts, buf)
		})
	case pgtype.Float64Valuer:
		return encodePlan(func(value any, buf []byte) ([]byte, error) {
			f, err := value.(pgtype.Float64Valuer).Float64Value()
			if err != nil {
				return nil, err
			}
			if f.Valid && f.Float64 != math.Trunc(f.Float64) {
				return nil, fmt.Errorf("db: PostgreSQL takes an integer here, but %v has a fraction", f.Float64)
			}
			return plan.Encode(value, buf)
		})
	}

	return plan
}

type encodePlan func(value any, buf []byte) ([]byte, error)

func (p encodePlan) Encode(value any, buf []byte) ([]byte, error) {
	return p(value, buf)
}

// connector reports a connection that failed by its last attempt. pgx
// tries TLS first and then the fallback without it, and a server without TLS
// refuses the first attempt before the second says what's wrong.
type connector struct {
	sqldriver.Connector
	policy dbpool.Policy
}

func (c connector) Connect(ctx context.Context) (sqldriver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if pgxConn, ok := conn.(*stdlib.Conn); ok {
		return &replanning{pgxConn: pgxConn, liveness: dbpool.New(c.policy)}, err
	}
	connectErr, ok := errors.AsType[*pgconn.ConnectError](err)
	if !ok {
		return conn, err
	}
	if joined, ok := connectErr.Unwrap().(interface{ Unwrap() []error }); ok {
		attempts := joined.Unwrap()
		err = lastAttempt{connectErr, attempts[len(attempts)-1]}
	}

	return conn, err
}

// replanning runs a statement once more on its connection when PostgreSQL
// refuses the plan the connection prepared, because the statement's columns
// changed since, as a select * does when a deploy's migration adds a column.
// pgx has already dropped the statement, so the second run prepares it again.
// The first run failed before it did anything, so running it again is safe.
// In a transaction the failure has aborted the transaction, so it stands.
type replanning struct {
	*pgxConn
	liveness dbpool.Tracker
}

// pgxConn names the embedded connection, so its Conn method stays promoted.
type pgxConn = stdlib.Conn

func (c *replanning) IsValid() bool {
	return !c.Conn().IsClosed() && c.liveness.Valid()
}

func (c *replanning) ResetSession(ctx context.Context) error {
	return c.liveness.Check(ctx, c.pgxConn.ResetSession, c.pgxConn.Ping)
}

func (c *replanning) ExecContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Result, error) {
	result, err := c.pgxConn.ExecContext(ctx, query, args)
	if c.replan(err) {
		return c.pgxConn.ExecContext(ctx, query, args)
	}

	return result, err
}

func (c *replanning) QueryContext(ctx context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
	rows, err := c.pgxConn.QueryContext(ctx, query, args)
	if c.replan(err) {
		return c.pgxConn.QueryContext(ctx, query, args)
	}

	return rows, err
}

func (c *replanning) replan(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)

	return ok && pgErr.Code == "0A000" && pgErr.Routine == "RevalidateCachedQuery" && c.Conn().PgConn().TxStatus() == 'I'
}

type lastAttempt struct {
	*pgconn.ConnectError
	last error
}

func (e lastAttempt) Error() string {
	return fmt.Sprintf("failed to connect to `user=%s database=%s`: %v", e.Config.User, e.Config.Database, e.last)
}

func (e lastAttempt) Unwrap() error {
	return e.ConnectError
}

// lostConnection reports whether err is a connection that broke while in
// use, rather than an error the server sent.
func lostConnection(err error) bool {
	return errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func (driver) Code(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}

	return ""
}

func (driver) Failure(err error) db.Failure {
	var code string
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		code = pgErr.Code
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		if code == "3D000" {
			return db.MissingDatabase
		}
		return db.ConnectionFailure
	}

	switch code {
	case "23505":
		return db.UniqueViolation
	case "23503":
		return db.ForeignKeyViolation
	case "40P01", "40001":
		return db.Deadlock
	case "55P03":
		return db.LockTimeout
	case "22P02", "22007", "22008", "22003": // invalid text, date, time, or number
		return db.InvalidValue
	case "23514":
		return db.CheckViolation
	// An administrator or a crash ended the session, the server is
	// starting or stopping, or a demoted primary refuses writes.
	case "57P01", "57P02", "57P03", "25006", "08000", "08003", "08006":
		return db.LostConnection
	}
	if code == "" && lostConnection(err) {
		return db.LostConnection
	}

	return db.OtherFailure
}
