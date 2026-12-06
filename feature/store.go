package feature

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"go.laravel.com/db"
	appscope "go.laravel.com/internal/scope"
)

// Pair identifies a single stored feature value by feature name and scope key.
type Pair struct {
	// Feature is the feature's storage name.
	Feature string
	// Scope is the scope's storage key from [Scope.FeatureScope].
	Scope string
}

// Store persists resolved feature values as raw JSON bytes keyed by feature
// name and scope key. The framework provides [MemoryStore] and [DatabaseStore],
// and laravel.Options accepts any custom Store implementation such as one
// backed by Redis.
type Store interface {
	// Get loads stored values for every combination of features and scopes in a
	// single read, omitting pairs that have no stored value. Single checks read
	// one feature and one scope, [Scoped.All] reads all features for a scope
	// type, and [Load] reads one feature for multiple scopes.
	Get(ctx context.Context, features, scopes []string) (map[Pair][]byte, error)
	// Add stores value for feature and scope only if no value is stored yet,
	// returning nil when value was written or the existing value when another
	// caller stored one first. Because concurrent first checks race to call
	// Add, the existence check and write must be atomic, such as an insert that
	// ignores a unique-key conflict.
	Add(ctx context.Context, feature, scope string, value []byte) ([]byte, error)
	// Set stores value for feature and scope, overwriting any existing value.
	Set(ctx context.Context, feature, scope string, value []byte) error
	// UpdateAll overwrites the stored value for every scope that currently has
	// a value for feature, leaving scopes without a stored value unchanged.
	UpdateAll(ctx context.Context, feature string, value []byte) error
	// Forget deletes the stored value for feature and scope if one exists.
	Forget(ctx context.Context, feature, scope string) error
	// Purge deletes all stored values for the named features across every
	// scope. Calling Purge with no feature names deletes nothing.
	Purge(ctx context.Context, features ...string) error
	// Names returns the names of all features that currently have at least one
	// stored value, in any order.
	Names(ctx context.Context) ([]string, error)
}

// MemoryStore is an in-memory [Store] whose values live only for the lifetime
// of the process. Each application receives its own MemoryStore, so tests stay
// isolated from one another. All methods are safe for concurrent use.
type MemoryStore struct {
	mu     sync.Mutex
	values map[Pair][]byte
}

// NewMemoryStore returns an empty [MemoryStore].
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{values: map[Pair][]byte{}}
}

// Get returns cloned copies of all stored values matching features and scopes.
func (m *MemoryStore) Get(_ context.Context, features, scopes []string) (map[Pair][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := map[Pair][]byte{}
	for _, feature := range features {
		for _, scope := range scopes {
			if value, ok := m.values[Pair{feature, scope}]; ok {
				found[Pair{feature, scope}] = slices.Clone(value)
			}
		}
	}

	return found, nil
}

// Add stores value for feature and scope if absent and returns nil, or returns
// a clone of the existing value without overwriting it.
func (m *MemoryStore) Add(_ context.Context, feature, scope string, value []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if earlier, ok := m.values[Pair{feature, scope}]; ok {
		return slices.Clone(earlier), nil
	}
	m.values[Pair{feature, scope}] = slices.Clone(value)

	return nil, nil
}

// Set stores value for feature and scope, replacing any existing value.
func (m *MemoryStore) Set(_ context.Context, feature, scope string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[Pair{feature, scope}] = slices.Clone(value)

	return nil
}

// UpdateAll replaces the stored value for every scope that has an entry for
// feature.
func (m *MemoryStore) UpdateAll(_ context.Context, feature string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for pair := range m.values {
		if pair.Feature == feature {
			m.values[pair] = slices.Clone(value)
		}
	}

	return nil
}

// Forget removes the stored value for feature and scope if present.
func (m *MemoryStore) Forget(_ context.Context, feature, scope string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.values, Pair{feature, scope})

	return nil
}

// Purge removes all stored values for the named features across every scope.
func (m *MemoryStore) Purge(_ context.Context, features ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.values, func(pair Pair, _ []byte) bool {
		return slices.Contains(features, pair.Feature)
	})

	return nil
}

// Names returns the distinct names of all features currently stored in m.
func (m *MemoryStore) Names(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for pair := range m.values {
		if !slices.Contains(names, pair.Feature) {
			names = append(names, pair.Feature)
		}
	}

	return names, nil
}

// DatabaseStore persists feature values in a shared SQL table with name, scope,
// value, created_at, and updated_at columns and a unique index on (name,
// scope). When ctx carries an open transaction on the store's connection,
// writes participate in that transaction and roll back with it.
type DatabaseStore struct {
	conn  *db.DB
	table string
}

// NewDatabaseStore returns a [DatabaseStore] that reads and writes feature
// values in table (typically "features") on conn.
func NewDatabaseStore(conn *db.DB, table string) *DatabaseStore {
	return &DatabaseStore{conn: conn, table: table}
}

// Get loads all stored rows matching features and scopes from the database
// table in a single query.
func (d *DatabaseStore) Get(ctx context.Context, features, scopes []string) (map[Pair][]byte, error) {
	type featureRow struct {
		Name  string
		Scope string
		Value string
	}
	rows, err := d.query(ctx).Select("name", "scope", "value").WhereIn("name", features).WhereIn("scope", scopes).Get[featureRow](ctx)
	if err != nil {
		return nil, err
	}
	found := make(map[Pair][]byte, len(rows))
	for _, row := range rows {
		found[Pair{row.Name, row.Scope}] = []byte(row.Value)
	}

	return found, nil
}

// Add inserts value for feature and scope if no row exists, or reads and
// returns the winning row's value on a unique-key conflict. If the conflicting
// row is deleted before it can be read, Add retries up to three times before
// returning an error.
func (d *DatabaseStore) Add(ctx context.Context, feature, scope string, value []byte) ([]byte, error) {
	for range 3 {
		inserted, err := d.query(ctx).InsertOrIgnore(ctx, row(ctx, feature, scope, value))
		if err != nil || inserted > 0 {
			return nil, err
		}

		// A locking read sees the row that won even when it's newer than
		// the snapshot of the transaction it runs in.
		earlier, err := d.pair(ctx, feature, scope).SharedLock().Pluck[string](ctx, "value")
		if err != nil {
			return nil, err
		}
		if len(earlier) > 0 {
			return []byte(earlier[0]), nil
		}
	}

	return nil, fmt.Errorf("feature: can't store the value of %s for %s: another process keeps deleting it", feature, scope)
}

// Set upserts value for feature and scope in the database table.
func (d *DatabaseStore) Set(ctx context.Context, feature, scope string, value []byte) error {
	_, err := d.query(ctx).Upsert(ctx, []db.Values{row(ctx, feature, scope, value)}, []string{"name", "scope"}, []string{"value", "updated_at"})

	return err
}

// UpdateAll updates the value column for every stored row matching feature.
func (d *DatabaseStore) UpdateAll(ctx context.Context, feature string, value []byte) error {
	_, err := d.query(ctx).Where("name", "=", feature).Update(ctx, db.Values{"value": string(value), "updated_at": appscope.Now(ctx)})

	return err
}

// Forget deletes the row for feature and scope from the database table.
func (d *DatabaseStore) Forget(ctx context.Context, feature, scope string) error {
	_, err := d.pair(ctx, feature, scope).Delete(ctx)

	return err
}

// Purge deletes all rows for the named features from the database table.
func (d *DatabaseStore) Purge(ctx context.Context, features ...string) error {
	if len(features) == 0 {
		return nil
	}
	_, err := d.query(ctx).WhereIn("name", features).Delete(ctx)

	return err
}

// Names returns the distinct feature names currently stored in the database
// table.
func (d *DatabaseStore) Names(ctx context.Context) ([]string, error) {
	return d.query(ctx).Distinct().Pluck[string](ctx, "name")
}

// query returns a query of the store's table, in ctx's transaction on the
// store's connection, if any.
func (d *DatabaseStore) query(ctx context.Context) *db.Query {
	return db.Table(d.table).On(d.conn.Within(ctx))
}

func (d *DatabaseStore) pair(ctx context.Context, feature, scope string) *db.Query {
	return d.query(ctx).Where("name", "=", feature).Where("scope", "=", scope)
}

func row(ctx context.Context, feature, scope string, value []byte) db.Values {
	now := appscope.Now(ctx)

	return db.Values{"name": feature, "scope": scope, "value": string(value), "created_at": now, "updated_at": now}
}
