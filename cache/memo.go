package cache

import (
	"context"
	"sync"

	"go.laravel.com/internal/scope"
)

// Memos stores the values read by memoized caches created with [Cache.Memo]
// for a single unit of work, such as an HTTP request or job attempt. The
// framework attaches a fresh Memos to each request, job, command, and test
// context. The zero value of Memos is ready to use and safe for concurrent
// access.
type Memos struct {
	mu sync.Mutex
	// values holds each cache's remembered values by key, with nil for a
	// key the store had no value for.
	values map[*Cache]map[string][]byte
}

// memoized is what a memoized cache reads from the application that a
// context carries.
type memoized interface {
	CacheMemos() *Memos
}

// memosOf returns the memos of the unit of work that ctx carries.
func memosOf(ctx context.Context) *Memos {
	return scope.Get[memoized](ctx, "cache.Memo").CacheMemos()
}

func (m *Memos) get(c *Cache, key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, ok := m.values[c][key]

	return raw, ok
}

func (m *Memos) put(c *Cache, key string, raw []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.values == nil {
		m.values = map[*Cache]map[string][]byte{}
	}
	if m.values[c] == nil {
		m.values[c] = map[string][]byte{}
	}
	m.values[c][key] = raw
}

func (m *Memos) forget(c *Cache, keys []string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, key := range keys {
		delete(m.values[c], key)
	}
}

func (m *Memos) clear(c *Cache) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.values, c)
}

// read returns the key's stored value, from the memo when c has one. A
// value that check refuses fails the read's span.
func (c *Cache) read(ctx context.Context, key string, check func(key string, raw []byte) error) ([]byte, error) {
	raws, err := c.readMany(ctx, []string{key}, check)
	if err != nil {
		return nil, err
	}

	return raws[0], nil
}

// readMany returns the keys' values in the order of keys, with nil for
// each key without one. A memoized cache reads the keys its unit of work
// remembers from the memo, and remembers the others. A [ManyStore] reads
// several keys in one round trip.
func (c *Cache) readMany(ctx context.Context, keys []string, check func(key string, raw []byte) error) ([][]byte, error) {
	c = c.Resolve(ctx)
	var memos *Memos
	if c.memo {
		memos = memosOf(ctx)
	}

	raws := make([][]byte, len(keys))
	missing := make([]int, 0, len(keys))
	for i, key := range keys {
		if memos != nil {
			if raw, ok := memos.get(c.root, key); ok {
				raws[i] = raw
				continue
			}
		}
		missing = append(missing, i)
	}

	if _, many := c.store.(ManyStore); many && len(missing) > 1 {
		prefixed := make([]string, len(missing))
		for j, i := range missing {
			prefixed[j] = c.prefix + keys[i]
		}
		read, err := c.ops().GetMany(ctx, prefixed, check)
		if err != nil {
			return nil, err
		}
		for j, i := range missing {
			raws[i] = read[j]
		}
	} else {
		for _, i := range missing {
			raw, err := c.ops().Get(ctx, c.prefix+keys[i], check)
			if err != nil {
				return nil, err
			}
			raws[i] = raw
		}
	}

	if memos != nil {
		for _, i := range missing {
			memos.put(c.root, keys[i], raws[i])
		}
	}

	return raws, nil
}

// forgetMemo forgets what the unit of work that ctx carries remembers of
// keys, so a write through any cache of the same root reaches the memo's
// next read.
func (c *Cache) forgetMemo(ctx context.Context, keys ...string) {
	if memos := memosIn(ctx); memos != nil {
		memos.forget(c.root, keys)
	}
}

// forgetMemos forgets every value the unit of work that ctx carries
// remembers of c's root, after a flush.
func (c *Cache) forgetMemos(ctx context.Context) {
	if memos := memosIn(ctx); memos != nil {
		memos.clear(c.root)
	}
}

// memosIn returns the memos of the unit of work that ctx carries, or nil
// for a context without an application, which has no memo to forget.
func memosIn(ctx context.Context) *Memos {
	if app, ok := scope.Find[memoized](ctx); ok {
		return app.CacheMemos()
	}

	return nil
}
