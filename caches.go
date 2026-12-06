package laravel

import (
	"errors"
	"fmt"
	"sync"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/redis"
)

// cacheStore returns the cache with the application's own store, or else
// the store CACHE_STORE names, which may be one of packages. The database
// store keeps values on conn and locks on lockConn. A nil conn means the
// application has no database.
func cacheStore(cfg *config.Config, conn, lockConn *db.DB, redisConnections *redis.Connections, packages map[string]cache.Store, own cache.Store) (*cache.Cache, error) {
	if own != nil {
		return cache.New(own, cfg.Cache.Prefix), nil
	}
	store, err := cacheStores{cfg, conn, lockConn, redisConnections, packages}.open(cfg.Cache.Store, "CACHE_STORE is set to")
	if err != nil {
		return nil, err
	}

	return cache.New(store, cfg.Cache.Prefix), nil
}

// namedCaches returns the function behind cache.Use. It opens each store
// once, the first time it's named, and gives appCache for the store that
// CACHE_STORE names, so both reach the same values.
func namedCaches(cfg *config.Config, conn, lockConn *db.DB, redisConnections *redis.Connections, packages map[string]cache.Store, appCache *cache.Cache) func(name string) (*cache.Cache, error) {
	stores := cacheStores{cfg, conn, lockConn, redisConnections, packages}
	var mu sync.Mutex
	opened := map[string]*cache.Cache{cfg.Cache.Store: appCache}

	return func(name string) (*cache.Cache, error) {
		mu.Lock()
		defer mu.Unlock()
		if c, ok := opened[name]; ok {
			return c, nil
		}
		store, err := stores.open(name, "cache.Use is given")
		if err != nil {
			return nil, err
		}
		c := cache.New(store, cfg.Cache.Prefix)
		opened[name] = c

		return c, nil
	}
}

// cacheStores opens the application's cache stores by name.
type cacheStores struct {
	cfg            *config.Config
	conn, lockConn *db.DB
	redis          *redis.Connections
	packages       map[string]cache.Store
}

// open returns the store called name. Setting says where the name came
// from, such as "CACHE_STORE is set to", for the error.
func (s cacheStores) open(name, setting string) (cache.Store, error) {
	switch {
	case s.packages[name] != nil:
		return s.packages[name], nil
	case name == "memory":
		return cache.NewMemoryStore(), nil
	case name == "database" && s.conn == nil:
		return nil, fmt.Errorf("laravel: %s database, but the application has no database: set DATABASE_URL", setting)
	case name == "database":
		return cache.NewDatabaseStore(s.conn, s.cfg.Cache.Table, s.lockConn, s.cfg.Cache.LockTable), nil
	case name == "redis":
		values, valuesErr := s.redis.Client(s.cfg.Cache.RedisConnection)
		locks, locksErr := s.redis.Client(s.cfg.Cache.RedisLockConnection)
		if err := errors.Join(valuesErr, locksErr); err != nil {
			return nil, fmt.Errorf("laravel: %s redis, but REDIS_CACHE_CONNECTION or REDIS_CACHE_LOCK_CONNECTION can't be used: %w", setting, err)
		}

		return redis.NewCacheStore(values, locks), nil
	case name == "failover":
		return s.failover(setting)
	case name == "discard":
		return cache.DiscardStore{}, nil
	default:
		return nil, s.unknown(name, setting)
	}
}

// failover returns the store that tries each store in
// CACHE_FAILOVER_STORES in turn.
func (s cacheStores) failover(setting string) (cache.Store, error) {
	if len(s.cfg.Cache.FailoverStores) == 0 {
		return nil, fmt.Errorf("laravel: %s failover, but config.Cache.FailoverStores lists no stores", setting)
	}
	const listed = "CACHE_FAILOVER_STORES lists"
	var stores []cache.Store
	var errs []error
	for _, name := range s.cfg.Cache.FailoverStores {
		if name == "failover" {
			errs = append(errs, s.unknown(name, listed))
			continue
		}
		store, err := s.open(name, listed)
		stores = append(stores, store)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return cache.NewFailoverStore(stores...), nil
}

func (s cacheStores) unknown(name, setting string) error {
	return fmt.Errorf("laravel: %s %q, which isn't a cache store: use %s, or set Options.Cache to a store of your own", setting, name, storeNames([]string{"memory", "database", "redis", "failover", "discard"}, s.packages))
}
