package laravel

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"go.laravel.com/broadcast"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/feature"
	"go.laravel.com/hash"
	"go.laravel.com/httpclient"
	"go.laravel.com/internal/scope"
	"go.laravel.com/lottery"
	"go.laravel.com/mail"
	"go.laravel.com/notification"
	"go.laravel.com/process"
	"go.laravel.com/queue"
	"go.laravel.com/redis"
	"go.laravel.com/slack"
	"go.laravel.com/sms"
	"go.laravel.com/storage"
	"go.laravel.com/urls"
	"go.laravel.com/validation/rule"
	"go.laravel.com/vite"
	"go.laravel.com/web"
)

// scope returns the application scope for one unit of work, with fresh
// feature flag and cache memoization.
func (a *App) scope() *appScope {
	return &appScope{app: a}
}

// requestContext attaches the request-aware application scope, write tracking,
// and broadcast socket ID to an incoming HTTP request's context.
func (a *App) requestContext(r *web.Request) context.Context {
	ctx := db.TrackWrites(r.Context())
	ctx = scope.With(ctx, &requestScope{
		appScope: appScope{app: a},
		root:     r.Root(),
		request:  r,
	})
	if vals := r.Header["X-Socket-Id"]; len(vals) > 0 && vals[0] != "" {
		ctx = broadcast.WithRequestSocket(ctx, vals[0])
	}

	return ctx
}

// connection returns the named [*db.DB] from a.connections. It panics if no
// connection with that name is configured.
func (a *App) connection(name string) *db.DB {
	if conn, ok := a.connections[name]; ok {
		return conn
	}
	if len(a.connections) == 0 {
		panic(fmt.Sprintf("laravel: the application has no database connection named %q: add it to config.Database.Connections", name))
	}

	panic(fmt.Sprintf("laravel: the application has no database connection named %q: its connections are %s", name, strings.Join(slices.Sorted(maps.Keys(a.connections)), ", ")))
}

// appScope is what a context carries for the framework's packages to read,
// each through an interface of its own.
type appScope struct {
	app          *App
	featuresOnce sync.Once
	features     *feature.Features
	memos        cache.Memos
}

func (a *appScope) Config() *config.Config {
	return a.app.kernel.Config
}

func (a *appScope) Clock() *scope.Clock {
	return &a.app.clock
}

func (a *appScope) Users(user reflect.Type) (any, bool) {
	users, ok := a.app.users[user]

	return users, ok
}

func (a *appScope) Services() []any {
	return a.app.services
}

func (a *appScope) Cache() *cache.Cache {
	return a.app.cache
}

func (a *appScope) CacheMemos() *cache.Memos {
	return &a.memos
}

func (a *appScope) NamedCache(name string) (*cache.Cache, error) {
	return a.app.namedCache(name)
}

func (a *appScope) Lottery() lottery.Results {
	return a.app.lottery
}

func (a *appScope) PasswordRule() rule.PasswordRule {
	return a.app.passwordRule
}

func (a *appScope) Redis() *redis.Connections {
	return a.app.redis
}

func (a *appScope) Features() *feature.Features {
	a.featuresOnce.Do(func() {
		a.features = a.app.features.Fresh()
	})

	return a.features
}

func (a *appScope) DB() *db.DB {
	return a.app.db
}

func (a *appScope) Connection(name string) *db.DB {
	return a.app.connection(name)
}

func (a *appScope) Events() *event.Dispatcher {
	return a.app.events
}

func (a *appScope) HTTP() *httpclient.Client {
	return a.app.http
}

func (a *appScope) Process() *process.Runner {
	return a.app.process
}

func (a *appScope) Hasher() hash.Hasher {
	return hash.Hasher{Rounds: a.app.kernel.Config.Hashing.Rounds}
}

func (a *appScope) Encrypter() (*crypt.Encrypter, error) {
	return a.app.encrypter()
}

func (a *appScope) Vite() *vite.Vite {
	return a.app.vite
}

func (a *appScope) Views() web.Views {
	return a.app.kernel.Views
}

func (a *appScope) AssetHash(namespace, name string) (string, bool) {
	return a.app.router.AssetHash(namespace, name)
}

// URLs returns a generator for URLs on APP_URL.
func (a *appScope) URLs() *urls.Generator {
	return a.app.urls
}

// Storage returns the application's default disk, whose local disks' URLs
// start at APP_URL.
func (a *appScope) Storage() *storage.Disk {
	return a.app.storage.WithURLs(a.URLs())
}

func (a *appScope) Mailer() *mail.Mailer {
	return a.app.mailer
}

func (a *appScope) Slack() *slack.Bot {
	return a.app.slack
}

func (a *appScope) SMS() *sms.Texter {
	return a.app.sms
}

func (a *appScope) Queue() *queue.Queue {
	return a.app.queue
}

func (a *appScope) Broadcast() *broadcast.Broadcaster {
	return a.app.broadcast
}

func (a *appScope) Notifier() *notification.Notifier {
	return a.app.notifier
}

func (a *appScope) Background(ctx context.Context, work func(ctx context.Context) error) {
	a.app.runBackground(ctx, work, func(ctx context.Context, err error) { a.ReportFailure(ctx, err) })
}

// Logger returns the application's logger, which a test points at the test's
// own output.
func (a *appScope) Logger() *slog.Logger {
	return a.app.kernel.Logger
}

// Report reports err as a server error that a handler returned is, for code
// outside a request, such as a job or a command.
func (a *appScope) Report(ctx context.Context, err error) {
	a.app.kernel.Report(ctx, err)
}

// ReportFailure reports err as Report does, as the error that failed the work
// ctx runs, such as a job, a scheduled task, or a command, rather than one the
// application reported itself.
func (a *appScope) ReportFailure(ctx context.Context, err error, attrs ...any) {
	a.app.kernel.Report(ctx, err, attrs...)
}

// requestScope is the application scope in a request's context, whose URLs
// start at root, the scheme and host the request arrived at.
type requestScope struct {
	appScope
	root    string
	request *web.Request
}

func (a *requestScope) URLs() *urls.Generator {
	return a.app.urls.WithRoot(a.root)
}

func (a *requestScope) Storage() *storage.Disk {
	return a.app.storage.WithURLs(a.URLs())
}

func (a *requestScope) Background(ctx context.Context, work func(ctx context.Context) error) {
	a.app.runBackground(ctx, work, func(ctx context.Context, err error) { a.ReportFailure(ctx, err) })
}

// Report reports err as r.Report does, for code that has the request's context
// but not the request.
func (a *requestScope) Report(ctx context.Context, err error) {
	a.app.kernel.Report(a.request.WithContext(ctx), err)
}

// ReportFailure reports err as appScope.ReportFailure does, during the request.
func (a *requestScope) ReportFailure(ctx context.Context, err error, attrs ...any) {
	a.app.kernel.Report(a.request.WithContext(ctx), err, attrs...)
}
