package laravel

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.laravel.com/auth/social"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/feature"
	"go.laravel.com/internal/views"
	"go.laravel.com/mail"
	"go.laravel.com/notification"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/search"
	"go.laravel.com/session"
	"go.laravel.com/slack"
	"go.laravel.com/web"
	"go.laravel.com/workflow"
)

// Package extends a Laravel application with routes, middleware, assets,
// views, migrations, commands, and other components. Install packages by
// listing them in [Options.Packages]:
//
//	laravel.Options{
//		Packages: []laravel.Package{inspire.New()},
//	}
type Package interface {
	// Register registers the package's components on app. The application's
	// [config.Config] is final by the time Register runs, so you can read it
	// from [Registrar.Config] and read package-specific variables from
	// [Registrar.Env]. Returning an error prevents [New] from starting the
	// application.
	//
	// Laravel may call Register more than once on the same Package value (for
	// example, when [Migrations] collects migrations before [New] builds the
	// application), so Register must produce the same registrations each time.
	Register(app *Registrar) error
}

// Registrar collects the routes, middleware, views, migrations, commands, and
// services that a [Package] registers during [Package.Register]. Each method
// corresponds to a field on [Options], and the application's own options apply
// after all packages so the application always takes precedence.
type Registrar struct {
	env *config.Env
	cfg *config.Config

	web, api, bare []func(route *routing.Router, cfg *config.Config)
	middleware     []func(m *Middleware)
	migrations     []db.Migration
	seeders        []Seeder
	assets         map[string]fs.FS
	views          map[string]fs.FS
	commands       []Command
	channels       []func(channel *routing.Channels)
	features       []feature.Definition

	listeners        []Listener
	mailers          map[string]mail.Transport
	searchEngines    map[string]search.Engine
	jobs             []any
	queueConnections map[string]queue.Connection

	notificationChannels []notification.Channel
	slackActions         []slack.Action
	ticks                []Tick
	schedules            []func(ctx context.Context, s *schedule.Schedule)
	services             []any

	cacheStores   map[string]cache.Store
	sessionStores map[string]session.Store
	featureStores map[string]feature.Store
	logHandlers   []func(next slog.Handler) slog.Handler
	viewFuncs     []func(ctx context.Context) template.FuncMap
	errorHandlers []web.Errors

	workflows      []any
	workflowStores map[string]workflow.Store

	socialProviders map[social.Provider]social.OAuth2

	// app is true while Options.Register runs, allowing the application to
	// override registrations from packages or built-in defaults.
	app bool
	// problems are the mistakes found while the current package
	// registers, such as a namespace another package has.
	problems []error
	// ownServices is where the current package's services start in services.
	ownServices int
}

// Env returns the [config.Env] that the package reads its own settings from,
// combining the process environment and .env file (or [Options.Env] when set).
// Any invalid variable read from Env causes [New] to return an error.
func (r *Registrar) Env() *config.Env {
	return r.env
}

// Config returns the application's final [config.Config].
func (r *Registrar) Config() *config.Config {
	return r.cfg
}

// Web registers browser routes alongside [Routes.Web], running with the web
// middleware stack.
func (r *Registrar) Web(routes func(route *routing.Router, cfg *config.Config)) {
	if routes != nil {
		r.web = append(r.web, routes)
	}
}

// API registers stateless routes under [Routes.APIPrefix] alongside
// [Routes.API], running with the API middleware stack.
func (r *Registrar) API(routes func(route *routing.Router, cfg *config.Config)) {
	if routes != nil {
		r.api = append(r.api, routes)
	}
}

// Bare registers routes with no URL prefix and without the web or API
// middleware stacks alongside [Routes.Bare], such as webhooks that do not use
// sessions or CSRF tokens.
func (r *Registrar) Bare(routes func(route *routing.Router, cfg *config.Config)) {
	if routes != nil {
		r.bare = append(r.bare, routes)
	}
}

// Middleware customizes the application's [Middleware] stacks before
// [Options.Middleware] runs, allowing the application to adjust or remove
// middleware a package adds.
func (r *Registrar) Middleware(change func(m *Middleware)) {
	if change != nil {
		r.middleware = append(r.middleware, change)
	}
}

// Migrations registers database migrations that the migrate commands run
// alongside [Options.Migrations] in name order.
func (r *Registrar) Migrations(migrations ...db.Migration) {
	r.migrations = append(r.migrations, migrations...)
}

// Seeders registers database seeders that db:seed runs in order before
// [Options.Seeders]. An application seeder with the same name replaces the
// package's seeder.
func (r *Registrar) Seeders(seeders ...Seeder) {
	r.seeders = append(r.seeders, seeders...)
}

// Channels registers authorization callbacks for the package's private and
// presence broadcast channels alongside [Routes.Channels]. Package patterns
// match before the application's, so prefix them with your package name, such
// as billing.invoices.{invoice}. Leave [routing.Channels.Via] to the
// application, since it selects the broadcast connection for all channels.
func (r *Registrar) Channels(channels func(channel *routing.Channels)) {
	if channels != nil {
		r.channels = append(r.channels, channels)
	}
}

// Features registers the package's feature flag definitions alongside
// [Options.Features] so feature:purge --except-defined preserves them.
func (r *Registrar) Features(flags ...feature.Definition) {
	r.features = append(r.features, flags...)
}

// Assets mounts static files from files (such as stylesheets and scripts) at
// /vendor/<namespace>/. Views reference them with view.VendorAsset (for
// example, view.VendorAsset(ctx, "inspire", "inspire.css")), and an
// application can override any file by placing its own copy in
// public/vendor/<namespace>/.
func (r *Registrar) Assets(namespace string, files fs.FS) {
	r.namespace("assets", r.assets, namespace, files)
}

// Views registers html/template files from files (such as an embed.FS) under
// namespace. Templates render with the namespace prefix, such as
// web.View("inspire::quote", data), and an application can override any view
// in resources/views/vendor/<namespace>/. Using a reserved Laravel namespace
// causes [New] to return an error.
func (r *Registrar) Views(namespace string, files fs.FS) {
	if _, laravel := views.Namespaces()[namespace]; laravel {
		r.problems = append(r.problems, fmt.Errorf("the views namespace %s is Laravel's: give the package's views a namespace of its own", namespace))
		return
	}
	r.namespace("views", r.views, namespace, files)
}

// Commands registers CLI [Command] implementations alongside
// [Options.Commands]. An application command with the same name replaces the
// package's command.
func (r *Registrar) Commands(commands ...Command) {
	r.commands = append(r.commands, commands...)
}

// Listeners registers event [Listener] values that run before the
// application's own listeners in [Options.Listeners] for the same events.
func (r *Registrar) Listeners(listeners ...Listener) {
	r.listeners = append(r.listeners, listeners...)
}

// Mailer registers a named [mail.Transport] that MAIL_MAILER can select. A
// mailer with the same name in [Options.Mailers] replaces the package's
// mailer. Passing an empty name, a nil transport, or a name already taken by
// another package causes [New] to return an error.
func (r *Registrar) Mailer(name string, transport mail.Transport) {
	switch {
	case name == "":
		r.problems = append(r.problems, errors.New("the mailer has no name: give it a name, such as postmark"))
	case transport == nil:
		r.problems = append(r.problems, fmt.Errorf("the mailer %s has no transport: give it a mail.Transport value", name))
	case !r.app && r.mailers[name] != nil:
		r.problems = append(r.problems, fmt.Errorf("the mailer %s is already taken by another package", name))
	default:
		if r.mailers == nil {
			r.mailers = map[string]mail.Transport{}
		}
		r.mailers[name] = transport
	}
}

// SearchEngine registers a named [search.Engine] that SEARCH_ENGINE can
// select. An engine with the same name in [Options.SearchEngines] replaces
// the package's engine. Passing an empty name, a nil engine, or a name
// already taken by another package causes [New] to return an error.
func (r *Registrar) SearchEngine(name string, engine search.Engine) {
	switch {
	case name == "":
		r.problems = append(r.problems, errors.New("the search engine has no name: give it a name, such as algolia"))
	case engine == nil:
		r.problems = append(r.problems, fmt.Errorf("the search engine %s is nil: give it a search.Engine value", name))
	case !r.app && r.searchEngines[name] != nil:
		r.problems = append(r.problems, fmt.Errorf("the search engine %s is already taken by another package", name))
	default:
		if r.searchEngines == nil {
			r.searchEngines = map[string]search.Engine{}
		}
		r.searchEngines[name] = engine
	}
}

// SocialProvider adds an [social.OAuth2] login provider under name, such as
// gitlab, that [social.Redirect] and [social.User] accept. A provider with the
// same name in [Options.SocialProviders] replaces the package's provider.
// Passing a provider without a User function, an empty name, the name of one
// of Laravel's providers (google, github, or microsoft), or a name already
// taken by another package causes [New] to return an error.
func (r *Registrar) SocialProvider(name social.Provider, provider social.OAuth2) {
	switch {
	case name == "" || (!r.app && (name == social.Google || name == social.GitHub || name == social.Microsoft)):
		r.problems = append(r.problems, fmt.Errorf("the social provider name %q is Laravel's: give the package's provider a name of its own", name))
	case provider.User == nil:
		r.problems = append(r.problems, fmt.Errorf("the social provider %s has no User function: set User, such as to social.UserInfo with the provider's user info URL", name))
	case !r.app && r.socialProviders[name].User != nil:
		r.problems = append(r.problems, fmt.Errorf("the social provider %s is already taken by another package", name))
	default:
		if r.socialProviders == nil {
			r.socialProviders = map[social.Provider]social.OAuth2{}
		}
		r.socialProviders[name] = provider
	}
}

// Jobs registers the package's queued job and callback types alongside
// [Options.Jobs].
func (r *Registrar) Jobs(jobs ...any) {
	r.jobs = append(r.jobs, jobs...)
}

// Services registers the package's services value so the package's jobs,
// handlers, and application code can retrieve it with [ServicesOf]. Register a
// single value of a package-owned type:
//
//	func (q *Quotes) Register(app *laravel.Registrar) error {
//		app.Services(q)
//		app.Jobs(SendDailyQuote{})
//
//		return nil
//	}
//
//	// From returns the Quotes installed on ctx's application.
//	func From(ctx context.Context) *Quotes {
//		return laravel.ServicesOf[*Quotes](ctx)
//	}
//
// Passing nil or registering two services of the same type causes [New] to
// return an error.
func (r *Registrar) Services(services any) {
	sameType := func(other any) bool { return reflect.TypeOf(other) == reflect.TypeOf(services) }
	switch {
	case services == nil:
		r.problems = append(r.problems, errors.New("Services is given nil: give it the package's own value, such as the one its constructor returns"))
	case r.app:
		r.services = append(r.services, services)
	case slices.ContainsFunc(r.services[:r.ownServices], sameType):
		r.problems = append(r.problems, fmt.Errorf("its services are a %T, as another package's are: give them a type of the package's own", services))
	case slices.ContainsFunc(r.services[r.ownServices:], sameType):
		r.problems = append(r.problems, fmt.Errorf("registers %T in Services more than once: register each service type once", services))
	default:
		r.services = append(r.services, services)
	}
}

// QueueConnection registers a named [queue.Connection] backed by the package's
// queue driver. A connection with the same name in [Options.QueueConnections]
// replaces the package's connection. Passing an empty name, a connection
// without a driver, or a name already taken by another package causes [New] to
// return an error.
func (r *Registrar) QueueConnection(name string, connection queue.Connection) {
	_, taken := r.queueConnections[name]
	switch {
	case name == "":
		r.problems = append(r.problems, errors.New("the queue connection has no name: give it a name, such as cloudflare"))
	case connection.Driver == nil:
		r.problems = append(r.problems, fmt.Errorf("the queue connection %s has no driver: set Connection.Driver", name))
	case !r.app && taken:
		r.problems = append(r.problems, fmt.Errorf("the queue connection %s is already taken by another package", name))
	default:
		if r.queueConnections == nil {
			r.queueConnections = map[string]queue.Connection{}
		}
		r.queueConnections[name] = connection
	}
}

// NotificationChannels registers custom notification channels, such as
// Discord, alongside [Options.NotificationChannels]. Build channels with
// [notification.NewChannel].
func (r *Registrar) NotificationChannels(channels ...notification.Channel) {
	r.notificationChannels = append(r.notificationChannels, channels...)
}

// SlackActions registers a zero value of each [slack.Action] type handled by
// the package's Slack buttons and menus alongside [Options.SlackActions].
// Prefix each ActionName with your package name (such as billing.refund),
// because duplicate action names cause [New] to return an error.
func (r *Registrar) SlackActions(actions ...slack.Action) {
	r.slackActions = append(r.slackActions, actions...)
}

// Ticks registers periodic [Tick] tasks that run inside each server process
// alongside [Options.Ticks]. Prefix each tick name with your package name
// (such as flags:refresh), because duplicate tick names cause [New] to return
// an error.
func (r *Registrar) Ticks(ticks ...Tick) {
	r.ticks = append(r.ticks, ticks...)
}

// Schedule registers scheduled tasks that run before [Options.Schedule]:
//
//	app.Schedule(func(ctx context.Context, s *schedule.Schedule) {
//		s.Command("reports:generate").DailyAt("06:00")
//	})
func (r *Registrar) Schedule(define func(ctx context.Context, s *schedule.Schedule)) {
	if define != nil {
		r.schedules = append(r.schedules, define)
	}
}

// CacheStore registers a named [cache.Store] that CACHE_STORE or
// CACHE_FAILOVER_STORES can select. Built-in store names (memory, database,
// redis, failover, and discard) are reserved and cause [New] to return an
// error.
func (r *Registrar) CacheStore(name string, store cache.Store) {
	r.cacheStores = addStore(r, "cache", r.cacheStores, name, store, "memory", "database", "redis", "failover", "discard")
}

// SessionStore registers a named [session.Store] that SESSION_DRIVER can
// select. Built-in driver names (cookie, database, file, memory, and redis)
// are reserved and cause [New] to return an error.
func (r *Registrar) SessionStore(name string, store session.Store) {
	r.sessionStores = addStore(r, "session", r.sessionStores, name, store, "cookie", "database", "file", "memory", "redis")
}

// FeatureStore registers a named [feature.Store] that FEATURE_STORE can
// select. Built-in store names (database and memory) are reserved and cause
// [New] to return an error.
func (r *Registrar) FeatureStore(name string, store feature.Store) {
	r.featureStores = addStore(r, "feature", r.featureStores, name, store, "database", "memory")
}

// addStore adds store to stores under name, unless name is one of
// Laravel's or another package's, or store is nil.
func addStore[S any](r *Registrar, kind string, stores map[string]S, name string, store S, laravel ...string) map[string]S {
	_, taken := stores[name]
	switch {
	case any(store) == nil:
		r.problems = append(r.problems, fmt.Errorf("the %s store %s is nil: give it the store's value", kind, name))
	case name == "" || (!r.app && slices.Contains(laravel, name)):
		r.problems = append(r.problems, fmt.Errorf("the %s store name %q is Laravel's: give the package's store a name of its own", kind, name))
	case !r.app && taken:
		r.problems = append(r.problems, fmt.Errorf("the %s store %s is already taken by another package", kind, name))
	default:
		if stores == nil {
			stores = map[string]S{}
		}
		stores[name] = store
	}

	return stores
}

// storeNames lists Laravel's store names, then the stores packages added,
// for an error about a setting that names none of them, such as "memory,
// database, or vault".
func storeNames[S any](laravel []string, packages map[string]S) string {
	names := slices.Concat(laravel, slices.Sorted(maps.Keys(packages)))
	if len(names) == 1 {
		return names[0]
	}

	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// LogHandler wraps the application's [slog.Handler] so the package can inspect
// or forward log records, such as sending errors to an external tracker. The
// wrap function receives the current handler and returns the outer handler
// that delegates to next:
//
//	app.LogHandler(func(next slog.Handler) slog.Handler {
//		return slog.NewMultiHandler(next, tracker.Handler(slog.LevelError))
//	})
//
// Handlers receive the context passed to each log call, so [web.RequestID]
// returns the active request ID. Packages registered later wrap earlier ones,
// and [Options.LogHandler] wraps all packages.
func (r *Registrar) LogHandler(wrap func(next slog.Handler) slog.Handler) {
	if wrap != nil {
		r.logHandlers = append(r.logHandlers, wrap)
	}
}

// Errors customizes error reporting and rendering alongside [Options.Errors],
// for example to keep sensitive fields out of old input or render a custom
// error response:
//
//	app.Errors(web.Errors{
//		Ignore:    func(err error) bool { return errors.Is(err, ErrCardDeclined) },
//		DontFlash: []string{"card.number", "card.cvc"},
//	})
//
// The application's own [Options.Errors] takes precedence over packages: its
// Render runs first and falls back to packages when it returns nil, while its
// Respond runs last on the response returned by packages. Every Report hook
// runs, any matching Ignore suppresses reporting, and every DontFlash field is
// excluded from old input.
func (r *Registrar) Errors(errs web.Errors) {
	r.errorHandlers = append(r.errorHandlers, errs)
}

// ViewFuncs registers template functions available in every view alongside
// [Options.ViewFuncs]. The closure receives a context that carries each
// render's scope when the returned functions are called; read from ctx inside
// the returned functions rather than before returning the map, because Laravel
// also invokes the closure at startup with an empty context to discover
// function names. Functions with the same name as built-in functions replace
// them, and functions in [Options.ViewFuncs] override package functions.
func (r *Registrar) ViewFuncs(funcs func(ctx context.Context) template.FuncMap) {
	if funcs != nil {
		r.viewFuncs = append(r.viewFuncs, funcs)
	}
}

// errors returns the application's error handling, after the packages'.
func (r *Registrar) errors(own web.Errors) web.Errors {
	all := append(slices.Clone(r.errorHandlers), own)
	if len(all) == 1 {
		return own
	}

	combined := web.Errors{
		Ignore: func(err error) bool {
			return slices.ContainsFunc(all, func(e web.Errors) bool { return e.Ignore != nil && e.Ignore(err) })
		},
		Report: func(ctx context.Context, err error) {
			for _, e := range all {
				if e.Report != nil {
					e.Report(ctx, err)
				}
			}
		},
		// Render asks the application first, then packages in reverse order.
		Render: func(req *web.Request, err error) *web.Response {
			for _, e := range slices.Backward(all) {
				if e.Render != nil {
					if res := e.Render(req, err); res != nil {
						return res
					}
				}
			}

			return nil
		},
		Respond: func(req *web.Request, res *web.Response, err error) *web.Response {
			for _, e := range all {
				if e.Respond != nil {
					if adjusted := e.Respond(req, res, err); adjusted != nil {
						res = adjusted
					}
				}
			}

			return res
		},
	}
	for _, e := range all {
		combined.DontFlash = append(combined.DontFlash, e.DontFlash...)
	}

	return combined
}

// logger returns logger, with its handler wrapped by the packages' log
// handlers.
func (r *Registrar) logger(logger *slog.Logger) *slog.Logger {
	if len(r.logHandlers) == 0 {
		return logger
	}
	handler := logger.Handler()
	for _, wrap := range r.logHandlers {
		handler = wrap(handler)
	}

	return slog.New(handler)
}

func (r *Registrar) namespace(kind string, into map[string]fs.FS, namespace string, files fs.FS) {
	switch {
	case namespace == "" || strings.ContainsAny(namespace, "/:."):
		r.problems = append(r.problems, fmt.Errorf("the %s namespace %q isn't a name: use letters, digits, dashes, and underscores", kind, namespace))
	case files == nil:
		r.problems = append(r.problems, fmt.Errorf("the %s namespace %s has no files: give it an fs.FS, such as an embed.FS", kind, namespace))
	case into[namespace] != nil:
		r.problems = append(r.problems, fmt.Errorf("the %s namespace %s is already taken by another package", kind, namespace))
	default:
		into[namespace] = files
	}
}

// register runs each package's Register in order, followed by appRegister when
// set. The error names each package (or Options.Register) that failed.
func register(packages []Package, appRegister func(*Registrar) error, env *config.Env, cfg *config.Config) (*Registrar, error) {
	registrar := &Registrar{
		env:    env,
		cfg:    cfg,
		assets: map[string]fs.FS{},
		views:  map[string]fs.FS{},
	}

	var errs []error
	run := func(name string, register func(*Registrar) error) {
		registrar.problems, registrar.ownServices = nil, len(registrar.services)
		if err := register(registrar); err != nil {
			registrar.problems = append(registrar.problems, err)
		}
		for _, problem := range registrar.problems {
			errs = append(errs, fmt.Errorf("laravel: %s: %w", name, problem))
		}
	}
	for i, pkg := range packages {
		if pkg == nil || reflect.ValueOf(pkg).Kind() == reflect.Pointer && reflect.ValueOf(pkg).IsNil() {
			errs = append(errs, fmt.Errorf("laravel: Options.Packages[%d] is nil: list the value that the package's constructor returns, such as inspire.New()", i))
			continue
		}
		run(fmt.Sprintf("the package %T", pkg), pkg.Register)
	}
	if appRegister != nil {
		registrar.app = true
		run("Options.Register", appRegister)
	}

	return registrar, errors.Join(errs...)
}
