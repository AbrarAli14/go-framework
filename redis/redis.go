// Package redis manages an application's Redis connections and provides
// Redis-backed cache and session stores built on [github.com/redis/go-redis/v9].
//
// Call [From] to get the client for the application's default connection, or
// [Connection] to get another named connection from the context of a request,
// job, command, or test:
//
//	views, err := redis.From(r).Incr(r, "post:42:views").Result()
//	if err != nil {
//		return web.Fail(err)
//	}
//
// The returned [Client] supports all Redis commands, pipelines, Lua scripts,
// and pub/sub subscriptions. To register or remove connections at runtime, read
// the application's [Connections] registry with [Manager].
//
// This package also provides [CacheStore] and [SessionStore] for storing
// application cache entries, distributed locks, and user sessions in Redis.
package redis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"

	goredis "github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
)

// go-redis logs each idle connection the server closed when it next takes the
// connection from the pool, then runs the command on another, so its log
// says nothing went wrong. An application's own goredis.SetLogger replaces
// this filter.
func init() {
	goredis.SetLogger(logging.NewBlacklistLogger([]string{"push: pre-command drain failed, retiring conn: EOF"}))
}

// Client is a go-redis universal client that runs any Redis command. It is
// backed by a single-node client for a standalone server or a cluster client
// for a Redis Cluster, so application code does not need to import go-redis
// directly.
type Client = goredis.UniversalClient

// Pipeliner queues multiple Redis commands to send in a single round trip
// inside [Client.Pipelined] or [Client.TxPipelined].
type Pipeliner = goredis.Pipeliner

// Script runs a Lua script on Redis using EVALSHA with automatic fallback to
// EVAL. Construct one with [NewScript].
type Script = goredis.Script

// NewScript returns a [*Script] that executes src on Redis.
func NewScript(src string) *Script {
	return goredis.NewScript(src)
}

// PubSub subscribes to Redis pub/sub channels returned by [Client.Subscribe]
// and [Client.PSubscribe].
type PubSub = goredis.PubSub

// Message is a message received from a [PubSub] subscription.
type Message = goredis.Message

// Z represents a sorted set member and its score.
type Z = goredis.Z

// ZRangeBy specifies range options for sorted set queries.
type ZRangeBy = goredis.ZRangeBy

// Command result type aliases re-exported from go-redis so pipeline callbacks
// and helpers do not need to import github.com/redis/go-redis/v9 directly.
type (
	Cmd                = goredis.Cmd
	StatusCmd          = goredis.StatusCmd
	IntCmd             = goredis.IntCmd
	StringCmd          = goredis.StringCmd
	BoolCmd            = goredis.BoolCmd
	FloatCmd           = goredis.FloatCmd
	DurationCmd        = goredis.DurationCmd
	SliceCmd           = goredis.SliceCmd
	StringSliceCmd     = goredis.StringSliceCmd
	IntSliceCmd        = goredis.IntSliceCmd
	BoolSliceCmd       = goredis.BoolSliceCmd
	FloatSliceCmd      = goredis.FloatSliceCmd
	MapStringStringCmd = goredis.MapStringStringCmd
	ZSliceCmd          = goredis.ZSliceCmd
)

// Nil is returned when a Redis command finds no value for a key, such as a GET
// on a missing key. Check for it with [errors.Is].
const Nil = goredis.Nil

// Connections manages an application's named Redis clients. It creates each
// client from config.Redis.Connections on first use, and each client opens
// network connections on its first command. All methods on Connections are safe
// for concurrent use.
type Connections struct {
	mu       sync.Mutex
	servers  map[string]config.RedisConnection
	clients  map[string]Client
	replaced []Client
}

// New creates a [Connections] registry from the servers configured in cfg.
func New(cfg config.Redis) *Connections {
	servers := maps.Clone(cfg.Connections)
	if servers == nil {
		servers = map[string]config.RedisConnection{}
	}

	return &Connections{servers: servers, clients: map[string]Client{}}
}

// Client returns the [Client] for the named connection. Repeated calls with the
// same name return the same client and share its underlying connection pool.
//
// Client returns an error if no connection with that name is configured or if
// the connection's settings are invalid.
func (c *Connections) Client(name string) (Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if client, ok := c.clients[name]; ok {
		return client, nil
	}
	server, ok := c.servers[name]
	if !ok {
		return nil, fmt.Errorf("redis: there is no connection named %q in config.Redis.Connections, which has %s", name, strings.Join(slices.Sorted(maps.Keys(c.servers)), ", "))
	}
	client, err := newClient(server)
	if err != nil {
		return nil, fmt.Errorf("redis: the connection %s: %w", name, err)
	}
	c.clients[name] = client

	return client, nil
}

// Add registers a named connection or replaces an existing one, such as a
// connection whose URL your application loads from the database:
//
//	redis.Manager(ctx).Add("reports", config.RedisConnection{URL: url})
//
// Later calls to [Connections.Client] for name return a client for the new
// server. Any client returned before the replacement stays open until
// [Connections.Close] runs, including clients already held by cache or session
// stores. Passing the same settings that name already uses keeps the existing
// client and its connection pool.
func (c *Connections) Add(name string, server config.RedisConnection) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if current, ok := c.servers[name]; ok && sameServer(current, server) {
		return
	}
	if client, ok := c.clients[name]; ok {
		c.replaced = append(c.replaced, client)
		delete(c.clients, name)
	}
	c.servers[name] = server
}

// Remove deletes the named connection from the registry and closes its client
// if one was created. Any command still running on that client fails, so remove
// a connection only after nothing uses it. Remove returns any error from
// closing the client.
func (c *Connections) Remove(name string) error {
	c.mu.Lock()
	delete(c.servers, name)
	client, ok := c.clients[name]
	delete(c.clients, name)
	c.mu.Unlock()
	if !ok {
		return nil
	}

	return client.Close()
}

// Close closes every active client in the registry along with any clients
// replaced by [Connections.Add], and returns any close errors joined together.
// Calling [Connections.Client] after Close creates a fresh client.
func (c *Connections) Close() error {
	c.mu.Lock()
	clients := slices.Concat(slices.Collect(maps.Values(c.clients)), c.replaced)
	clear(c.clients)
	c.replaced = nil
	c.mu.Unlock()

	var errs []error
	for _, client := range clients {
		errs = append(errs, client.Close())
	}

	return errors.Join(errs...)
}

func sameServer(a, b config.RedisConnection) bool {
	return a.URL == b.URL && a.DB == b.DB && slices.Equal(a.Cluster, b.Cluster)
}

// application is what package redis reads from the application that a
// context carries.
type application interface {
	Redis() *Connections
}

// From returns the [Client] for the application's "default" Redis connection,
// matching Connection(ctx, "default"):
//
//	views, err := redis.From(r).Incr(r, "post:42:views").Result()
//
// From panics if ctx does not carry an application scope, if no "default"
// connection is configured, or if its settings are invalid.
func From(ctx context.Context) Client {
	return client(ctx, "redis.From", "default")
}

// Manager returns the [Connections] registry for the application attached to
// ctx. Use it when you need to add or remove connections dynamically with
// [Connections.Add] or [Connections.Remove].
//
// Manager panics if ctx does not carry an application scope.
func Manager(ctx context.Context) *Connections {
	return scope.Get[application](ctx, "redis.Manager").Redis()
}

// Connection returns the [Client] for the named Redis connection configured in
// config.Redis.Connections:
//
//	err := redis.Connection(r, "reports").HSet(r, "report:42", "status", "done").Err()
//
// Repeated calls with the same name return the same client, which opens network
// connections on its first command. Connection panics if ctx does not carry an
// application scope, if no connection with that name is configured, or if its
// settings are invalid.
func Connection(ctx context.Context, name string) Client {
	return client(ctx, "redis.Connection", name)
}

func client(ctx context.Context, function, name string) Client {
	client, err := scope.Get[application](ctx, function).Redis().Client(name)
	if err != nil {
		panic(err)
	}

	return client
}

// newClient returns a client for the server, or for the cluster that it
// lists. A context that ends stops a command, so a worker told to stop
// stops waiting for a job, and a request whose client left stops waiting
// for Redis.
func newClient(server config.RedisConnection) (Client, error) {
	if len(server.Cluster) == 0 {
		options, err := clientOptions(server)
		if err != nil {
			return nil, err
		}

		client := goredis.NewClient(options)
		client.AddHook(tracingHook{server: serverOf(options), database: options.DB})

		return client, nil
	}

	switch {
	case server.URL != "":
		return nil, errors.New("it sets both URL and Cluster: set one")
	case server.DB != 0:
		return nil, fmt.Errorf("it's a cluster with DB %d, but a cluster has only database 0", server.DB)
	}
	options, err := goredis.ParseClusterURL(server.Cluster[0])
	if err != nil {
		return nil, err
	}
	for _, node := range server.Cluster[1:] {
		other, err := goredis.ParseClusterURL(node)
		if err != nil {
			return nil, err
		}
		options.Addrs = append(options.Addrs, other.Addrs...)
	}
	options.ContextTimeoutEnabled = true

	client := goredis.NewClusterClient(options)
	client.AddHook(tracingHook{})
	client.OnNewNode(func(node *goredis.Client) {
		node.AddHook(nodeHook{node: serverOf(node.Options())})
	})

	return client, nil
}

// clientOptions reads the server's URL, with its DB unless the URL names a
// database.
func clientOptions(server config.RedisConnection) (*goredis.Options, error) {
	options, err := goredis.ParseURL(server.URL)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(server.URL)
	if !u.Query().Has("db") && (u.Scheme == "unix" || strings.Trim(u.Path, "/") == "") {
		options.DB = server.DB
	}
	options.ContextTimeoutEnabled = true

	return options, nil
}
