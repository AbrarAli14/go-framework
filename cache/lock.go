package cache

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"time"
)

// Lock creates a named [AtomicLock] with a random owner token that stays held
// for ttl once acquired. Use locks to ensure only one process runs a critical
// section at a time. Lock panics if ttl is not positive.
func (c *Cache) Lock(name string, ttl time.Duration) *AtomicLock {
	if ttl <= 0 {
		panic(fmt.Sprintf("cache: the lock %s needs a positive lifetime, but it was given %s", name, ttl))
	}

	return &AtomicLock{cache: c, name: name, owner: rand.Text(), ttl: ttl}
}

// RestoreLock reconstructs a named [AtomicLock] with an existing owner token
// from [AtomicLock.Owner] so a different process or job can refresh or release
// the lock.
func (c *Cache) RestoreLock(name, owner string) *AtomicLock {
	return &AtomicLock{cache: c, name: name, owner: owner}
}

// AtomicLock coordinates mutually exclusive access to a named resource using a
// [Cache] store. Locks on [DatabaseStore] and Redis stores are shared across
// processes, [MemoryStore] locks apply within a single process, and
// [DiscardStore] locks do not block callers.
type AtomicLock struct {
	cache *Cache
	name  string
	owner string
	ttl   time.Duration
}

// Owner returns the opaque token identifying this lock holder. Pass it to
// [Cache.RestoreLock] when another process needs to release or refresh the
// lock.
func (l *AtomicLock) Owner() string {
	return l.owner
}

// Acquire attempts to take the lock immediately and reports whether it
// succeeded. Always pair a successful Acquire with [AtomicLock.Release] so the
// lock does not stay held until its TTL expires.
//
// Acquire returns an error on a restored lock from [Cache.RestoreLock] because
// restored locks have no TTL.
func (l *AtomicLock) Acquire(ctx context.Context) (bool, error) {
	if l.ttl <= 0 {
		return false, fmt.Errorf("cache: the lock %s was restored, so it has no lifetime to be acquired for", l.name)
	}
	c := l.cache.Resolve(ctx)

	return c.store.AcquireLock(ctx, c.prefix+l.name, l.owner, l.ttl)
}

// Block polls for the lock until it is acquired, wait elapses, or ctx is
// canceled. If wait elapses without acquiring the lock, Block returns a
// [*LockTimeoutError], which maps to HTTP 423 Locked.
func (l *AtomicLock) Block(ctx context.Context, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		ok, err := l.Acquire(ctx)
		if err != nil || ok {
			return err
		}
		if !time.Now().Before(deadline) {
			return &LockTimeoutError{Name: l.name}
		}

		timer := time.NewTimer(min(250*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Run attempts to acquire the lock, executes fn if acquired, and releases the
// lock when fn returns or panics. It returns (false, nil) if another owner
// already holds the lock, (true, err) after running fn, or (false, err) if
// acquiring the lock fails:
//
//	ran, err := cache.Lock("rebuild-index", time.Minute).Run(ctx, func(ctx context.Context) error {
//		return rebuildIndex(ctx)
//	})
func (l *AtomicLock) Run(ctx context.Context, fn func(ctx context.Context) error) (bool, error) {
	acquired, err := l.Acquire(ctx)
	if err != nil || !acquired {
		return false, err
	}

	return true, l.holding(ctx, fn)
}

// BlockRun waits up to wait to acquire the lock like [AtomicLock.Block], runs
// fn while holding it, and releases the lock when fn returns or panics:
//
//	err := cache.Lock("billing-sync", time.Minute).BlockRun(ctx, 5*time.Second, func(ctx context.Context) error {
//		return syncBilling(ctx)
//	})
func (l *AtomicLock) BlockRun(ctx context.Context, wait time.Duration, fn func(ctx context.Context) error) error {
	if err := l.Block(ctx, wait); err != nil {
		return err
	}

	return l.holding(ctx, fn)
}

// holding runs fn on the lock it holds, and releases the lock when fn
// returns or panics.
func (l *AtomicLock) holding(ctx context.Context, fn func(ctx context.Context) error) (err error) {
	defer func() {
		if _, releaseErr := l.Release(ctx); err == nil {
			err = releaseErr
		}
	}()

	return fn(ctx)
}

// Refresh extends the lock's expiration to its original TTL from now while
// this owner holds it, returning false if another owner holds the lock. If the
// lock expired and nobody else claimed it, Refresh reacquires it and returns
// true. Check the boolean result before each protected step:
//
//	for _, month := range months {
//		if ok, err := lock.Refresh(ctx); err != nil || !ok {
//			return err
//		}
//		// Generate the month's report.
//	}
//
// Refresh returns an error on a restored lock because it has no TTL; call
// [AtomicLock.RefreshFor] instead.
func (l *AtomicLock) Refresh(ctx context.Context) (bool, error) {
	return l.Acquire(ctx)
}

// RefreshFor extends the lock's expiration to ttl from now while this owner
// holds it, returning false if another owner holds the lock. Use RefreshFor to
// extend a restored lock:
//
//	refreshed, err := cache.RestoreLock("processing", owner).RefreshFor(ctx, time.Minute)
//
// RefreshFor panics if ttl is not positive.
func (l *AtomicLock) RefreshFor(ctx context.Context, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		panic(fmt.Sprintf("cache: the lock %s needs a positive lifetime, but it was given %s", l.name, ttl))
	}
	if l.owner == "" {
		return false, nil
	}
	c := l.cache.Resolve(ctx)

	return c.store.AcquireLock(ctx, c.prefix+l.name, l.owner, ttl)
}

// IsLocked reports whether any owner currently holds the lock.
func (l *AtomicLock) IsLocked(ctx context.Context) (bool, error) {
	c := l.cache.Resolve(ctx)
	owner, err := c.store.LockOwner(ctx, c.prefix+l.name)

	return owner != "", err
}

// IsOwned reports whether this lock's owner token currently holds the lock.
func (l *AtomicLock) IsOwned(ctx context.Context) (bool, error) {
	c := l.cache.Resolve(ctx)
	owner, err := c.store.LockOwner(ctx, c.prefix+l.name)

	return owner != "" && owner == l.owner, err
}

// Release frees the lock if this owner still holds it and reports whether it
// was released. Release detaches from ctx cancellation so a deferred release
// still runs if a client disconnects.
func (l *AtomicLock) Release(ctx context.Context) (bool, error) {
	if l.owner == "" {
		return false, nil
	}
	c := l.cache.Resolve(ctx)

	return c.store.ReleaseLock(context.WithoutCancel(ctx), c.prefix+l.name, l.owner)
}

// ForceRelease deletes the lock regardless of who holds it. Like
// [AtomicLock.Release], it detaches from ctx cancellation.
func (l *AtomicLock) ForceRelease(ctx context.Context) error {
	c := l.cache.Resolve(ctx)
	_, err := c.store.ReleaseLock(context.WithoutCancel(ctx), c.prefix+l.name, "")

	return err
}

// LockTimeoutError is returned by [AtomicLock.Block] when the lock cannot be
// acquired before the wait duration expires. It reports HTTP status 423 Locked.
type LockTimeoutError struct {
	// Name is the lock name that could not be acquired.
	Name string
}

// Error returns a message naming the lock that timed out.
func (e *LockTimeoutError) Error() string {
	return "cache: the lock " + e.Name + " is held by someone else"
}

// StatusCode returns [http.StatusLocked] (423).
func (e *LockTimeoutError) StatusCode() int { return http.StatusLocked }
