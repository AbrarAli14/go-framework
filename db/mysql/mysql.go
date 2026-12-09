// Package mysql provides Laravel's MySQL and MariaDB driver, built on
// go-sql-driver/mysql. Register [Driver] in your application options to connect
// to mysql:// and mariadb:// URLs:
//
//	laravel.Options{
//		Drivers: []db.Driver{mysql.Driver},
//	}
//
// Use the mariadb:// scheme when connecting to MariaDB so the query builder and
// schema builder generate MariaDB-compatible SQL. Connections default to UTC
// sessions, parse timestamps in UTC, and count matched rows on updates.
package mysql

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	driverpkg "github.com/go-sql-driver/mysql"

	"go.laravel.com/db"
	"go.laravel.com/internal/dbpool"
)

// Driver is the [db.Driver] implementation for MySQL and MariaDB databases.
var Driver db.Driver = driver{}

type driver struct{}

func (driver) Schemes() []string {
	return []string{"mysql", "mariadb"}
}

// Open reads mysql://user:password@host:3306/app?tls=true. Times are read
// and written in UTC, and the session's time zone is UTC, so
// CURRENT_TIMESTAMP is the time that Go reads back. An update counts the
// rows it matches, as PostgreSQL and SQLite do, not only the rows it
// changes. The URL's query may set the driver's other options, such as tls
// or timeout.
func (driver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, 0, fmt.Errorf("db: the MySQL URL isn't valid: %w", errors.Unwrap(err))
	}

	params := url.Values{"parseTime": {"true"}, "loc": {"UTC"}, "time_zone": {"'+00:00'"}, "clientFoundRows": {"true"}}
	for key, values := range u.Query() {
		params[key] = values
	}

	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "3306")
	}

	// The URL's query holds the driver's options. Parsing them from a DSN
	// with only the address keeps the credentials out of the DSN parser.
	// The address has to be there, or tls=true checks the certificate
	// against 127.0.0.1.
	config, err := driverpkg.ParseDSN("tcp(" + addr + ")/?" + params.Encode())
	if err != nil {
		return nil, 0, fmt.Errorf("db: the MySQL URL's options aren't valid: %w", err)
	}
	config.DBName = strings.TrimPrefix(u.Path, "/")
	if u.User != nil {
		config.User = u.User.Username()
		config.Passwd, _ = u.User.Password()
	}
	if config.Timeout == 0 {
		config.Timeout = 10 * time.Second
	}
	rawConnector, err := driverpkg.NewConnector(config)
	if err != nil {
		return nil, 0, err
	}
	policy := dbpool.Policy{
		IdleTimeout: cfg.IdleTimeout,
		MaxLifetime: cfg.MaxLifetime,
		PingAfter:   time.Minute,
	}
	pool := sql.OpenDB(cfg.WrapConnector(connector{Connector: rawConnector, policy: policy}))
	cfg.Apply(pool)

	dialect := db.MySQL
	if strings.EqualFold(u.Scheme, "mariadb") {
		dialect = db.MariaDB
	}

	return pool, dialect, nil
}

type mysqlConn interface {
	sqldriver.Conn
	sqldriver.ConnPrepareContext
	sqldriver.ConnBeginTx
	sqldriver.ExecerContext
	sqldriver.QueryerContext
	sqldriver.Pinger
	sqldriver.NamedValueChecker
	sqldriver.SessionResetter
	sqldriver.Validator
}

type connector struct {
	sqldriver.Connector
	policy dbpool.Policy
}

func (c connector) Connect(ctx context.Context) (sqldriver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	mc, ok := conn.(mysqlConn)
	if !ok {
		return conn, nil
	}

	return &checkedConn{mysqlConn: mc, liveness: dbpool.New(c.policy)}, nil
}

type checkedConn struct {
	mysqlConn
	liveness dbpool.Tracker
}

func (c *checkedConn) IsValid() bool {
	return c.mysqlConn.IsValid() && c.liveness.Valid()
}

func (c *checkedConn) ResetSession(ctx context.Context) error {
	return c.liveness.Check(ctx, c.mysqlConn.ResetSession, c.mysqlConn.Ping)
}

func (driver) Code(err error) string {
	if mysqlErr, ok := errors.AsType[*driverpkg.MySQLError](err); ok {
		return strconv.Itoa(int(mysqlErr.Number))
	}

	return ""
}

func (driver) Failure(err error) db.Failure {
	// The driver returns the network's error only when it dials.
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return db.ConnectionFailure
	}
	mysqlErr, ok := errors.AsType[*driverpkg.MySQLError](err)
	if !ok {
		if errors.Is(err, driverpkg.ErrInvalidConn) || errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
			return db.LostConnection
		}
		return db.OtherFailure
	}

	switch mysqlErr.Number {
	case 1062:
		return db.UniqueViolation
	case 1451, 1452:
		return db.ForeignKeyViolation
	case 1213:
		return db.Deadlock
	case 1205, 3572: // a lock wait that timed out, or a NOWAIT read of a locked row
		return db.LockTimeout
	case 1049:
		return db.MissingDatabase
	case 1044, 1045: // access denied to the database, or for the user
		return db.ConnectionFailure
	case 1264, 1292, 1366: // a number out of range, or a value its column's type can't read
		return db.InvalidValue
	case 3819, 4025: // MySQL's and MariaDB's check constraint violations
		return db.CheckViolation
	// The server went away or lost the connection, is shutting down, or
	// is a replica now and refuses writes under --read-only.
	case 2006, 2013, 1053, 1290, 1836, 1927:
		return db.LostConnection
	}

	return db.OtherFailure
}
