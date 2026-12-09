// Package dbpool tracks pooled database connection age and idle time across
// suspend and checkpoint restores where monotonic clocks stop advancing.
package dbpool

import (
	"cmp"
	"context"
	"database/sql/driver"
	"time"
)

const pingTimeout = 5 * time.Second

type moment struct {
	monotonic time.Time
	wall      time.Time
}

func systemNow() moment {
	now := time.Now()
	return moment{monotonic: now, wall: now.Round(0)}
}

func (m moment) elapsed(now moment) time.Duration {
	return max(now.monotonic.Sub(m.monotonic), now.wall.Sub(m.wall), 0)
}

// Policy configures lifetime, idle expiry, and idle ping thresholds for a
// pooled network connection.
type Policy struct {
	IdleTimeout time.Duration
	MaxLifetime time.Duration
	PingAfter   time.Duration
	now         func() moment
}

// Tracker records when a connection was opened and last returned to the pool
// on both monotonic and wall clocks, using whichever reports more elapsed time.
type Tracker struct {
	policy    Policy
	createdAt moment
	idleSince moment
}

// New starts tracking a newly opened connection.
func New(policy Policy) Tracker {
	policy.IdleTimeout = cmp.Or(policy.IdleTimeout, 5*time.Minute)
	if policy.now == nil {
		policy.now = systemNow
	}
	now := policy.now()

	return Tracker{
		policy:    policy,
		createdAt: now,
		idleSince: now,
	}
}

// Valid reports whether the connection is still within MaxLifetime and marks
// it idle as of now. Drivers call Valid from [driver.Validator.IsValid].
func (t *Tracker) Valid() bool {
	now := t.policy.now()
	if t.policy.MaxLifetime > 0 && t.createdAt.elapsed(now) >= t.policy.MaxLifetime {
		return false
	}
	t.idleSince = now

	return true
}

// Check enforces MaxLifetime and IdleTimeout, runs reset when non-nil, and
// calls ping when the connection sat idle longer than PingAfter. Drivers call
// Check from [driver.SessionResetter.ResetSession].
func (t *Tracker) Check(ctx context.Context, reset func(context.Context) error, ping func(context.Context) error) error {
	now := t.policy.now()
	if t.policy.MaxLifetime > 0 && t.createdAt.elapsed(now) >= t.policy.MaxLifetime {
		return driver.ErrBadConn
	}
	if t.policy.IdleTimeout > 0 && t.idleSince.elapsed(now) >= t.policy.IdleTimeout {
		return driver.ErrBadConn
	}
	if reset != nil {
		if err := reset(ctx); err != nil {
			return err
		}
	}
	if ping != nil && t.policy.PingAfter > 0 && t.idleSince.elapsed(now) > t.policy.PingAfter {
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		defer cancel()
		if err := ping(pingCtx); err != nil {
			return driver.ErrBadConn
		}
	}

	return nil
}
