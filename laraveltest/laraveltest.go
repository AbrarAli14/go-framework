// Package laraveltest boots an isolated Laravel application for integration
// and feature tests.
//
// Create a [Client] with [New] to send HTTP requests, run console commands,
// execute jobs and ticks, travel in time, seed databases, and assert on
// database state, storage disks, and reported errors:
//
//	func TestWelcome(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//
//		client.Get("/").AssertOK().AssertSee("Laravel")
//	}
//
// By default, [New] reads .env.testing when present (or .env otherwise) beneath
// the process environment, sets APP_ENV to testing, fills in fast, in-memory
// fallbacks for unset variables, and layers any [Env] options on top. Pass
// options such as [RefreshDatabase], [SeedOnce], [FakeDisk], [Env], [Queue],
// or [Lottery] to customize the test application.
package laraveltest

import (
	"context"
	"log/slog"
	"net/http"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/factory"
	"go.laravel.com/internal/fake"
	"go.laravel.com/lottery"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// Option customizes the [laravel.Options] that [New] uses to build the test
// application, such as [RefreshDatabase] or [FakeDisk]:
//
//	client := laraveltest.New(t, bootstrap.Options(), laraveltest.RefreshDatabase, laraveltest.FakeDisk("public"))
//
// Service fakes (such as queuetest.Fake, mailtest.Fake, or eventtest.Fake) are
// not options; install them on the [Client] returned by [New].
type Option interface {
	// Install modifies options before [New] constructs the application.
	Install(t testing.TB, options *laravel.Options)
}

// OptionFunc adapts a function to an [Option].
type OptionFunc func(t testing.TB, options *laravel.Options)

// Install calls f(t, options).
func (f OptionFunc) Install(t testing.TB, options *laravel.Options) {
	f(t, options)
}

// New builds an isolated application from options and returns a [Client] for
// testing it. Each call creates a fresh application instance, so tests never
// share sessions, caches, clocks, or other state. The application is closed
// automatically via t.Cleanup, and New fails the test if building the
// application returns an error.
//
// When left unset in options, New reads .env.testing (or .env) beneath the
// process environment, sets APP_ENV to testing, fills in fast, in-memory
// fallbacks for unset variables, applies any [Env] options in order, builds
// [laravel.Options.Config] from that environment, and directs logs to
// t.Output() so failing tests include request errors. Each remaining [Option]
// in with is then applied in order.
//
// Every HTTP request waits for background work started during that request to
// finish before returning, so assertions can observe its side effects. If
// background work does not finish within the server's shutdown timeout, the
// test fails.
func New(t testing.TB, options laravel.Options, with ...Option) *Client {
	t.Helper()

	explicitConfig := options.Config != nil
	if options.Logger == nil {
		options.Logger = slog.New(web.LogHandler(slog.NewTextHandler(t.Output(), nil)))
	}
	if options.Env == nil {
		options.Env = testEnv(config.Root())
	} else {
		options.Env = options.Env.With(nil)
	}
	for _, option := range with {
		if env, ok := option.(envOption); ok {
			options.Env = options.Env.With(env.vars)
		}
	}
	if options.Config == nil {
		options.Config = config.FromEnv(options.Env)
	}
	seeds := seedingOf(t, options, with)
	for _, option := range with {
		option.Install(t, &options)
	}
	seededOnce := false
	if seeds != nil {
		seeds.options.Env = options.Env
		seededOnce = refresh(t, &options, seeds, explicitConfig)
	}
	var sessions sessionMiddleware
	options.Middleware = sessions.capture(options.Middleware)
	reported := &reports{}
	options.Errors.Report = reported.around(options.Errors.Report)

	app, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	client := &Client{
		Client:   webtest.New(t, waitingHandler{t, app}),
		t:        t,
		cfg:      app.Config(),
		sessions: sessions,
		app:      app,
		reported: reported,
		faker:    fakerFor(t, app),
	}
	if seeds != nil && seeds.once != nil && !seededOnce {
		client.Seed(seeds.once.names...)
	}

	return client
}

// Client drives an application under test. It embeds [*webtest.Client] for
// HTTP requests and response assertions, and adds helpers for authentication,
// sessions, database assertions, factories, console commands, queued job
// attempts, ticks, storage disks, time travel, and reported errors.
type Client struct {
	*webtest.Client

	t        testing.TB
	cfg      *config.Config
	sessions sessionMiddleware
	app      *laravel.App
	reported *reports
	faker    *factory.Faker
	// contexts change Context's context as they change each request's,
	// such as to log in the user that ActingAs names.
	contexts []func(ctx context.Context) context.Context
}

// Context returns a [context.Context] bound to the application under test for
// calling application code directly, such as a service function or repository:
//
//	posts, err := digest.PopularPosts(client.Context(), user)
//
// Queries executed with this context run inside the client's transaction when
// [RefreshDatabase] is active, and factories use the client's [Client.Faker].
// On a client returned by [Client.ActingAs], the context also carries that
// authenticated user for auth.User. The context is cancelled when the test
// finishes.
func (c *Client) Context() context.Context {
	ctx := fake.WithTest(factory.WithFaker(c.app.Context(c.t.Context()), c.Faker()), c.t)
	for _, change := range c.contexts {
		ctx = change(ctx)
	}

	return ctx
}

// waitingHandler waits for the background work a request starts before it
// returns, so a test's assertions see what the work did.
type waitingHandler struct {
	t   testing.TB
	app *laravel.App
}

func (h waitingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.app.ServeHTTP(w, r)

	timeout := h.app.Config().Server.ShutdownTimeout
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	defer cancel()
	if err := h.app.WaitBackground(ctx); err != nil {
		h.t.Errorf("the request's background work was still running after %s", timeout)
	}
}

// Env overlays environment variables onto the test application's environment,
// replacing any values read from .env, .env.testing, the process environment,
// or an earlier Env option:
//
//	client := tests.New(t, laraveltest.Env(map[string]string{
//		"APP_DEBUG":        "false",
//		"BILLING_CURRENCY": "eur",
//	}))
//
// Variables set with Env configure Laravel itself (unless options.Config is
// supplied directly) as well as your application's services and packages. Set a
// variable to "" to clear a value inherited from .env or an earlier option.
func Env(vars map[string]string) Option {
	return envOption{vars: vars}
}

type envOption struct {
	vars map[string]string
}

// Install does nothing: New merges Env options in order before building
// options.Config so every option and subsystem sees the final environment.
func (envOption) Install(testing.TB, *laravel.Options) {}

var testFallbacks = map[string]string{
	"APP_DEBUG":            "true",
	"BCRYPT_ROUNDS":        "4",
	"BROADCAST_CONNECTION": "discard",
	"CACHE_STORE":          "memory",
	"FEATURE_STORE":        "memory",
	"INERTIA_SSR":          "false",
	"MAIL_MAILER":          "log",
	"OTEL_SDK_DISABLED":    "true",
	"QUEUE_CONNECTION":     "sync",
	"SESSION_DRIVER":       "memory",
	"SMS_SENDER":           "log",
	"WORKFLOW_STORE":       "memory",
}

func testEnv(root string) *config.Env {
	env := config.ReadTestingEnv(root)
	overrides := map[string]string{
		"APP_ENV": string(config.Testing),
	}
	if _, ok := env.Lookup("APP_KEY"); !ok {
		overrides["APP_KEY"] = crypt.GenerateKey(crypt.AES256CBC)
	}
	for name, value := range testFallbacks {
		if _, ok := env.Lookup(name); !ok {
			overrides[name] = value
		}
	}

	return env.With(overrides)
}

// Queue sets the default queue connection to name instead of sync, so
// dispatched jobs wait in that queue until a worker processes them:
//
//	client := laraveltest.New(t, bootstrap.Options(), laraveltest.RefreshDatabase, laraveltest.Queue("database"))
//
// Queue applies after [laravel.Options.Configure], so it replaces a default
// that Configure sets. Queue fails the test if name is not a configured queue
// connection.
func Queue(name string) Option {
	return OptionFunc(func(t testing.TB, options *laravel.Options) {
		configureLast(options, func(cfg *config.Config) {
			cfg.Queue.Default = name
		})
	})
}

// configureLast runs change on the application's configuration after
// [laravel.Options.Configure], so an option changes the configuration that
// the application starts with.
func configureLast(options *laravel.Options, change func(cfg *config.Config)) {
	configure := options.Configure
	options.Configure = func(cfg *config.Config, env *config.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		change(cfg)
	}
}

// Lottery replaces random lottery outcomes with results for the test
// application, including the draw that prunes expired sessions:
//
//	client := laraveltest.New(t, bootstrap.Options(), laraveltest.Lottery(lottery.AlwaysWin))
//
// Each test application holds its own results, so parallel tests never affect
// each other's lottery draws.
func Lottery(results lottery.Results) Option {
	return OptionFunc(func(t testing.TB, options *laravel.Options) {
		options.Lottery = results
	})
}

// Config returns a standalone [*config.Config] tailored for tests, without
// reading process environment variables or .env files: the environment is
// testing, debug mode is enabled, a fresh encryption key is generated, sessions
// and feature flags use in-memory stores, and bcrypt uses its lowest cost (4
// rounds) so password hashing stays fast.
//
// Most application tests leave [laravel.Options.Config] nil so [New] builds the
// configuration from .env.testing or .env plus any [Env] options. Use Config
// when a test builds a [*config.Config] directly:
//
//	options := bootstrap.Options()
//	options.Config = laraveltest.Config()
//	options.Config.App.Name = "Bookings"
//
//	client := laraveltest.New(t, options)
func Config() *config.Config {
	return config.FromEnv(config.NewEnv(map[string]string{
		"APP_ENV":        string(config.Testing),
		"APP_DEBUG":      "true",
		"APP_KEY":        crypt.GenerateKey(crypt.AES256CBC),
		"SESSION_DRIVER": "memory",
		"FEATURE_STORE":  "memory",
		"BCRYPT_ROUNDS":  "4",
	}))
}
