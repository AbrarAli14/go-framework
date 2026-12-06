package redis_test

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/redis"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/tracing"
	"go.laravel.com/web"
)

// These tests keep their keys in databases 10 and 11, so they can't touch
// the keys of other packages' tests, which run at the same time.
const defaultDB, cacheDB = 10, 11

// testConfig returns a test application's configuration with its Redis
// connections on the server in LARAVEL_TEST_REDIS_URL, and skips the test
// when it isn't set.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	url := os.Getenv("LARAVEL_TEST_REDIS_URL")
	if url == "" {
		t.Skip("LARAVEL_TEST_REDIS_URL isn't set")
	}
	cfg := laraveltest.Config()
	cfg.Redis.Connections["default"] = config.RedisConnection{URL: url, DB: defaultDB}
	cfg.Redis.Connections["cache"] = config.RedisConnection{URL: url, DB: cacheDB}
	cfg.Cache.Prefix = "redistest_" + strings.ReplaceAll(t.Name(), "/", "_") + "_"

	forget := func() {
		for _, db := range []int{defaultDB, cacheDB} {
			options, err := goredis.ParseURL(url)
			if err != nil {
				t.Fatal(err)
			}
			options.DB = db
			client := goredis.NewClient(options)
			if keys := client.Keys(context.Background(), cfg.Cache.Prefix+"*").Val(); len(keys) > 0 {
				client.Del(context.Background(), keys...)
			}
			_ = client.Close()
		}
	}
	forget()
	t.Cleanup(forget)

	return cfg
}

type countView struct{ key string }

func (countView) Name() string        { return "views:count" }
func (countView) Description() string { return "Count a view" }

func (c countView) Run(ctx context.Context, _ *console.Console) error {
	return redis.Connection(ctx, "default").Incr(ctx, c.key).Err()
}

func TestHandlersCommandsAndTestsShareAConnectionsClient(t *testing.T) {
	cfg := testConfig(t)
	key := cfg.Cache.Prefix + "views"
	client := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Commands: []laravel.Command{countView{key}},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/views", func(r *web.Request) *web.Response {
				views, err := redis.From(r).Incr(r, key).Result()
				if err != nil {
					return web.Fail(err)
				}
				return web.JSON(views)
			})
		}},
	})
	client.Post("/api/views", nil).AssertOK().AssertSee("1")
	client.Command("views:count").AssertSuccessful()

	ctx := client.Context()
	first, second := redis.From(ctx), redis.Connection(ctx, "default")
	if first != second {
		t.Error("From and Connection(default) returned different clients")
	}
	if views, err := first.Get(ctx, key).Int(); views != 2 || err != nil {
		t.Errorf("the test's client read %d views (%v), want the handler's and the command's 2", views, err)
	}
	if db := redis.Connection(ctx, "cache").(*goredis.Client).Options().DB; db != cacheDB {
		t.Errorf("the cache connection selects database %d, want %d", db, cacheDB)
	}

	defer func() {
		if recovered := recover(); recovered == nil || !strings.Contains(fmt.Sprint(recovered), `no connection named "reports"`) {
			t.Errorf("Connection(reports) panicked with %v, want an error naming the connection", recovered)
		}
	}()
	redis.Connection(ctx, "reports")
}

func TestAContextWithoutTheApplicationHasNoConnection(t *testing.T) {
	defer func() {
		if message, _ := recover().(string); !strings.HasPrefix(message, "redis.Connection needs the application's context") {
			t.Errorf("Connection(t.Context()) panicked with %q, want a panic that names redis.Connection", message)
		}
	}()
	redis.Connection(t.Context(), "default")
}

func TestAnApplicationThatDoesntUseRedisMakesNoClient(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Redis.Connections["default"] = config.RedisConnection{URL: "bogus://nowhere"}
	ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()

	if err := queue.From(ctx).CheckConnection("redis"); err != nil {
		t.Errorf("the redis queue connection can't take jobs: %v", err)
	}
	defer func() {
		if recovered := recover(); recovered == nil || !strings.Contains(fmt.Sprint(recovered), "the connection default") {
			t.Errorf("Connection(default) panicked with %v, want the URL's error", recovered)
		}
	}()
	redis.Connection(ctx, "default")
}

func TestClosingTheApplicationClosesTheClients(t *testing.T) {
	app, err := laravel.New(laravel.Options{Config: testConfig(t)})
	if err != nil {
		t.Fatal(err)
	}
	client := redis.Connection(app.Context(t.Context()), "default")
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Ping(t.Context()).Err(); err != goredis.ErrClosed {
		t.Errorf("a client pinged after the application closed, with %v, want ErrClosed", err)
	}
}

func TestIncrementReturnsTheExactRedisCounter(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.Store = "redis"
	ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()
	const start int64 = 1 << 53
	if err := cache.Put(ctx, "counter", start, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, found, err := cache.Increment(ctx, "counter", 1); err != nil || !found || got != start+1 {
		t.Errorf("Increment = %d, %t, %v; want %d, true, nil", got, found, err, start+1)
	}
}

func TestTheRedisCacheStoreKeepsValuesAndLocksApart(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.Store = "redis"
	ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()

	if err := cache.Put(ctx, "theme", "dark", time.Minute); err != nil {
		t.Fatal(err)
	}
	lock := cache.Lock("reports", time.Minute)
	if ok, err := lock.Acquire(ctx); !ok || err != nil {
		t.Fatalf("acquiring returned %v, %v", ok, err)
	}
	defer lock.Release(ctx)

	values, locks := redis.Connection(ctx, "cache"), redis.Connection(ctx, "default")
	if value, err := values.Get(ctx, cfg.Cache.Prefix+"theme").Result(); value != `"dark"` || err != nil {
		t.Errorf("the cache connection holds %q (%v) under the prefixed key, want \"dark\"", value, err)
	}
	if ttl := values.PTTL(ctx, cfg.Cache.Prefix+"theme").Val(); ttl <= 59*time.Second || ttl > time.Minute {
		t.Errorf("the value lives %s, want a minute", ttl)
	}
	if owner, err := locks.Get(ctx, cfg.Cache.Prefix+"reports").Result(); owner != lock.Owner() || err != nil {
		t.Errorf("the default connection holds the lock for %q (%v), want its owner %q", owner, err, lock.Owner())
	}

	if err := cache.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if has, _ := cache.Has(ctx, "theme"); has {
		t.Error("the value survived a flush")
	}
	if ok, _ := cache.Lock("reports", time.Minute).Acquire(ctx); ok {
		t.Error("a flush released the lock, want it kept on the default connection")
	}
}

func TestTheRedisSessionDriverKeepsSessionsInRedis(t *testing.T) {
	cfg := testConfig(t)
	cfg.Session.Driver = "redis"
	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/name", func(r *web.Request) *web.Response {
				var body struct {
					Name string `json:"name"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				r.Session().Put("name", body.Name)
				return web.NoContent()
			})
			route.Get("/name", func(r *web.Request) *web.Response {
				name, _ := r.Session().Get("name").(string)
				return web.Text("name: " + name)
			})
		}},
	})

	client.Post("/name", url.Values{"name": {"Taylor"}}).AssertNoContent()
	client.Get("/name").AssertSee("name: Taylor")

	sessions := redis.Connection(client.Context(), "default")
	keys, err := sessions.Keys(t.Context(), cfg.Cache.Prefix+"*").Result()
	if err != nil || len(keys) != 1 {
		t.Fatalf("the default connection holds the sessions %v (%v), want one", keys, err)
	}
	if ttl := sessions.PTTL(t.Context(), keys[0]).Val(); ttl <= cfg.Session.Lifetime-time.Minute || ttl > cfg.Session.Lifetime {
		t.Errorf("the session lives %s, want its lifetime of %s", ttl, cfg.Session.Lifetime)
	}
}

func TestAnExistingSessionThatWasDestroyedStaysDestroyed(t *testing.T) {
	cfg := testConfig(t)
	client := laraveltest.New(t, laravel.Options{Config: cfg})
	store := redis.NewSessionStore(redis.Connection(client.Context(), "default"), cfg.Cache.Prefix, time.Hour)
	ctx := t.Context()
	id := session.NewID()

	if err := store.Write(ctx, id, []byte("cart"), session.Write{Existing: true}); err != nil {
		t.Fatal(err)
	}
	if payload, err := store.Read(ctx, id); payload != nil || err != nil {
		t.Errorf("writing an existing session that isn't stored stored %q (%v), want nothing", payload, err)
	}

	if err := store.Write(ctx, id, []byte("cart"), session.Write{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, id, []byte("cart: 2"), session.Write{Existing: true}); err != nil {
		t.Fatal(err)
	}
	if payload, err := store.Read(ctx, id); string(payload) != "cart: 2" || err != nil {
		t.Errorf("the rewritten session reads %q (%v), want cart: 2", payload, err)
	}

	if err := store.Destroy(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, id, []byte("cart: 3"), session.Write{Existing: true}); err != nil {
		t.Fatal(err)
	}
	if payload, err := store.Read(ctx, id); payload != nil || err != nil {
		t.Errorf("a request that overlapped the sign-out stored %q (%v), want nothing", payload, err)
	}
}

func TestSettingsThatNameAnUnknownRedisConnectionStopTheApplication(t *testing.T) {
	for want, change := range map[string]func(cfg *config.Config){
		`no connection named "values"`: func(cfg *config.Config) { cfg.Cache.Store, cfg.Cache.RedisConnection = "redis", "values" },
		`no connection named "locks"`: func(cfg *config.Config) {
			cfg.Cache.Store, cfg.Cache.FailoverStores, cfg.Cache.RedisLockConnection = "failover", []string{"redis", "memory"}, "locks"
		},
		`no connection named "sessions"`: func(cfg *config.Config) { cfg.Session.Driver, cfg.Session.Connection = "redis", "sessions" },
		`the queue connection redis uses the Redis connection "queues", which isn't in config.Redis.Connections`: func(cfg *config.Config) {
			redisQueue := cfg.Queue.Connections["redis"]
			redisQueue.Connection = "queues"
			cfg.Queue.Connections["redis"] = redisQueue
			cfg.Queue.Default = "redis"
		},
		`MAIL_QUEUE_CONNECTION is set to "redis"`: func(cfg *config.Config) {
			delete(cfg.Redis.Connections, "default")
			cfg.Mail.QueueConnection = "redis"
		},
	} {
		cfg := laraveltest.Config()
		change(cfg)
		_, err := laravel.New(laravel.Options{Config: cfg})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New returned %v, want an error containing %q", err, want)
		}
	}

	cfg := laraveltest.Config()
	cfg.Cache.RedisConnection = "values"
	delete(cfg.Redis.Connections, "default")
	if _, err := laravel.New(laravel.Options{Config: cfg}); err != nil {
		t.Errorf("unknown Redis connections stopped an application that doesn't use Redis: %v", err)
	}
}

func TestAddingAConnectionAtRuntime(t *testing.T) {
	cfg := testConfig(t)
	ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()
	key := cfg.Cache.Prefix + "runtime"
	before := redis.Connection(ctx, "default")

	redis.Manager(ctx).Add("reports", config.RedisConnection{URL: cfg.Redis.Connections["default"].URL, DB: cacheDB})
	redis.Manager(ctx).Add("default", config.RedisConnection{URL: cfg.Redis.Connections["default"].URL, DB: cacheDB})

	if err := redis.Connection(ctx, "reports").Set(ctx, key, "seen", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if value, err := redis.Connection(ctx, "default").Get(ctx, key).Result(); value != "seen" || err != nil {
		t.Errorf("the replaced default connection read %q (%v), want the reports database's value", value, err)
	}
	if err := before.Get(ctx, key).Err(); err != redis.Nil {
		t.Errorf("the client from before Add read %v, want its own database, which lacks the key", err)
	}
	if redis.Connection(ctx, "default") == before {
		t.Error("Connection returned the replaced client after Add")
	}
}

func TestRemovingAConnectionClosesItsClient(t *testing.T) {
	connections := redis.New(config.Redis{Connections: map[string]config.RedisConnection{"team:acme": {URL: "redis://127.0.0.1:6379"}}})
	t.Cleanup(func() { _ = connections.Close() })
	removed, err := connections.Client("team:acme")
	if err != nil {
		t.Fatal(err)
	}

	if err := connections.Remove("team:acme"); err != nil {
		t.Fatal(err)
	}

	if err := removed.Ping(t.Context()).Err(); err != goredis.ErrClosed {
		t.Errorf("the removed connection's client pinged with %v, want ErrClosed", err)
	}
	if _, err := connections.Client("team:acme"); err == nil || !strings.Contains(err.Error(), `no connection named "team:acme"`) {
		t.Errorf("Client after Remove returned %v, want an error naming the connection", err)
	}
	connections.Add("team:acme", config.RedisConnection{URL: "redis://127.0.0.1:6379"})
	if again, err := connections.Client("team:acme"); err != nil || again == removed {
		t.Errorf("adding the connection again returned the removed client (%v)", err)
	}
}

func TestAClusterConnectionFindsItsNodes(t *testing.T) {
	url := os.Getenv("LARAVEL_TEST_REDIS_CLUSTER_URL")
	if url == "" {
		t.Skip("LARAVEL_TEST_REDIS_CLUSTER_URL isn't set")
	}
	cfg := laraveltest.Config()
	cfg.Redis.Connections["cache"] = config.RedisConnection{Cluster: []string{url, url}}
	cfg.Cache.Store = "redis"
	cfg.Cache.RedisLockConnection = "cache"
	cfg.Cache.Prefix = "redistest_cluster_"
	ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()

	client := redis.Connection(ctx, "cache")
	if _, ok := client.(*goredis.ClusterClient); !ok {
		t.Fatalf("the connection's client is a %T, want a cluster client", client)
	}
	if err := cache.Put(ctx, "plan", "pro", time.Minute); err != nil {
		t.Fatal(err)
	}
	if plan, _, err := cache.Get[string](ctx, "plan"); plan != "pro" || err != nil {
		t.Errorf("the cluster cache returned %q (%v), want pro", plan, err)
	}
	if err := cache.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if exists, err := client.Exists(ctx, "redistest_cluster_plan").Result(); exists != 0 || err != nil {
		t.Errorf("after a flush the key exists %d times (%v), want 0", exists, err)
	}
}

func TestAClusterNeedsItsOwnSettings(t *testing.T) {
	for want, server := range map[string]config.RedisConnection{
		"sets both URL and Cluster":        {URL: "redis://127.0.0.1:6379", Cluster: []string{"redis://127.0.0.1:7000"}},
		"a cluster has only database 0":    {Cluster: []string{"redis://127.0.0.1:7000"}, DB: 2},
		"the connection sessions: redis: ": {Cluster: []string{"bogus://127.0.0.1:7000"}},
	} {
		connections := redis.New(config.Redis{})
		connections.Add("sessions", server)
		if _, err := connections.Client("sessions"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Client returned %v, want an error containing %q", err, want)
		}
	}
}

var ran struct {
	sync.Mutex
	notes map[string][]string
}

type noteJob struct{ Key, Note string }

func (j noteJob) Handle(ctx context.Context) error {
	ran.Lock()
	defer ran.Unlock()
	if ran.notes == nil {
		ran.notes = map[string][]string{}
	}
	ran.notes[j.Key] = append(ran.notes[j.Key], j.Note)

	return nil
}

func noted(key string) []string {
	ran.Lock()
	defer ran.Unlock()

	return slices.Clone(ran.notes[key])
}

func TestTheWorkerRunsTheJobsOnARedisQueue(t *testing.T) {
	cfg := testConfig(t)
	cfg.Queue.Default = "redis"
	redisQueue := cfg.Queue.Connections["redis"]
	redisQueue.Queue = "app:" + time.Now().Format(time.RFC3339Nano)
	cfg.Queue.Connections["redis"] = redisQueue
	client := laraveltest.New(t, laravel.Options{Config: cfg, Jobs: []any{noteJob{}}})
	q := queue.From(client.Context())

	key := t.Name()
	if _, err := q.Bulk(t.Context(), noteJob{Key: key, Note: "a"}, noteJob{Key: key, Note: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Delay(time.Hour).Dispatch(t.Context(), noteJob{Key: key, Note: "later"}); err != nil {
		t.Fatal(err)
	}
	sizes, ok, err := q.Sizes(t.Context(), "redis", redisQueue.Queue)
	if err != nil || !ok || sizes.Pending != 2 || sizes.Delayed != 1 || sizes.OldestPending.IsZero() {
		t.Errorf("Sizes returned %+v, %t, %v, want 2 pending, dispatched just now, and 1 delayed", sizes, ok, err)
	}

	client.Command("queue:work --stop-when-empty").AssertSuccessful().
		AssertErrorOutputContains("Processing jobs from `redis:" + redisQueue.Queue + "`.")
	if got := noted(key); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("the worker ran %q, want a and b in order", got)
	}

	client.Command("queue:clear redis").AssertSuccessful().AssertErrorOutputContains("1 job cleared from `redis:" + redisQueue.Queue + "`.")
}

func TestAddingTheSameSettingsAgainKeepsTheClient(t *testing.T) {
	connections := redis.New(config.Redis{})
	t.Cleanup(func() { _ = connections.Close() })
	for _, tc := range []struct {
		name          string
		before, after config.RedisConnection
	}{
		{
			name:   "server",
			before: config.RedisConnection{URL: "redis://127.0.0.1:6379", DB: 3},
			after:  config.RedisConnection{URL: "redis://127.0.0.1:6379", DB: 4},
		},
		{
			name:   "cluster",
			before: config.RedisConnection{Cluster: []string{"redis://127.0.0.1:7000", "redis://127.0.0.1:7001"}},
			after:  config.RedisConnection{Cluster: []string{"redis://127.0.0.1:7000", "redis://127.0.0.1:7001", "redis://127.0.0.1:7002"}},
		},
	} {
		connections.Add(tc.name, tc.before)
		first, err := connections.Client(tc.name)
		if err != nil {
			t.Fatal(err)
		}

		// A request that adds the connection it needs, as each request for
		// a team might, mustn't open another pool each time.
		connections.Add(tc.name, tc.before)
		if again, _ := connections.Client(tc.name); again != first {
			t.Errorf("%s: adding the same settings again replaced the client", tc.name)
		}

		connections.Add(tc.name, tc.after)
		if changed, _ := connections.Client(tc.name); changed == first {
			t.Errorf("%s: adding new settings kept the old client", tc.name)
		}
	}
}

func TestCommandsAreSpansWithTheirServerAndDatabase(t *testing.T) {
	cfg := testConfig(t)
	exporter := tracetest.NewInMemoryExporter()
	client := laraveltest.New(t, laravel.Options{Config: cfg, TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))})
	server, err := url.Parse(os.Getenv("LARAVEL_TEST_REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}

	assertRedisSpans(t, client, "default", exporter, server.Hostname(), server.Port(), strconv.Itoa(defaultDB))
}

func TestClusterCommandsAreSpansWithTheirNode(t *testing.T) {
	cluster := os.Getenv("LARAVEL_TEST_REDIS_CLUSTER_URL")
	if cluster == "" {
		t.Skip("LARAVEL_TEST_REDIS_CLUSTER_URL isn't set")
	}
	cfg := laraveltest.Config()
	cfg.Redis.Connections["cache"] = config.RedisConnection{Cluster: []string{cluster}}
	exporter := tracetest.NewInMemoryExporter()
	client := laraveltest.New(t, laravel.Options{Config: cfg, TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))})
	server, err := url.Parse(cluster)
	if err != nil {
		t.Fatal(err)
	}

	assertRedisSpans(t, client, "cache", exporter, server.Hostname(), server.Port(), "0")
}

// assertRedisSpans runs a SET, a pipeline, and a transaction on the named
// connection inside a request span, and checks that they are spans of their
// own, without the connection's handshake, each naming the server and
// database it ran on.
func assertRedisSpans(t *testing.T, client *laraveltest.Client, connection string, exporter *tracetest.InMemoryExporter, host, port, database string) {
	t.Helper()
	ctx, span := tracing.Start(client.Context(), "request")
	// The first command dials, and go-redis sends HELLO and its other
	// handshake commands on the new connection through the client's hooks.
	c := redis.Connection(ctx, connection)
	if err := c.Set(ctx, "redistest_handshake", "1", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pipelined(ctx, func(pipe goredis.Pipeliner) error { return pipe.Get(ctx, "redistest_handshake").Err() }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TxPipelined(ctx, func(pipe goredis.Pipeliner) error { return pipe.Incr(ctx, "redistest_counter").Err() }); err != nil {
		t.Fatal(err)
	}
	span.End()

	var names []string
	for _, s := range exporter.GetSpans() {
		names = append(names, s.Name)
		if s.Status.Code == codes.Error {
			t.Errorf("the %s span failed with %q, want no failed spans", s.Name, s.Status.Description)
		}
		if s.Name == "request" {
			continue
		}
		attrs := map[string]string{}
		for _, kv := range s.Attributes {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		want := map[string]string{"db.system.name": "redis", "db.operation.name": s.Name, "server.address": host, "server.port": port, "db.namespace": database}
		if !maps.Equal(attrs, want) {
			t.Errorf("the %s span's attributes are %v, want %v", s.Name, attrs, want)
		}
	}
	if !slices.Equal(names, []string{"SET", "PIPELINE", "MULTI", "request"}) {
		t.Errorf("the spans are %q, want SET, PIPELINE, and MULTI inside request", names)
	}
}
