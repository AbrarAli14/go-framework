package laravel

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func show(*web.Request) *web.Response {
	return web.Text("shown")
}

// application returns an application with two routes, rooted at dir.
func application(t *testing.T, dir string, change func(cfg *config.Config)) *App {
	t.Helper()

	t.Chdir(dir)
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	if change != nil {
		change(cfg)
	}

	app, err := New(Options{
		Config: cfg,
		Routes: Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/users/{user}", show).Name("users.show")
			},
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/orders", show)
			},
			Health: "/up",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return app
}

func withoutKey(cfg *config.Config) { cfg.App.Key = "" }

// runCommand runs a command and returns what it wrote to each stream.
func runCommand(t *testing.T, app *App, args ...string) (stdout, stderr string, err error) {
	t.Helper()

	var out, errs bytes.Buffer
	err = app.run(t.Context(), "app", args, console.New(nil, &out, &errs))

	return out.String(), errs.String(), err
}

func TestRouteListPrintsATable(t *testing.T) {
	stdout, _, err := runCommand(t, application(t, t.TempDir(), nil), "route:list")
	if err != nil {
		t.Fatal(err)
	}

	want := "" +
		"Method    URI                                   Name            Handler\n" +
		"GET|HEAD  /up                                                   health check\n" +
		"GET|HEAD  /users/{user}                         users.show      go.laravel.com.show\n" +
		"POST      /api/orders                                           go.laravel.com.show\n" +
		"ANY       /api/{fallback...}                                    go.laravel.com.notFound\n" +
		"ANY       /storage/private/local/{fallback...}  storage.local   go.laravel.com.mountedDisk.serve\n" +
		"ANY       /storage/{fallback...}                storage.public  go.laravel.com.mountedDisk.serve\n"
	if stdout != want {
		t.Errorf("route:list printed:\n%s\nwant:\n%s", stdout, want)
	}
}

func TestRouteListFiltersAndPrintsJSON(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	stdout, _, err := runCommand(t, app, "route:list", "--json", "--path=/api/")
	if err != nil {
		t.Fatal(err)
	}

	want := `[{"domain":"","methods":["POST"],"uri":"/api/orders","name":"","handler":"go.laravel.com.show","middleware":[]},` +
		`{"domain":"","methods":[],"uri":"/api/{fallback...}","name":"","handler":"go.laravel.com.notFound","middleware":[]}]` + "\n"
	if stdout != want {
		t.Errorf("route:list --json printed %s, want %s", stdout, want)
	}

	stdout, stderr, err := runCommand(t, app, "route:list", "--path=missing")
	if err != nil || stdout != "" || stderr != "No routes found.\n" {
		t.Errorf("an empty list printed %q and %q with error %v", stdout, stderr, err)
	}

	stdout, _, err = runCommand(t, app, "route:list", "--json", "--path=missing")
	if err != nil || stdout != "[]\n" {
		t.Errorf("an empty JSON list printed %q with error %v", stdout, err)
	}
}

func TestRouteListShowsEachRoutesMiddleware(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	stdout, _, err := runCommand(t, app, "route:list", "--middleware", "--name=users")
	if err != nil {
		t.Fatal(err)
	}

	want := "" +
		"Method    URI            Name        Handler\n" +
		"GET|HEAD  /users/{user}  users.show  go.laravel.com.show\n" +
		"                                     ⇂ middleware.EncryptCookies\n" +
		"                                     ⇂ middleware.StartSession\n" +
		"                                     ⇂ middleware.ValidateCSRFToken\n"
	if stdout != want {
		t.Errorf("route:list --middleware printed:\n%s\nwant:\n%s", stdout, want)
	}

	stdout, _, err = runCommand(t, app, "route:list", "--json", "--name=users")
	want = `"middleware":["go.laravel.com/middleware.EncryptCookies",` +
		`"go.laravel.com/middleware.StartSession","go.laravel.com/middleware.ValidateCSRFToken"]`
	if err != nil || !strings.Contains(stdout, want) {
		t.Errorf("route:list --json printed %s with error %v, want it to contain %s", stdout, err, want)
	}
}

// gate is a generic middleware, whose name names its type argument's
// package.
type gate[T any] struct{}

func (gate[T]) Handle(r *web.Request, next web.Next) *web.Response { return next(r) }

func TestRouteListNamesGenericMiddlewareByTheirLastElements(t *testing.T) {
	app, err := New(Options{
		Config: config.Default(),
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(gate[config.Config]{}).Get("/orders", show)
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runCommand(t, app, "route:list", "-v", "--path=/api/orders")
	if err != nil {
		t.Fatal(err)
	}
	if want := "⇂ go.laravel.com.gate[config.Config]\n"; !strings.HasSuffix(stdout, want) {
		t.Errorf("route:list -v printed:\n%s\nwant it to end with %q", stdout, want)
	}
}

func TestRouteListFiltersByMethodAndName(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--method=post"}, "/api/orders,/api/{fallback...},/storage/private/local/{fallback...},/storage/{fallback...}"},
		{[]string{"--method=HEAD"}, "/up,/users/{user},/api/{fallback...},/storage/private/local/{fallback...},/storage/{fallback...}"},
		{[]string{"--name=users"}, "/users/{user}"},
		{[]string{"--name=users", "--method=POST"}, ""},
		{[]string{"--handler=notFound"}, "/api/{fallback...}"},
		{[]string{"-name", "users"}, "/users/{user}"},
		{[]string{"-method=post"}, "/api/orders,/api/{fallback...},/storage/private/local/{fallback...},/storage/{fallback...}"},
	} {
		stdout, _, err := runCommand(t, app, append([]string{"route:list", "--json"}, test.args...)...)
		if err != nil {
			t.Fatal(err)
		}

		var rows []struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
			t.Fatal(err)
		}
		uris := make([]string, len(rows))
		for i, row := range rows {
			uris[i] = row.URI
		}
		if got := strings.Join(uris, ","); got != test.want {
			t.Errorf("route:list %v listed %q, want %q", test.args, got, test.want)
		}
	}
}

func TestKeyGenerateSetsTheKeyInDotEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		example string
		want    func(key string) string
	}{
		{
			name: "replacing an empty key",
			env:  "APP_NAME=Laravel\nAPP_KEY=\nAPP_ENV=local\n",
			want: func(key string) string { return "APP_NAME=Laravel\nAPP_KEY=" + key + "\nAPP_ENV=local\n" },
		},
		{
			name: "adding the line",
			env:  "APP_NAME=Laravel",
			want: func(key string) string { return "APP_NAME=Laravel\nAPP_KEY=" + key + "\n" },
		},
		{
			name:    "starting from .env.example",
			example: "APP_KEY=\nMY_APP_KEY=kept\n",
			want:    func(key string) string { return "APP_KEY=" + key + "\nMY_APP_KEY=kept\n" },
		},
		{
			name: "with no file",
			want: func(key string) string { return "APP_KEY=" + key + "\n" },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.env != "" {
				writeFile(t, filepath.Join(dir, ".env"), test.env)
			}
			if test.example != "" {
				writeFile(t, filepath.Join(dir, ".env.example"), test.example)
			}

			stdout, stderr, err := runCommand(t, application(t, dir, withoutKey), "key:generate")
			if err != nil || stdout != "" || stderr != "Application key set.\n" {
				t.Fatalf("key:generate printed %q and %q with error %v", stdout, stderr, err)
			}

			key := config.FromEnv(config.ReadEnv(dir)).App.Key
			if _, err := crypt.New(key, crypt.AES256CBC); err != nil {
				t.Errorf("the key in .env doesn't work: %v", err)
			}

			contents, _ := os.ReadFile(filepath.Join(dir, ".env"))
			if want := test.want(key); string(contents) != want {
				t.Errorf(".env is %q, want %q", contents, want)
			}
		})
	}
}

func TestKeyGenerateWritesTheDotEnvTheApplicationReads(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".env"), "APP_BASE_PATH=deploy\n")
	if err := os.Mkdir(filepath.Join(dir, "deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	app, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCommand(t, app, "key:generate"); err != nil {
		t.Fatal(err)
	}

	app, err = New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if config.From(app.Context(t.Context())).App.Key == "" {
		t.Error("the application has no key after key:generate")
	}
}

func TestKeyGenerateKeepsAnExistingKeyUnlessForced(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".env"), "APP_KEY=base64:old\n")
	app := application(t, dir, func(cfg *config.Config) { cfg.App.Key = "base64:old" })

	if _, _, err := runCommand(t, app, "key:generate"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("key:generate returned %v, want an error that names --force", err)
	}

	stdout, _, err := runCommand(t, app, "key:generate", "--show")
	if err != nil || !strings.HasPrefix(stdout, "base64:") {
		t.Errorf("key:generate --show printed %q with error %v", stdout, err)
	}
	if contents, _ := os.ReadFile(filepath.Join(dir, ".env")); string(contents) != "APP_KEY=base64:old\n" {
		t.Errorf(".env changed to %q", contents)
	}

	if _, _, err := runCommand(t, app, "key:generate", "--force"); err != nil {
		t.Fatal(err)
	}
	if contents, _ := os.ReadFile(filepath.Join(dir, ".env")); string(contents) == "APP_KEY=base64:old\n" {
		t.Error("key:generate --force kept the old key")
	}
}

func TestRouteListShortensHandlersUntilTheyDiffer(t *testing.T) {
	handlers := []string{"app/handlers/users.Show", "app/admin/users.Show", "app/handlers/orders.Show"}

	for handler, want := range map[string]string{
		"app/handlers/users.Show":  "handlers/users.Show",
		"app/admin/users.Show":     "admin/users.Show",
		"app/handlers/orders.Show": "orders.Show",
		"app/routes.Web.func1":     "Closure",
		"view":                     "view",
	} {
		if got := handlerLabel(handler, handlers); got != want {
			t.Errorf("%s is listed as %q, want %q", handler, got, want)
		}
	}
}

func TestCommandLineMistakesAreUsageErrors(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	tests := []struct {
		args []string
		want string
	}{
		{[]string{"rouet:list"}, "unknown command `rouet:list`\n\nUsage: app [OPTIONS] <COMMAND>\n\nFor more information, try `--help`."},
		{[]string{"route:list", "users"}, "unexpected argument `users`\n\nUsage: app route:list [OPTIONS]\n\nFor more information, try `--help`."},
		{[]string{"route:list", "-bogus=users"}, "unexpected argument `-bogus`\n\nUsage: app route:list [OPTIONS]\n\nFor more information, try `--help`."},
		{[]string{"serve", "-port", "web"}, "invalid value `web` for `--port`\nexpected a whole number\n\nFor more information, try `--help`."},
		{[]string{"route:list", "--json=yes"}, "invalid value `yes` for `--json`\nexpected true or false\n\nFor more information, try `--help`."},
		{[]string{"make:migration"}, "missing required argument `<NAME>`\n\nUsage: app make:migration [OPTIONS] <NAME>\n\nFor more information, try `--help`."},
		{[]string{"serve", "--port=web"}, "invalid value `web` for `--port`\nexpected a whole number\n\nFor more information, try `--help`."},
		{[]string{"serve", "--port", "99999"}, "invalid value `99999` for `--port`\nexpected a number from 0 to 65535\n\nFor more information, try `--help`."},
		{[]string{"serve", "--port"}, "argument `--port` requires a value\n\nFor more information, try `--help`."},
		{[]string{"help", "rouet:list"}, "unknown command `rouet:list`\n\nUsage: app [OPTIONS] <COMMAND>\n\nFor more information, try `--help`."},
		{[]string{"list", "-q", "-v"}, "argument `--quiet` can't be used with `--verbose`\n\nUsage: app list [OPTIONS]\n\nFor more information, try `--help`."},
		{[]string{"make:migration", "create_posts_table", "--create", "posts", "--table", "posts"}, "argument `--create` can't be used with `--table`\n\nUsage: app make:migration [OPTIONS] <NAME>\n\nFor more information, try `--help`."},
	}

	for _, test := range tests {
		_, _, err := runCommand(t, app, test.args...)
		if !errors.As(err, new(usageError)) || err.Error() != test.want {
			t.Errorf("%v returned %v, want the usage error:\n%s", test.args, err, test.want)
		}
	}
}

func TestHelpDescribesTheCommands(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	for _, args := range [][]string{{}, {"--help"}, {"-help"}, {"-h"}, {"list"}} {
		if len(args) == 0 {
			args = []string{"help"}
		}
		stdout, _, err := runCommand(t, app, args...)
		if err != nil || !strings.HasPrefix(stdout, "Laravel for Go\n\nUsage: app [OPTIONS] <COMMAND>\n") ||
			!strings.Contains(stdout, "\nOptions:\n  -q, --quiet           Show errors only\n  -v, --verbose         Increase output detail (-v, -vv, -vvv)\n  -n, --no-interaction  Use prompt defaults without asking questions\n  -h, --help            Print help\n") ||
			!strings.Contains(stdout, "\n  serve                 Serve the application\n  up                    Bring the application out of maintenance mode\n\n cache\n  cache:clear           Clear the application cache\n  cache:prune           Prune expired cache entries\n\n db\n  db:seed               Seed the database\n\n feature\n  feature:purge         Delete stored feature values\n\n key\n  key:generate          Generate an application key\n\n make\n  make:command          Create a command\n  make:job              Create a queued job\n  make:migration        Create a migration\n\n migrate\n  migrate:fresh         Drop all tables and run every migration\n  migrate:status        List migrations and their status\n\n queue\n  queue:clear           Delete all jobs on a queue\n  queue:continue        Continue a paused queue\n  queue:failed          List failed queue jobs\n  queue:flush           Delete failed queue jobs\n  queue:forget          Delete a failed queue job\n  queue:pause           Pause a queue\n  queue:prune-batches   Delete old batches\n  queue:restart         Restart the queue workers\n  queue:retry           Retry failed queue jobs\n  queue:retry-batch     Retry the failed jobs of batches\n  queue:work            Process jobs on the queue\n\n reverb\n  reverb:start          Start the Reverb server\n\n route\n  route:list            List registered routes\n") {
			t.Errorf("%v printed %q with error %v", args, stdout, err)
		}
	}

	want := "List registered routes\n\n" +
		"Usage: app route:list [OPTIONS]\n\n" +
		"Options:\n" +
		"      --handler <TEXT>\n          Only include handlers containing this text\n\n" +
		"      --json\n          Print the routes as JSON\n\n" +
		"      --method <METHOD>\n          Only include routes that answer this method\n\n" +
		"      --middleware\n          Show each route's middleware under its handler, as -v does\n\n" +
		"      --name <TEXT>\n          Only include names containing this text\n\n" +
		"      --path <TEXT>\n          Only include URIs containing this text\n\n" +
		"  -q, --quiet\n          Show errors only\n\n" +
		"  -v, --verbose\n          Increase output detail (-v, -vv, -vvv)\n\n" +
		"  -n, --no-interaction\n          Use prompt defaults without asking questions\n\n" +
		"  -h, --help\n          Print help\n"
	for _, args := range [][]string{{"route:list", "--help"}, {"route:list", "-help"}, {"route:list", "-h"}, {"help", "route:list"}} {
		if stdout, _, err := runCommand(t, app, args...); err != nil || stdout != want {
			t.Errorf("%v printed:\n%s\nwith error %v, want:\n%s", args, stdout, err, want)
		}
	}
}

// running starts the server on a free port and returns its URL, the
// channel that receives what serve returns once stop is called, and the
// channel that then receives what serve wrote after its first message.
func running(t *testing.T, app *App) (url string, stop func(), done <-chan error, output <-chan string) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	reader, writer := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		finished <- app.run(ctx, "app", []string{"serve", "--host=127.0.0.1", "--port=0"}, console.New(nil, writer, writer))
		writer.Close()
	}()

	banner := make([]byte, 256)
	n, err := reader.Read(banner)
	if err != nil {
		t.Fatalf("the server didn't start: %v", <-finished)
	}
	rest := make(chan string, 1)
	go func() {
		written, _ := io.ReadAll(reader)
		rest <- string(written)
	}()

	_, address, _ := strings.Cut(string(banner[:n]), "`")
	url, _, _ = strings.Cut(address, "`")

	return url, cancel, finished, rest
}

func TestRunSetsTheDotEnvInTheProcessEnvironment(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".env"), "BILLING_REGION=eu\n")
	t.Setenv("BILLING_REGION", "")

	args, logger := os.Args, slog.Default()
	t.Cleanup(func() {
		os.Args = args
		slog.SetDefault(logger)
	})
	os.Args = []string{"app", "--unknown"}
	t.Chdir(dir)

	for name, cfg := range map[string]*config.Config{"read from .env": nil, "given": config.Default()} {
		os.Unsetenv("BILLING_REGION")

		app, err := New(Options{Config: cfg})
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Run(t.Context()); !errors.As(err, new(usageError)) {
			t.Fatalf("Run returned %v, want a usage error", err)
		}

		if got := os.Getenv("BILLING_REGION"); got != "eu" {
			t.Errorf("with the configuration %s, BILLING_REGION is %q, want eu", name, got)
		}
	}
}

func TestServeAnswersRequestsUntilStopped(t *testing.T) {
	url, stop, done, _ := running(t, application(t, t.TempDir(), nil))

	res, err := http.Get(url + "/users/1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "shown" {
		t.Errorf("the server answered %q, want shown", body)
	}

	stop()
	if err := <-done; err != nil {
		t.Errorf("serve returned %v after a clean stop", err)
	}

	if _, err := http.Get(url + "/users/1"); err == nil {
		t.Error("the server still accepts connections after it stopped")
	}
}

func TestServeLetsRequestsInProgressFinish(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})

	cfg := config.Default()
	cfg.App.Env = config.Testing
	t.Chdir(t.TempDir())
	app, err := New(Options{Config: cfg, Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Get("/slow", func(*web.Request) *web.Response {
			close(started)
			<-release

			return web.Text("finished")
		})
	}}})
	if err != nil {
		t.Fatal(err)
	}

	url, stop, done, _ := running(t, app)

	answered := make(chan string, 1)
	go func() {
		res, err := http.Get(url + "/api/slow")
		if err != nil {
			answered <- err.Error()
			return
		}
		defer res.Body.Close()

		body, _ := io.ReadAll(res.Body)
		answered <- string(body)
	}()

	<-started
	stop()

	select {
	case err := <-done:
		t.Fatalf("serve returned %v while a request was in progress", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if got := <-answered; got != "finished" {
		t.Errorf("the request in progress got %q, want finished", got)
	}
	if err := <-done; err != nil {
		t.Errorf("serve returned %v", err)
	}
}

func TestServeCutsOffRequestsAtTheShutdownDeadline(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})

	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.Server.ShutdownTimeout = 20 * time.Millisecond
	t.Chdir(t.TempDir())
	app, err := New(Options{Config: cfg, Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Get("/stuck", func(r *web.Request) *web.Response {
			close(started)
			<-r.Context().Done()
			close(canceled)

			return web.Text("late")
		})
	}}})
	if err != nil {
		t.Fatal(err)
	}

	url, stop, done, output := running(t, app)

	status := make(chan int, 1)
	go func() {
		res, err := http.Get(url + "/api/stuck")
		if err != nil {
			status <- 0
			return
		}
		res.Body.Close()

		status <- res.StatusCode
	}()

	<-started
	stop()

	if err := <-done; err != nil {
		t.Errorf("serve returned %v", err)
	}
	want := "Stopping. Waiting up to 20ms for the work in progress.\nStopped with work still in progress after 20ms.\n"
	if got := <-output; got != want {
		t.Errorf("serve wrote %q, want %q", got, want)
	}
	if got := <-status; got != http.StatusServiceUnavailable {
		t.Errorf("the request cut off got status %d, want 503", got)
	}

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Error("the request's context wasn't canceled at the deadline")
	}
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testCommand is a command whose Run is a function, for tests.
type testCommand struct {
	name, description string
	run               func(ctx context.Context, c *console.Console) error
}

func (t *testCommand) Name() string        { return t.name }
func (t *testCommand) Description() string { return t.description }

func (t *testCommand) Run(ctx context.Context, c *console.Console) error {
	return t.run(ctx, c)
}

// commandPackage adds a command and a migration, as a package would.
type commandPackage struct{}

func (commandPackage) Register(app *Registrar) error {
	app.Commands(&quotesCommand{})
	app.Migrations(db.Migration{Name: "2026_11_10_125000_create_quotes_table", Run: createTable("quotes")})

	return nil
}

// quotesCommand lists quotes, with an option and arguments.
type quotesCommand struct {
	author string
}

func (*quotesCommand) Name() string        { return "inspire:list" }
func (*quotesCommand) Description() string { return "List every inspiring quote" }

func (*quotesCommand) Arguments() []Argument {
	return []Argument{{Name: "TOPIC", Description: "The topics to list quotes about", Many: true}}
}

func (q *quotesCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&q.author, "author", "", "Only list quotes by this `name`")
}

func (q *quotesCommand) Run(ctx context.Context, c *console.Console) error {
	c.Linef("%s quotes by %q about %v", config.From(ctx).App.Name, q.author, c.Args)

	return nil
}

func packagedApp(t *testing.T, commands ...Command) (*App, error) {
	t.Helper()

	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.Name = "Bookings"
	cfg.App.BasePath = t.TempDir()
	cfg.Database.URL = "sqlite:" + filepath.Join(cfg.App.BasePath, "database.sqlite")

	app, err := New(Options{
		Config:     cfg,
		Env:        config.NewEnv(nil),
		Drivers:    []db.Driver{sqlite.Driver},
		Packages:   []Package{commandPackage{}},
		Migrations: commandMigrations,
		Commands:   commands,
	})
	if err == nil {
		t.Cleanup(func() { _ = app.Close() })
	}

	return app, err
}

func TestAPackagesCommandRunsWithItsArguments(t *testing.T) {
	app, err := packagedApp(t)
	if err != nil {
		t.Fatal(err)
	}

	printed, _, err := runCommand(t, app, "inspire:list", "first", "--author=Kay", "second")
	if err != nil || printed != "Bookings quotes by \"Kay\" about [first second]\n" {
		t.Errorf("inspire:list printed %q with error %v", printed, err)
	}

	// Each run starts from the command's own values, not the last run's.
	printed, _, err = runCommand(t, app, "inspire:list")
	if err != nil || printed != "Bookings quotes by \"\" about []\n" {
		t.Errorf("inspire:list printed %q the second time, with error %v", printed, err)
	}

	listing, _, err := runCommand(t, app, "list")
	if err != nil || !strings.Contains(listing, "\n inspire\n  inspire:list          List every inspiring quote\n") {
		t.Errorf("list printed %q with error %v", listing, err)
	}

	help, _, err := runCommand(t, app, "inspire:list", "--help")
	wantHelp := "List every inspiring quote\n\n" +
		"Usage: app inspire:list [OPTIONS] [TOPIC]...\n\n" +
		"Arguments:\n  [TOPIC]...\n          The topics to list quotes about\n\n" +
		"Options:\n      --author <NAME>\n          Only list quotes by this name\n\n"
	if err != nil || !strings.HasPrefix(help, wantHelp) {
		t.Errorf("inspire:list --help printed %q with error %v", help, err)
	}
}

func TestTheApplicationReplacesAPackagesCommand(t *testing.T) {
	app, err := packagedApp(t, &testCommand{
		name:        "inspire:list",
		description: "List the quotes the application allows",
		run: func(ctx context.Context, c *console.Console) error {
			c.Line("the application's own")

			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if printed, _, err := runCommand(t, app, "inspire:list"); err != nil || printed != "the application's own\n" {
		t.Errorf("inspire:list printed %q with error %v", printed, err)
	}
}

func TestCommandsThatCantBeAddedStopTheApplication(t *testing.T) {
	named := func(name string) Command { return &testCommand{name: name} }
	_, err := packagedApp(t,
		named("migrate"),
		named("posts:prune"),
		named("posts:prune"),
		named("posts publish"),
		&quietCommand{},
		nil,
	)

	for _, want := range []string{
		"Options.Commands has a command named migrate, which is one of Laravel's",
		"Options.Commands has a command named posts:prune, which another command already has",
		`Options.Commands has a command named "posts publish"`,
		"the command posts:hush from Options.Commands has the option -q, which every command has",
		"Options.Commands has a nil command",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New returned %v, want an error containing %q", err, want)
		}
	}
}

// quietCommand declares -q, which every command has.
type quietCommand struct{ quiet bool }

func (*quietCommand) Name() string                                { return "posts:hush" }
func (*quietCommand) Description() string                         { return "" }
func (*quietCommand) Run(context.Context, *console.Console) error { return nil }

func (q *quietCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&q.quiet, "q", false, "")
}

func TestMigrateRunsThePackagesMigrationsInNameOrder(t *testing.T) {
	app, err := packagedApp(t)
	if err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runCommand(t, app, "migrate")
	want := "Migrating `2026_11_10_120000_create_users_table`...\n" +
		"Migrating `2026_11_10_125000_create_quotes_table`...\n" +
		"Migrating `2026_11_10_130000_create_posts_table`...\n" +
		"3 migrations ran.\n"
	if err != nil || stderr != want {
		t.Errorf("migrate printed:\n%s\nwith error %v, want:\n%s", stderr, err, want)
	}
}

func TestCacheClearEmptiesTheCache(t *testing.T) {
	app := application(t, t.TempDir(), nil)
	ctx := app.Context(t.Context())
	if err := cache.Put(ctx, "greeting", "hello", time.Hour); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runCommand(t, app, "cache:clear")
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := cache.Has(ctx, "greeting"); has {
		t.Error("cache:clear kept the cached value")
	}
	want := "Cache store `memory` only reaches this process, so other processes keep their entries.\n" +
		"Cache store `memory` cleared.\n"
	if stdout != "" || stderr != want {
		t.Errorf("cache:clear printed %q and %q, want only %q", stdout, stderr, want)
	}
}

func TestACommandsContextEndsWhenTheProcessIsToldToStop(t *testing.T) {
	for _, test := range []struct {
		name string
		// finish is what the command returns once its context ends.
		finish func(ctx context.Context) error
		want   error
	}{
		{"returning the context's error", func(ctx context.Context) error { return fmt.Errorf("pruning: %w", ctx.Err()) }, errInterrupted},
		{"finishing its work", func(context.Context) error { return nil }, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			sendSignal := requireProcessSignals(t)
			started := make(chan struct{})
			app, err := packagedApp(t, &testCommand{
				name: "posts:prune",
				run: func(ctx context.Context, c *console.Console) error {
					close(started)
					<-ctx.Done()

					return test.finish(ctx)
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				_, _, err := runCommand(t, app, "posts:prune")
				done <- err
			}()
			<-started
			sendSignal(os.Interrupt)

			select {
			case err := <-done:
				if !errors.Is(err, test.want) || (test.want == nil && err != nil) {
					t.Errorf("the command returned %v, want %v", err, test.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the command's context didn't end on SIGINT")
			}
		})
	}
}

// greetCommand greets someone, with an option that has a default.
type greetCommand struct {
	greeting string
}

func (*greetCommand) Name() string        { return "greet" }
func (*greetCommand) Description() string { return "Greet someone" }

func (*greetCommand) Arguments() []Argument {
	return []Argument{{Name: "NAME", Description: "Who to greet", Required: true}}
}

func (g *greetCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&g.greeting, "greeting", "Hello", "Greet with this `word`")
}

func (g *greetCommand) Run(ctx context.Context, c *console.Console) error {
	if strings.Contains(g.greeting, " ") {
		return console.Usagef("`--greeting` must be one word, not `%s`", g.greeting)
	}
	c.Info("Greeting...")
	c.Verbose("Using " + g.greeting)
	if g.greeting == "Goodbye" {
		return console.Exit(3)
	}
	friendly, err := c.Confirm(ctx, "Be friendly?", false)
	if err != nil {
		return err
	}
	if friendly {
		g.greeting += " friend"
	}
	c.Line(g.greeting + ", " + c.Args[0])

	return nil
}

func TestEveryCommandAcceptsQuietVerboseAndNoInteraction(t *testing.T) {
	app, err := packagedApp(t, &greetCommand{})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		args           []string
		stdout, stderr string
	}{
		{[]string{"greet", "Taylor"}, "Hello, Taylor\n", "Greeting...\n"},
		{[]string{"greet", "-q", "Taylor"}, "", ""},
		{[]string{"greet", "Taylor", "--verbose", "--greeting=Hi"}, "Hi, Taylor\n", "Greeting...\nUsing Hi\n"},
		{[]string{"greet", "-v", "--", "-Taylor"}, "Hello, -Taylor\n", "Greeting...\nUsing Hello\n"},
	} {
		stdout, stderr, err := runCommand(t, app, test.args...)
		if err != nil || stdout != test.stdout || stderr != test.stderr {
			t.Errorf("%v printed %q and %q with error %v, want %q and %q", test.args, stdout, stderr, err, test.stdout, test.stderr)
		}
	}

	// With -n, a prompt takes its default even when someone could answer.
	var stdout, stderr bytes.Buffer
	c := console.New(strings.NewReader("yes\n"), &stdout, &stderr)
	if err := app.run(t.Context(), "app", []string{"greet", "-n", "Taylor"}, c); err != nil || stdout.String() != "Hello, Taylor\n" {
		t.Errorf("greet -n printed %q with error %v", stdout.String(), err)
	}
	stdout.Reset()
	c = console.New(strings.NewReader("yes\n"), &stdout, &stderr)
	if err := app.run(t.Context(), "app", []string{"greet", "Taylor"}, c); err != nil || stdout.String() != "Hello friend, Taylor\n" {
		t.Errorf("greet answered yes printed %q with error %v", stdout.String(), err)
	}
}

func TestGlobalOptionsWorkBeforeACommandAndSuppressHelp(t *testing.T) {
	app, err := packagedApp(t, &greetCommand{})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		args           []string
		stdout, stderr string
	}{
		{[]string{"-v", "greet", "Taylor"}, "Hello, Taylor\n", "Greeting...\nUsing Hello\n"},
		{[]string{"-q", "greet", "Taylor"}, "", ""},
		{[]string{"-q", "--help"}, "", ""},
		{[]string{"greet", "-q", "--help"}, "", ""},
		{[]string{"greet", "--help", "-q"}, "", ""},
	} {
		stdout, stderr, err := runCommand(t, app, test.args...)
		if err != nil || stdout != test.stdout || stderr != test.stderr {
			t.Errorf("%v printed %q and %q with error %v, want %q and %q", test.args, stdout, stderr, err, test.stdout, test.stderr)
		}
	}

	var stdout, stderr bytes.Buffer
	c := console.New(strings.NewReader("yes\n"), &stdout, &stderr)
	if err := app.run(t.Context(), "app", []string{"-n", "greet", "Taylor"}, c); err != nil || stdout.String() != "Hello, Taylor\n" {
		t.Errorf("-n greet printed %q with error %v", stdout.String(), err)
	}
}

func TestACommandChoosesItsExitStatus(t *testing.T) {
	app, err := packagedApp(t, &greetCommand{})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = runCommand(t, app, "greet", "--greeting", "Goodbye", "Taylor")
	if exit, ok := errors.AsType[*console.ExitError](err); !ok || exit.Code != 3 || exit.Err != nil {
		t.Errorf("greet returned %v, want console.Exit(3)", err)
	}
}

func TestACommandReportsAUsageErrorWithItsUsage(t *testing.T) {
	app, err := packagedApp(t, &greetCommand{})
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runCommand(t, app, "greet", "--greeting", "Good day", "Taylor")
	want := "`--greeting` must be one word, not `Good day`\n\nUsage: app greet [OPTIONS] <NAME>\n\nFor more information, try `--help`."
	if exit, ok := errors.AsType[*console.ExitError](err); !ok || exit.Code != 2 || err.Error() != want {
		t.Errorf("greet returned %v, want status 2 with the usage error:\n%s", err, want)
	}
	if stdout != "" || stderr != "" {
		t.Errorf("greet printed %q and %q before returning its usage error", stdout, stderr)
	}
}

func TestHelpListsACommandsOptionsAndDefaults(t *testing.T) {
	app, err := packagedApp(t, &greetCommand{})
	if err != nil {
		t.Fatal(err)
	}

	help, _, err := runCommand(t, app, "greet", "--help")
	want := "Greet someone\n\n" +
		"Usage: app greet [OPTIONS] <NAME>\n\n" +
		"Arguments:\n  <NAME>\n          Who to greet\n\n" +
		"Options:\n      --greeting <WORD>\n          Greet with this word\n\n          [default: Hello]\n\n" +
		"  -q, --quiet\n"
	if err != nil || !strings.HasPrefix(help, want) {
		t.Errorf("greet --help printed:\n%s\nwith error %v, want it to start with:\n%s", help, err, want)
	}

	if _, _, err := runCommand(t, app, "greet"); err == nil || err.Error() != "missing required argument `<NAME>`\n\nUsage: app greet [OPTIONS] <NAME>\n\nFor more information, try `--help`." {
		t.Errorf("greet without a name returned %v", err)
	}
}

func TestMakeCommandWritesTheCommandAndListsIt(t *testing.T) {
	dir := t.TempDir()
	app := migratingApp(t, dir, "", config.Local, nil)

	_, stderr, err := runCommand(t, app, "make:command", "posts:prune")
	if err != nil || stderr != "Command created at `commands/prune_posts.go`.\nRegister your commands with `Commands: commands.All` in `bootstrap/app.go`.\n" {
		t.Fatalf("make:command printed %q with error %v", stderr, err)
	}
	if _, stderr, err := runCommand(t, app, "make:command", "SendNewsletter"); err != nil || stderr != "Command created at `commands/send_newsletter.go`.\n" {
		t.Fatalf("the second make:command printed %q with error %v", stderr, err)
	}
	if _, _, err := runCommand(t, app, "make:command", "PrunePosts"); err == nil || err.Error() != "a command already exists in `commands/prune_posts.go`" {
		t.Errorf("make:command for an existing command returned %v", err)
	}

	read := func(name string) string {
		t.Helper()
		source, err := os.ReadFile(filepath.Join(dir, "commands", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), name, source, 0); err != nil {
			t.Errorf("%s doesn't parse: %v", name, err)
		}

		return string(source)
	}

	if list := read("commands.go"); !strings.Contains(list, "var All = []laravel.Command{\n\t&PrunePosts{},\n\t&SendNewsletter{},\n}\n") {
		t.Errorf("commands.go is:\n%s", list)
	}
	for file, want := range map[string]string{
		"prune_posts.go":     `func (*PrunePosts) Name() string        { return "posts:prune" }`,
		"send_newsletter.go": `func (*SendNewsletter) Name() string        { return "send-newsletter" }`,
	} {
		if source := read(file); !strings.HasPrefix(source, "package commands\n") || !strings.Contains(source, want) {
			t.Errorf("%s is:\n%s\nwant it to contain %s", file, source, want)
		}
	}
}

func TestMakeCommandRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{"", "   ", "-prune", "posts:prune now", "posts:", ":prune", "123:prune"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			dir := t.TempDir()
			app := migratingApp(t, dir, "", config.Local, nil)

			_, _, err := runCommand(t, app, "make:command", "--", name)
			if err == nil {
				t.Fatalf("make:command accepted %q", name)
			}
			if _, panicked := errors.AsType[*web.PanicError](err); panicked {
				t.Fatalf("make:command panicked on %q: %v", name, err)
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, "commands")); len(entries) > 0 {
				t.Errorf("make:command created files for invalid name %q", name)
			}
		})
	}
}

func TestMakeJobWritesTheJobAndListsIt(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.BasePath = dir
	app, err := New(Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	_, stderr, err := runCommand(t, app, "make:job", "ProcessPodcast")
	if err != nil || stderr != "Job created at `jobs/process_podcast.go`.\nRegister your jobs with `Jobs: jobs.All` in `bootstrap/app.go`.\n" {
		t.Fatalf("make:job printed %q with error %v", stderr, err)
	}
	if _, stderr, err := runCommand(t, app, "make:job", "charge_invoice"); err != nil || stderr != "Job created at `jobs/charge_invoice.go`.\n" {
		t.Fatalf("the second make:job printed %q with error %v", stderr, err)
	}
	if _, _, err := runCommand(t, app, "make:job", "ProcessPodcast"); err == nil || err.Error() != "a job already exists in `jobs/process_podcast.go`" {
		t.Errorf("make:job for an existing job returned %v", err)
	}

	read := func(name string) string {
		t.Helper()
		source, err := os.ReadFile(filepath.Join(dir, "jobs", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), name, source, 0); err != nil {
			t.Errorf("%s doesn't parse: %v", name, err)
		}

		return string(source)
	}
	if list := read("jobs.go"); !strings.Contains(list, "var All = []any{\n\tProcessPodcast{},\n\tChargeInvoice{},\n}\n") {
		t.Errorf("jobs.go is:\n%s", list)
	}

	// A job that a domain package dispatches lives in that package, which
	// jobs.go imports to list it. The package keeps the name its files
	// declare.
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "billing", "invoices"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "billing", "invoices", "invoices.go"), []byte("package invoicing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for line, created := range map[string]string{"orders.Fulfill": "orders/fulfill.go", "orders.Refund": "orders/refund.go", "billing/invoices.Send": "billing/invoices/send.go"} {
		if _, stderr, err := runCommand(t, app, "make:job", line); err != nil || stderr != "Job created at `"+created+"`.\n" {
			t.Fatalf("make:job %s printed %q with error %v", line, stderr, err)
		}
	}
	list := read("jobs.go")
	for _, want := range []string{"\t\"app/billing/invoices\"\n\t\"app/orders\"\n", "\torders.Fulfill{},\n", "\torders.Refund{},\n", "\tinvoicing.Send{},\n"} {
		if !strings.Contains(list, want) {
			t.Errorf("jobs.go is:\n%s\nwant it to contain %q", list, want)
		}
	}
	if strings.Count(list, "\"app/orders\"") != 1 {
		t.Errorf("jobs.go imports app/orders more than once:\n%s", list)
	}
	for path, pkg := range map[string]string{"orders/fulfill.go": "package orders\n", "billing/invoices/send.go": "package invoicing\n"} {
		if source, err := os.ReadFile(filepath.Join(dir, path)); err != nil || !strings.HasPrefix(string(source), pkg) {
			t.Errorf("%s is %q (%v), want it to start with %q", path, source, err, pkg)
		}
	}
	if _, _, err := runCommand(t, app, "make:job", "Orders.Fulfill"); err == nil {
		t.Error("make:job accepted a package with a capital letter")
	}
	source := read("charge_invoice.go")
	for _, want := range []string{
		"package jobs\n",
		"func (j ChargeInvoice) Handle(ctx context.Context) error {",
	} {
		if !strings.Contains(source, want) {
			t.Errorf("charge_invoice.go is:\n%s\nwant it to contain %s", source, want)
		}
	}
}

func TestMakeJobInAPackageStartsTheJobsList(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.BasePath = dir
	app, err := New(Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module app\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runCommand(t, app, "make:job", "orders.Fulfill"); err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile(filepath.Join(dir, "jobs", "jobs.go"))
	if err != nil || !strings.Contains(string(list), "import \"app/orders\"\n") || !strings.Contains(string(list), "\torders.Fulfill{},\n") {
		t.Errorf("jobs.go is %q (%v), want it to import app/orders and list orders.Fulfill", list, err)
	}
}

func TestVendorPublishCopiesViewsToChange(t *testing.T) {
	dir := t.TempDir()
	app := application(t, dir, func(cfg *config.Config) { cfg.App.BasePath = dir })

	_, stderr, err := runCommand(t, app, "vendor:publish", "mail", "button")
	if err != nil || stderr != "View copied to `resources/views/vendor/mail/button.html`.\n" {
		t.Fatalf("vendor:publish printed %q with error %v", stderr, err)
	}
	copied, err := os.ReadFile(filepath.Join(dir, "resources", "views", "vendor", "mail", "button.html"))
	if err != nil || !strings.Contains(string(copied), `class="button-cell"`) {
		t.Fatalf("the copy is %q, %v, want Laravel's button", copied, err)
	}

	// A copy the application changed stays as it is.
	if err := os.WriteFile(filepath.Join(dir, "resources", "views", "vendor", "mail", "button.html"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, err := runCommand(t, app, "vendor:publish", "mail"); err != nil || !strings.Contains(stderr, "View `resources/views/vendor/mail/button.html` already exists") || !strings.Contains(stderr, "View copied to `resources/views/vendor/mail/layout.html`.") {
		t.Errorf("publishing every mail view printed %q and %q with error %v", stdout, stderr, err)
	}
	if mine, _ := os.ReadFile(filepath.Join(dir, "resources", "views", "vendor", "mail", "button.html")); string(mine) != "mine" {
		t.Errorf("vendor:publish replaced the application's copy with %q", mine)
	}

	if _, _, err := runCommand(t, app, "vendor:publish", "mail", "buton"); err == nil || err.Error() != "the `mail` namespace has no view named `buton`" {
		t.Errorf("vendor:publish for a misspelled view returned %v", err)
	}
	if _, _, err := runCommand(t, app, "vendor:publish", "mial"); err == nil || !strings.Contains(err.Error(), "use one of `auth`, `mail`, `pagination`") {
		t.Errorf("vendor:publish for a misspelled namespace returned %v", err)
	}
}

// watchCommand runs until something stops it.
type watchCommand struct{ testCommand }

func (*watchCommand) LongRunning() bool { return true }

func TestACommandsLogLinesNameIt(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(web.LogHandler(slog.NewTextHandler(&logs, nil)))
	logPruned := func(ctx context.Context, _ *console.Console) error {
		logger.InfoContext(ctx, "Pruned.")
		return nil
	}
	app, err := packagedApp(t,
		&testCommand{name: "posts:prune", run: logPruned},
		&watchCommand{testCommand{name: "feeds:watch", run: logPruned}},
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"posts:prune", "feeds:watch"} {
		if _, _, err := runCommand(t, app, name); err != nil {
			t.Fatal(err)
		}
	}

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], `msg=Pruned. command=posts:prune`) || strings.Contains(lines[1], "command=") {
		t.Errorf("the commands logged:\n%s\nwant only posts:prune's line to name it", logs.String())
	}
}

func TestRouteListShowsMoreAtEachVerbosity(t *testing.T) {
	app := application(t, t.TempDir(), nil)

	stdout, _, err := runCommand(t, app, "route:list", "-v", "--name=users")
	want := "" +
		"Method    URI            Name        Handler\n" +
		"GET|HEAD  /users/{user}  users.show  go.laravel.com.show\n" +
		"                                     ⇂ middleware.EncryptCookies\n" +
		"                                     ⇂ middleware.StartSession\n" +
		"                                     ⇂ middleware.ValidateCSRFToken\n"
	if err != nil || stdout != want {
		t.Errorf("route:list -v printed:\n%s\nwith error %v, want:\n%s", stdout, err, want)
	}

	stdout, _, err = runCommand(t, app, "route:list", "-vv", "--name=users")
	want = "" +
		"Method    URI            Name        Handler\n" +
		"GET|HEAD  /users/{user}  users.show  go.laravel.com.show\n" +
		"                                     ⇂ go.laravel.com/middleware.EncryptCookies\n" +
		"                                     ⇂ go.laravel.com/middleware.StartSession\n" +
		"                                     ⇂ go.laravel.com/middleware.ValidateCSRFToken\n"
	if err != nil || stdout != want {
		t.Errorf("route:list -vv printed:\n%s\nwith error %v, want:\n%s", stdout, err, want)
	}
}

// levelCommand prints the verbosity it runs at.
type levelCommand struct{}

func (levelCommand) Name() string        { return "level" }
func (levelCommand) Description() string { return "Print the verbosity" }

func (levelCommand) Run(_ context.Context, c *console.Console) error {
	c.Linef("%d", c.Verbosity)
	return nil
}

func TestVerboseOptionsCount(t *testing.T) {
	app, err := packagedApp(t, levelCommand{})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		args []string
		want console.Verbosity
	}{
		{nil, console.Normal},
		{[]string{"-v"}, console.Verbose},
		{[]string{"--verbose", "-v"}, console.VeryVerbose},
		{[]string{"-vv"}, console.VeryVerbose},
		{[]string{"-vvv"}, console.Debug},
		{[]string{"-vv", "-vv"}, console.Debug},
		{[]string{"--verbose=2"}, console.VeryVerbose},
		{[]string{"-v=3"}, console.Debug},
		{[]string{"--verbose=0"}, console.Normal},
	} {
		stdout, _, err := runCommand(t, app, append([]string{"level"}, test.args...)...)
		if err != nil || stdout != fmt.Sprintf("%d\n", test.want) {
			t.Errorf("level %v printed %q with error %v, want %d", test.args, stdout, err, test.want)
		}
	}

	_, _, err = runCommand(t, app, "level", "--verbose=5")
	if err == nil || !strings.Contains(err.Error(), "a level from 0 to 3") {
		t.Errorf("level --verbose=5 failed with %v, want an error naming the levels", err)
	}
}

// pruneCommand deletes pages of drafts until it's told to stop, and traps
// SIGINT and SIGHUP to finish the page at hand first.
type pruneCommand struct {
	pages chan<- struct{}
}

func (*pruneCommand) Name() string         { return "posts:prune" }
func (*pruneCommand) Description() string  { return "Delete drafts" }
func (*pruneCommand) Signals() []os.Signal { return []os.Signal{os.Interrupt, syscall.SIGHUP} }

func (p *pruneCommand) Run(ctx context.Context, c *console.Console) error {
	for {
		p.pages <- struct{}{}
		select {
		case sig := <-c.Signals:
			c.Infof("Stopped on %v.", sig)
			return ctx.Err()
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestATrappedSignalReachesTheCommandInPlaceOfEndingItsContext(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			sendSignal := requireProcessSignals(t)
			pages := make(chan struct{})
			app, err := packagedApp(t, &pruneCommand{pages: pages})
			if err != nil {
				t.Fatal(err)
			}

			type ran struct {
				stdout string
				err    error
			}
			done := make(chan ran, 1)
			go func() {
				_, stderr, err := runCommand(t, app, "posts:prune")
				done <- ran{stderr, err}
			}()
			<-pages
			sendSignal(sig)
			go func() {
				for range pages {
				}
			}()

			select {
			case r := <-done:
				if r.err != nil || r.stdout != fmt.Sprintf("Stopped on %v.\n", sig) {
					t.Errorf("the command printed %q and returned %v, want it to stop on its own", r.stdout, r.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the command didn't receive the signal")
			}
		})
	}
}

func TestACommandsFailureIsReportedButNotLoggedTwiceOnTheTerminal(t *testing.T) {
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.BasePath = t.TempDir()
	cfg.Log.Level = slog.LevelDebug
	cfg.Log.Channels = []config.LogChannel{{Name: "stdout"}, {Name: "daily"}}

	// The stdout channel writes to the os.Stdout of the moment New runs.
	terminal, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = terminal
	t.Cleanup(func() { os.Stdout = stdout })

	var reported []error
	fail := func(err error) func(context.Context, *console.Console) error {
		return func(context.Context, *console.Console) error { return err }
	}
	app, err := New(Options{
		Config: cfg,
		Errors: web.Errors{Report: func(ctx context.Context, err error) { reported = append(reported, err) }},
		Commands: []Command{
			&testCommand{name: "feeds:fail", run: fail(errors.New("the feed is down"))},
			&testCommand{name: "feeds:exit", run: fail(console.Exit(3))},
			&testCommand{name: "feeds:panic", run: func(context.Context, *console.Console) error { panic("the disk is full") }},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = stdout
	t.Cleanup(func() { _ = app.Close() })

	if _, _, err := runCommand(t, app, "feeds:fail"); err == nil || err.Error() != "the feed is down" {
		t.Errorf("feeds:fail returned %v, want its error", err)
	}
	if _, _, err := runCommand(t, app, "feeds:exit"); exitCode(err) != 3 {
		t.Errorf("feeds:exit returned %v, want console.Exit(3)", err)
	}
	_, _, err = runCommand(t, app, "feeds:panic")
	if panicked, ok := errors.AsType[*web.PanicError](err); !ok || panicked.Value != "the disk is full" || len(panicked.Stack) == 0 {
		t.Errorf("feeds:panic returned %#v, want a *web.PanicError with its stack", err)
	}

	if len(reported) != 2 || reported[0].Error() != "the feed is down" || reported[1] != err {
		t.Errorf("the report hook got %v, want the failure and the panic, but not the exit status", reported)
	}

	_ = app.Close()
	daily, _ := filepath.Glob(filepath.Join(cfg.App.BasePath, "storage", "logs", "*.log"))
	if len(daily) != 1 {
		t.Fatalf("the daily channel wrote %v, want one file", daily)
	}
	file, _ := os.ReadFile(daily[0])
	for _, want := range []string{
		`level=ERROR msg="the feed is down" location=`,
		`type=*errors.errorString command=feeds:fail`,
		`level=ERROR msg="panic: the disk is full" location=`,
		`type=*web.PanicError stack=`,
		`level=DEBUG msg="command finished" exit_code=1 duration_ms=`,
		`level=DEBUG msg="command finished" exit_code=3 duration_ms=`,
	} {
		if !strings.Contains(string(file), want) {
			t.Errorf("the daily file has no line with %s:\n%s", want, file)
		}
	}

	printed, _ := os.ReadFile(terminal.Name())
	if strings.Contains(string(printed), "level=ERROR") || !strings.Contains(string(printed), `msg="command finished"`) {
		t.Errorf("the stdout channel wrote:\n%s\nwant the finished lines but not the errors the console prints", printed)
	}
}

// aliasedCommand runs by its aliases too.
type aliasedCommand struct {
	testCommand
	aliases []string
}

func (a *aliasedCommand) Aliases() []string { return a.aliases }

func TestACommandRunsByItsAliases(t *testing.T) {
	publish := &aliasedCommand{testCommand{name: "posts:publish", description: "Publish a post", run: func(_ context.Context, c *console.Console) error {
		c.Line("published")
		return nil
	}}, []string{"publish", "p"}}
	app, err := packagedApp(t, publish)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"posts:publish", "publish", "p"} {
		if printed, _, err := runCommand(t, app, name); err != nil || printed != "published\n" {
			t.Errorf("%s printed %q with error %v", name, printed, err)
		}
	}
	if help, _, err := runCommand(t, app, "help", "publish"); err != nil || !strings.Contains(help, "Usage: app posts:publish [OPTIONS]\n\nAliases: publish, p\n") {
		t.Errorf("help publish printed %q with error %v", help, err)
	}
	if list, _, err := runCommand(t, app, "list"); err != nil || !strings.Contains(list, "Publish a post [aliases: publish, p]\n") {
		t.Errorf("list printed %q with error %v", list, err)
	}

	_, err = packagedApp(t,
		&aliasedCommand{testCommand{name: "posts:prune"}, []string{"migrate"}},
		&aliasedCommand{testCommand{name: "posts:archive"}, []string{"archive"}},
		&aliasedCommand{testCommand{name: "posts:store"}, []string{"archive", "inspire:list"}},
		&testCommand{name: "archive"},
	)
	for _, want := range []string{
		`the command posts:prune with the alias "migrate", which isn't a name of its own`,
		`the command posts:store with the alias "archive", which isn't a name of its own`,
		`the command posts:store with the alias "inspire:list", which isn't a name of its own`,
		"a command named archive, which is another command's alias",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("New returned %v, want an error containing %q", err, want)
		}
	}
}
