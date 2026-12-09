package dbpool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrackerCountsSuspendedTimeAndIgnoresBackwardWallSteps(t *testing.T) {
	base := time.Now()
	current := moment{monotonic: base, wall: base.Round(0)}
	policy := Policy{
		IdleTimeout: 5 * time.Minute,
		MaxLifetime: 30 * time.Minute,
		PingAfter:   time.Minute,
		now:         func() moment { return current },
	}

	t.Run("pings after wall clock jumps past PingAfter with frozen monotonic clock", func(t *testing.T) {
		current = moment{monotonic: base, wall: base.Round(0)}
		tracker := New(policy)

		current.wall = base.Round(0).Add(2 * time.Minute)
		var pings int
		if err := tracker.Check(t.Context(), nil, func(context.Context) error {
			pings++
			return errors.New("broken pipe")
		}); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("Check returned %v, want driver.ErrBadConn", err)
		}
		if pings != 1 {
			t.Fatalf("pinged %d times, want 1", pings)
		}
	})

	t.Run("expires idle connection after wall clock jumps past IdleTimeout without pinging", func(t *testing.T) {
		current = moment{monotonic: base, wall: base.Round(0)}
		tracker := New(policy)

		current.wall = base.Round(0).Add(10 * time.Minute)
		var pings int
		if err := tracker.Check(t.Context(), nil, func(context.Context) error {
			pings++
			return nil
		}); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("Check returned %v, want driver.ErrBadConn", err)
		}
		if pings != 0 {
			t.Fatalf("pinged %d times, want 0", pings)
		}
	})

	t.Run("falls back to monotonic clock when wall clock steps backwards", func(t *testing.T) {
		current = moment{monotonic: base, wall: base.Round(0)}
		tracker := New(policy)

		current = moment{
			monotonic: base.Add(2 * time.Minute),
			wall:      base.Round(0).Add(-time.Hour),
		}
		var pings int
		if err := tracker.Check(t.Context(), nil, func(context.Context) error {
			pings++
			return nil
		}); err != nil {
			t.Fatalf("Check returned %v, want nil", err)
		}
		if pings != 1 {
			t.Fatalf("pinged %d times, want 1", pings)
		}

		current.monotonic = base.Add(31 * time.Minute)
		if tracker.Valid() {
			t.Fatal("Valid returned true past MaxLifetime")
		}
	})
}

func TestPoolReplacesStaleConnectionAfterSuspend(t *testing.T) {
	base := time.Now()
	var wallJump atomic.Int64
	var opens, pings atomic.Int32
	var failFirstPing atomic.Bool
	failFirstPing.Store(true)

	policy := Policy{
		IdleTimeout: 5 * time.Minute,
		PingAfter:   time.Minute,
		now: func() moment {
			return moment{
				monotonic: base,
				wall:      base.Round(0).Add(time.Duration(wallJump.Load())),
			}
		},
	}

	pool := sql.OpenDB(fakeConnector{
		policy: policy,
		opens:  &opens,
		pings:  &pings,
		ping: func() error {
			if failFirstPing.Swap(false) {
				return errors.New("broken pipe")
			}
			return nil
		},
	})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })

	if _, err := pool.ExecContext(t.Context(), "select 1"); err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 1 {
		t.Fatalf("opened %d connections, want 1", opens.Load())
	}

	// Simulate a 2-minute suspend: past PingAfter, under IdleTimeout.
	wallJump.Store(int64(2 * time.Minute))
	if _, err := pool.ExecContext(t.Context(), "select 1"); err != nil {
		t.Fatalf("first query after suspend failed: %v", err)
	}
	if pings.Load() != 1 || opens.Load() != 2 {
		t.Fatalf("pings=%d opens=%d, want pings=1 opens=2", pings.Load(), opens.Load())
	}

	// Simulate a 10-minute suspend: past IdleTimeout, replaced without pinging.
	wallJump.Store(int64(12 * time.Minute))
	if _, err := pool.ExecContext(t.Context(), "select 1"); err != nil {
		t.Fatalf("query after idle expiry failed: %v", err)
	}
	if pings.Load() != 1 || opens.Load() != 3 {
		t.Fatalf("pings=%d opens=%d, want pings=1 opens=3", pings.Load(), opens.Load())
	}
}

type fakeConnector struct {
	policy Policy
	opens  *atomic.Int32
	pings  *atomic.Int32
	ping   func() error
}

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) {
	c.opens.Add(1)
	return &fakeConn{
		liveness: New(c.policy),
		pings:    c.pings,
		ping:     c.ping,
	}, nil
}

func (fakeConnector) Driver() driver.Driver { return nil }

type fakeConn struct {
	liveness Tracker
	pings    *atomic.Int32
	ping     func() error
}

func (*fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*fakeConn) Close() error                        { return nil }
func (*fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (*fakeConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

func (c *fakeConn) IsValid() bool {
	return c.liveness.Valid()
}

func (c *fakeConn) ResetSession(ctx context.Context) error {
	return c.liveness.Check(ctx, nil, func(context.Context) error {
		c.pings.Add(1)
		return c.ping()
	})
}
