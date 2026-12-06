// Package cache stores JSON-encoded values with expiration times so repeated
// requests can read a cached result instead of repeating slow work.
//
// A [Cache] wraps any [Store], including [MemoryStore], [DatabaseStore],
// [FailoverStore], [DiscardStore], and the redis package's CacheStore.
// Package-level functions such as [Get], [Put], [Remember], [Flexible], and
// [Lock] operate on the default cache of the application attached to ctx, so
// HTTP handlers, jobs, commands, and tests use the same API:
//
//	users, err := cache.Remember(r, "users:count", 10*time.Minute, func(ctx context.Context) (int, error) {
//		return db.Table("users").Count(ctx)
//	})
//
// Use [Use] to access a specific configured store, or [Memo] to cache reads
// in memory for the duration of a single request or job attempt.
package cache

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
)

// Store is the low-level backend interface for storing raw cached bytes and
// distributed locks. Built-in implementations include [MemoryStore],
// [DatabaseStore], [FailoverStore], [DiscardStore], and the redis package's
// CacheStore. [Cache] layers key prefixes, JSON encoding, atomic counters, and
// request memoization on top of a Store.
//
// Implementations must treat expired entries as absent: Get returns nil, and
// CompareAndSwap treats the key as missing.
type Store interface {
	// Get returns the raw bytes stored under key, or nil if the key does not
	// exist or has expired.
	Get(ctx context.Context, key string) ([]byte, error)
	// Put stores value under key for ttl, replacing any existing entry.
	Put(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// CompareAndSwap atomically stores value under key for ttl only if the
	// current value equals old, or if old is nil and the key is absent. It
	// reports whether the swap succeeded.
	CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error)
	// Increment atomically adds by to an existing integer entry without
	// changing its expiration time, returning the new value and true. It
	// returns 0, false, nil if the key is absent, or [ErrNotInteger] if the
	// stored value is not an integer.
	Increment(ctx context.Context, key string, by int64) (int64, bool, error)
	// Forget deletes key from the store.
	Forget(ctx context.Context, key string) error
	// Flush removes every cached value from the store.
	Flush(ctx context.Context) error
	// AcquireLock acquires the named lock for owner for ttl unless another
	// owner currently holds it, or extends the expiration if owner already
	// holds it. It reports whether owner now holds the lock.
	AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error)
	// ReleaseLock deletes the named lock if owner holds it, or unconditionally
	// when owner is empty. It reports whether a lock was released.
	ReleaseLock(ctx context.Context, name, owner string) (bool, error)
	// LockOwner returns the current owner of the named lock, or an empty
	// string if the lock is not held.
	LockOwner(ctx context.Context, name string) (string, error)
}

// ManyStore is an optional extension of [Store] for backends that can read or
// write multiple keys in one round trip. [Cache.Many] and [Cache.PutMany] use
// these batch methods when supported and fall back to per-key calls otherwise.
type ManyStore interface {
	Store
	// GetMany returns the raw bytes for each key in the same order as keys,
	// with nil for any missing or expired key.
	GetMany(ctx context.Context, keys []string) ([][]byte, error)
	// PutMany stores every key-value pair in values for ttl.
	PutMany(ctx context.Context, values map[string][]byte, ttl time.Duration) error
}

// PruningStore is an optional extension of [Store] for backends that require
// explicit cleanup of expired rows, such as [DatabaseStore]. [Cache.Prune] and
// the cache:prune command call Prune when the store implements it.
type PruningStore interface {
	Store
	// Prune deletes all expired cache entries and locks from the store.
	Prune(ctx context.Context) error
}

// ErrNotInteger is returned by [Increment] or [Store.Increment] when the
// existing value stored under a key cannot be parsed as a base-10 integer.
var ErrNotInteger = errors.New("cache: the value isn't an integer")

// Cache reads and writes JSON-encoded values in a [Store] with a key prefix so
// multiple applications can share one backend without collisions. All methods
// on Cache are safe for concurrent use.
type Cache struct {
	store  Store
	prefix string
	// root is the cache that [Cache.Memo] was called on, or the cache
	// itself, which names the cache's values in a unit of work's [Memos].
	root *Cache
	memo bool
	// name is the store selected by [Use], or "" for a lazy default cache (from
	// [Memo] or [Lock]) or a resolved cache (where store != nil).
	name string
}

// New creates a [Cache] backed by store that prepends prefix to every cache
// key and lock name.
func New(store Store, prefix string) *Cache {
	c := &Cache{store: store, prefix: prefix}
	c.root = c

	return c
}

// Memo returns a view of c that memoizes reads in memory for the current unit
// of work (request, job attempt, command, or test context). Repeated reads of
// the same key return the memoized value or miss without hitting the backing
// store:
//
//	settings := cache.Memo()
//	theme, ok, err := settings.Get[string](r, "settings:theme") // Reads the store.
//	theme, ok, err = settings.Get[string](r, "settings:theme")  // Returns the memoized value.
//
// Writes and deletes through c or any memoized view of c clear the affected
// memo entries, and [Cache.Flush] clears all memoized entries for c. Reading
// through a memoized cache panics if ctx does not carry an application scope.
func (c *Cache) Memo() *Cache {
	return &Cache{store: c.store, prefix: c.prefix, root: c.root, memo: true, name: c.name}
}

// Resolve returns c itself if it is already backed by a [Store], or resolves a
// lazy cache from [Use] or [Memo] against the application in ctx.
func (c *Cache) Resolve(ctx context.Context) *Cache {
	if c.store != nil {
		return c
	}
	var resolved *Cache
	switch {
	case c.name != "":
		resolved = named(ctx, c.name)
	case c.memo:
		resolved = from(ctx, "cache.Memo")
	default:
		resolved = from(ctx, "cache.Lock")
	}
	if c.memo {
		return resolved.Memo()
	}

	return resolved
}

// Store returns the underlying [Store] used by c. For a lazy cache returned by
// [Use] or [Memo], call [Cache.Resolve] first.
func (c *Cache) Store() Store {
	return c.store
}

// Get reads the cached value for key and decodes it into T. If the key is
// missing or expired, Get returns the zero value of T, false, and a nil error.
// Get returns an error if the store fails or the stored JSON cannot decode
// into T.
func (c *Cache) Get[T any](ctx context.Context, key string) (T, bool, error) {
	raw, err := c.read(ctx, key, checkDecodes[T])
	if err != nil || raw == nil {
		var zero T
		return zero, false, err
	}
	value, err := decode[T](key, raw)

	return value, err == nil, err
}

// Many reads multiple keys and returns a map of the keys that exist, decoded
// into T. Missing or expired keys are omitted from the returned map:
//
//	names, err := c.Many[string](ctx, "user:1:name", "user:2:name")
//
// Many returns an error if the store fails or any found value cannot decode
// into T.
func (c *Cache) Many[T any](ctx context.Context, keys ...string) (map[string]T, error) {
	raws, err := c.readMany(ctx, keys, checkDecodes[T])
	if err != nil {
		return nil, err
	}

	values := make(map[string]T, len(keys))
	for i, raw := range raws {
		if raw == nil {
			continue
		}
		value, err := decode[T](keys[i], raw)
		if err != nil {
			return nil, err
		}
		values[keys[i]] = value
	}

	return values, nil
}

// Pull reads and decodes key like [Cache.Get], then removes it from the cache.
// If key is missing, Pull returns the zero value of T, false, and a nil error.
func (c *Cache) Pull[T any](ctx context.Context, key string) (T, bool, error) {
	value, ok, err := c.Get[T](ctx, key)
	if err != nil || !ok {
		return value, ok, err
	}

	return value, true, c.Forget(ctx, key)
}

// Has reports whether key currently exists in the cache.
func (c *Cache) Has(ctx context.Context, key string) (bool, error) {
	raw, err := c.read(ctx, key, nil)

	return raw != nil, err
}

// Put encodes value as JSON and stores it under key for ttl. When ttl is zero
// or negative, Put removes key instead.
func (c *Cache) Put(ctx context.Context, key string, value any, ttl time.Duration) error {
	c = c.Resolve(ctx)
	if ttl <= 0 {
		return c.Forget(ctx, key)
	}
	raw, err := encode(key, value)
	if err != nil {
		return err
	}
	defer c.forgetMemo(ctx, key)

	return c.ops().Put(ctx, c.prefix+key, raw, ttl)
}

// PutMany encodes and stores each key-value pair in values for ttl. When ttl
// is zero or negative, PutMany removes all keys in values instead.
func (c *Cache) PutMany(ctx context.Context, values map[string]any, ttl time.Duration) error {
	c = c.Resolve(ctx)
	if ttl <= 0 {
		for key := range values {
			if err := c.Forget(ctx, key); err != nil {
				return err
			}
		}

		return nil
	}

	raws := make(map[string][]byte, len(values))
	for key, value := range values {
		raw, err := encode(key, value)
		if err != nil {
			return err
		}
		raws[c.prefix+key] = raw
	}
	defer c.forgetMemo(ctx, slices.Collect(maps.Keys(values))...)

	if _, ok := c.store.(ManyStore); ok {
		return c.ops().PutMany(ctx, raws, ttl)
	}
	for key, raw := range raws {
		if err := c.ops().Put(ctx, key, raw, ttl); err != nil {
			return err
		}
	}

	return nil
}

// Add stores value under key for ttl only if key does not currently exist, and
// reports whether the value was stored. When concurrent callers race on the
// same key, only one succeeds.
func (c *Cache) Add(ctx context.Context, key string, value any, ttl time.Duration) (bool, error) {
	return c.CompareAndSwap(ctx, key, nil, value, ttl)
}

// CompareAndSwap atomically stores value under key for ttl only if the current
// stored value matches old (compared as encoded JSON), or if old is nil and
// key does not exist. It reports whether the swap succeeded. When ttl is zero
// or negative, CompareAndSwap returns false and a nil error without writing.
func (c *Cache) CompareAndSwap(ctx context.Context, key string, old, value any, ttl time.Duration) (bool, error) {
	c = c.Resolve(ctx)
	if ttl <= 0 {
		return false, nil
	}
	var oldRaw []byte
	if old != nil {
		var err error
		if oldRaw, err = encode(key, old); err != nil {
			return false, err
		}
	}
	raw, err := encode(key, value)
	if err != nil {
		return false, err
	}
	defer c.forgetMemo(ctx, key)

	return c.ops().CompareAndSwap(ctx, c.prefix+key, oldRaw, raw, ttl)
}

// Touch resets key's expiration to ttl from now without modifying its value,
// and reports whether key existed. When ttl is zero or negative, Touch removes
// key if it exists and reports whether it was present.
func (c *Cache) Touch(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	c = c.Resolve(ctx)
	if ttl <= 0 {
		had, err := c.Has(ctx, key)
		if err != nil || !had {
			return false, err
		}

		return true, c.Forget(ctx, key)
	}

	defer c.forgetMemo(ctx, key)
	for {
		raw, err := c.ops().Get(ctx, c.prefix+key, nil)
		if err != nil || raw == nil {
			return false, err
		}
		// Swapping the value for itself keeps a value that another caller
		// writes meanwhile, rather than putting the old one back.
		touched, err := c.ops().CompareAndSwap(ctx, c.prefix+key, raw, raw, ttl)
		if err != nil || touched {
			return touched, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
}

// Increment atomically adds by to an existing integer value without changing
// its expiration time, returning the new total and true. Pass a negative by to
// decrement. If key does not exist, Increment returns 0, false, nil. If the
// stored value is not an integer, Increment returns [ErrNotInteger].
func (c *Cache) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	c = c.Resolve(ctx)
	defer c.forgetMemo(ctx, key)

	return c.ops().Increment(ctx, c.prefix+key, by)
}

// IncrementOrAdd atomically adds by to an existing integer value, or stores by
// for ttl if key does not exist, returning the resulting total. When ttl is
// zero or negative and key does not exist, IncrementOrAdd returns by without
// storing it.
func (c *Cache) IncrementOrAdd(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	for {
		total, ok, err := c.Increment(ctx, key, by)
		if err != nil || ok {
			return total, err
		}
		added, err := c.Add(ctx, key, by, ttl)
		if err != nil || added || ttl <= 0 {
			return by, err
		}
		// Another caller added the key between the two steps, so it has a
		// value to increment now.
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// Remember returns the cached value for key, or calls fn, stores its result
// for ttl, and returns it. If fn returns an error, Remember returns that error
// without writing to the cache. A stored value that fails to decode into T is
// treated as a cache miss so deploying a schema change recovers automatically.
//
// Concurrent callers that miss at the same time each run fn. Coordinate them
// with [Cache.Lock] if the work must run only once.
func (c *Cache) Remember[T any](ctx context.Context, key string, ttl time.Duration, fn func(ctx context.Context) (T, error)) (T, error) {
	if value, ok, err := c.decoded[T](ctx, key); err != nil || ok {
		return value, err
	}

	value, err := fn(ctx)
	if err != nil {
		return value, err
	}

	return value, c.Put(ctx, key, value, ttl)
}

// Flexible implements stale-while-revalidate caching. While the cached value
// is younger than fresh, Flexible returns it immediately. Between fresh and
// stale, Flexible returns the stale value immediately and runs fn in a
// background goroutine to refresh it. Once stale expires, Flexible calls fn
// synchronously and stores the new result.
//
// The background refresh detaches from ctx's cancellation and database
// transaction so it completes after the HTTP response finishes. An internal
// lock ensures only one caller refreshes a stale key at a time. If a refresh
// fails, the stale value remains cached and the error is logged.
func (c *Cache) Flexible[T any](ctx context.Context, key string, fresh, stale time.Duration, fn func(ctx context.Context) (T, error)) (T, error) {
	c = c.Resolve(ctx)
	created, found, err := c.Get[int64](ctx, flexibleCreated(key))
	if err != nil {
		var zero T
		return zero, err
	}

	if found {
		value, ok, err := c.decoded[T](ctx, key)
		if err != nil {
			return value, err
		}
		if ok {
			if scope.Now(ctx).Before(time.UnixMilli(created).Add(fresh)) {
				return value, nil
			}

			// The refresh reads past the memo, which may still remember
			// the creation time another caller's refresh replaced.
			startRefresh(ctx, func(ctx context.Context) {
				c.root.refreshFlexible(ctx, key, created, stale, fn)
			})

			return value, nil
		}
	}

	value, err := fn(ctx)
	if err != nil {
		return value, err
	}

	return value, c.putFlexible(ctx, key, value, stale)
}

// Forget deletes key from the cache.
func (c *Cache) Forget(ctx context.Context, key string) error {
	c = c.Resolve(ctx)
	defer c.forgetMemo(ctx, key)

	return c.ops().Forget(ctx, c.prefix+key)
}

// Flush removes every cached value in the underlying store, regardless of key
// prefix.
func (c *Cache) Flush(ctx context.Context) error {
	c = c.Resolve(ctx)
	defer c.forgetMemos(ctx)

	return c.ops().Flush(ctx)
}

// Prune deletes expired values and locks immediately if the underlying store
// implements [PruningStore], reporting whether pruning was supported.
// [DatabaseStore] also prunes automatically about once an hour, so call Prune
// when you want expired rows removed right away.
func (c *Cache) Prune(ctx context.Context) (bool, error) {
	c = c.Resolve(ctx)
	pruning, ok := c.store.(PruningStore)
	if !ok {
		return false, nil
	}

	return true, pruning.Prune(ctx)
}

// ForceReleaseLock deletes the named lock regardless of who holds it. Like
// [AtomicLock.ForceRelease], it detaches from ctx cancellation.
func (c *Cache) ForceReleaseLock(ctx context.Context, name string) error {
	return c.RestoreLock(name, "").ForceRelease(ctx)
}

type background interface {
	Background(ctx context.Context, work func(ctx context.Context) error)
}

func startRefresh(ctx context.Context, work func(ctx context.Context)) {
	if app, ok := scope.Find[background](ctx); ok {
		app.Background(db.Outside(ctx), func(ctx context.Context) error {
			work(ctx)
			return nil
		})
		return
	}

	go work(db.Outside(context.WithoutCancel(ctx)))
}

// refreshFlexible replaces a stale value, unless another caller is
// replacing it or already has.
func (c *Cache) refreshFlexible[T any](ctx context.Context, key string, created int64, stale time.Duration, fn func(ctx context.Context) (T, error)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			scope.Logger(ctx).ErrorContext(ctx, fmt.Sprintf("refreshing the cache key %s panicked: %v", key, recovered))
		}
	}()

	_, err := c.Lock("laravel:flexible:lock:"+key, max(stale, time.Second)).Run(ctx, func(ctx context.Context) error {
		current, _, err := c.Get[int64](ctx, flexibleCreated(key))
		if err != nil || current != created {
			return err
		}
		value, err := fn(ctx)
		if err != nil {
			return err
		}

		return c.putFlexible(ctx, key, value, stale)
	})
	if err != nil {
		scope.Logger(ctx).ErrorContext(telemetry.LoggingError(ctx, err), fmt.Sprintf("refreshing the cache key %s failed: %v", key, err))
	}
}

func (c *Cache) putFlexible(ctx context.Context, key string, value any, stale time.Duration) error {
	if err := c.Put(ctx, key, value, stale); err != nil {
		return err
	}

	return c.Put(ctx, flexibleCreated(key), scope.Now(ctx).UnixMilli(), stale)
}

// flexibleCreated returns the key that holds when [Cache.Flexible] computed
// the key's value, in Unix milliseconds.
func flexibleCreated(key string) string {
	return "laravel:flexible:created:" + key
}

// decoded returns the key's value as a T, and reports false when the key
// has no value or its value doesn't decode as a T, which [Cache.Remember]
// and [Cache.Flexible] treat as missing.
func (c *Cache) decoded[T any](ctx context.Context, key string) (T, bool, error) {
	raw, err := c.read(ctx, key, nil)
	if err != nil || raw == nil {
		var zero T
		return zero, false, err
	}
	value, err := decode[T](key, raw)

	return value, err == nil, nil
}

func decode[T any](key string, raw []byte) (T, error) {
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, decodeError{fmt.Errorf("cache: the value of %s isn't a %T: %w", key, value, err)}
	}

	return value, nil
}

// checkDecodes reports whether raw decodes as a T, for the span of the read
// that found it.
func checkDecodes[T any](key string, raw []byte) error {
	_, err := decode[T](key, raw)

	return err
}

// decodeError is a cached value that doesn't decode.
type decodeError struct{ error }

func (e decodeError) Unwrap() error { return e.error }

// TraceSummary describes the failure without the value.
func (decodeError) TraceSummary() (string, string) { return "decode", "cache decode failed" }

func encode(key string, value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("cache: encoding the value of %s: %w", key, err)
	}

	return raw, nil
}

// incremented returns value, an encoded integer, plus by.
func incremented(value []byte, by int64) ([]byte, int64, error) {
	n, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		return nil, 0, ErrNotInteger
	}
	n += by

	return strconv.AppendInt(nil, n, 10), n, nil
}
