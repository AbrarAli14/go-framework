package laravel

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/cache"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/internal/terminal"
	"go.laravel.com/web"
)

// commands returns Laravel's commands and the application's own.
func (a *App) commands(program string) []Command {
	all := &commandList{program: program}
	all.commands = append([]Command{
		&helpCommand{all},
		&listCommand{all},
		&serveCommand{app: a},
		&reverbStartCommand{app: a},
		&routeListCommand{app: a},
		&keyGenerateCommand{app: a},
		&cacheClearCommand{app: a},
		&cachePruneCommand{app: a},
		&migrateCommand{app: a},
		&migrateCommand{app: a, fresh: true},
		&migrateStatusCommand{app: a},
		&schemaDumpCommand{app: a},
		&dbSeedCommand{app: a},
		&makeMigrationCommand{app: a},
		&makeCommandCommand{app: a},
		&makeJobCommand{app: a},
		&vendorPublishCommand{app: a},
		&featurePurgeCommand{app: a},
		&searchImportCommand{app: a},
		&searchFlushCommand{app: a},
		&searchIndexCommand{app: a},
		&searchDeleteIndexCommand{app: a},
	}, slices.Concat(a.queueCommands(), a.scheduleCommands(), workflowCommands(), a.ownCommands)...)

	return all.commands
}

// A commandList is every command, which help and list describe.
type commandList struct {
	program  string
	commands []Command
}

type helpCommand struct{ *commandList }

func (*helpCommand) Name() string        { return "help" }
func (*helpCommand) Description() string { return "Display help for a command" }

func (*helpCommand) Arguments() []Argument {
	return []Argument{{Name: "COMMAND", Description: "The command to describe; omit it to list all commands"}}
}

func (h *helpCommand) Run(_ context.Context, c *console.Console) error {
	colors := terminal.Detect(c.Stdout())
	if len(c.Args) == 0 {
		c.Line(listing(h.program, h.commands, colors))

		return nil
	}

	command := find(h.commands, c.Args[0])
	if command == nil {
		return unknownCommand(h.program, c.Args[0])
	}
	flags, _ := declare(fresh(command))
	c.Line(commandHelp(h.program, command, flags, colors))

	return nil
}

type listCommand struct{ *commandList }

func (*listCommand) Name() string        { return "list" }
func (*listCommand) Description() string { return "List the available commands" }

func (l *listCommand) Run(_ context.Context, c *console.Console) error {
	c.Line(listing(l.program, l.commands, terminal.Detect(c.Stdout())))

	return nil
}

type serveCommand struct {
	app *App

	host string
	// port is nil unless --port is given, since 0 picks a free port.
	port *int
}

func (*serveCommand) Name() string        { return "serve" }
func (*serveCommand) Description() string { return "Serve the application" }
func (*serveCommand) LongRunning() bool   { return true }

func (s *serveCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&s.host, "host", "", "Listen on this `address`, instead of the server configuration's")
	portFlag(flags, &s.port, "Listen on this `port`, instead of the server configuration's")
}

// portFlag defines a --port flag, with usage as its help, that sets *port
// to the port number it's given.
func portFlag(flags *flag.FlagSet, port **int, usage string) {
	flags.Func("port", usage, func(value string) error {
		number, err := strconv.Atoi(value)
		switch {
		case err != nil && !errors.Is(err, strconv.ErrRange):
			return errors.New("expected a whole number")
		case err != nil || number < 0 || number > 65535:
			return errors.New("expected a number from 0 to 65535")
		}
		*port = &number

		return nil
	})
}

func (s *serveCommand) Run(ctx context.Context, c *console.Console) error {
	server := s.app.Config().Server
	port := server.Port
	if s.port != nil {
		port = *s.port
	}

	return s.app.serve(ctx, net.JoinHostPort(cmp.Or(s.host, server.Host), strconv.Itoa(port)), c)
}

type routeListCommand struct {
	app *App

	filter                 routeFilter
	asJSON, withMiddleware bool
}

func (*routeListCommand) Name() string        { return "route:list" }
func (*routeListCommand) Description() string { return "List registered routes" }

func (r *routeListCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&r.asJSON, "json", false, "Print the routes as JSON")
	flags.StringVar(&r.filter.path, "path", "", "Only include URIs containing this `text`")
	flags.StringVar(&r.filter.name, "name", "", "Only include names containing this `text`")
	flags.StringVar(&r.filter.handler, "handler", "", "Only include handlers containing this `text`")
	flags.StringVar(&r.filter.method, "method", "", "Only include routes that answer this `method`")
	flags.BoolVar(&r.withMiddleware, "middleware", false, "Show each route's middleware under its handler, as -v does")
}

// Run lists the routes. -v shows each route's middleware, and -vv the full
// names of handlers and middleware.
func (r *routeListCommand) Run(_ context.Context, c *console.Console) error {
	type row struct {
		Domain     string   `json:"domain"`
		Methods    []string `json:"methods"`
		URI        string   `json:"uri"`
		Name       string   `json:"name"`
		Handler    string   `json:"handler"`
		Middleware []string `json:"middleware"`
	}

	// The health check answers before routing, so it comes first.
	routes := r.app.Routes()
	if health := r.app.kernel.Health; health != "" {
		routes = slices.Insert(routes, 0, web.Route{URI: health, Methods: []string{http.MethodGet, http.MethodHead}, Handler: "health check"})
	}

	rows := []row{}
	for _, route := range routes {
		if r.filter.keeps(route) {
			rows = append(rows, row{route.Domain, route.Methods, route.URI, route.Name, route.Handler, route.Middleware})
		}
	}

	if r.asJSON {
		encoded, err := json.Marshal(rows)
		if err != nil {
			return err
		}

		c.Line(string(encoded))

		return nil
	}

	if len(rows) == 0 {
		c.Info("No routes found.")

		return nil
	}

	domains := slices.ContainsFunc(rows, func(row row) bool { return row.Domain != "" })
	names := slices.ContainsFunc(rows, func(row row) bool { return row.Name != "" })
	handlers := make([]string, len(rows))
	var middleware []string
	for i, row := range rows {
		handlers[i] = row.Handler
		middleware = append(middleware, row.Middleware...)
	}
	label := handlerLabel
	if c.Verbosity >= console.VeryVerbose {
		label = func(name string, _ []string) string { return name }
	}

	headers := []string{"Method"}
	if domains {
		headers = append(headers, "Domain")
	}
	headers = append(headers, "URI")
	if names {
		headers = append(headers, "Name")
	}
	headers = append(headers, "Handler")

	var cells [][]string
	for _, row := range rows {
		methods := "ANY"
		if len(row.Methods) > 0 {
			methods = strings.Join(row.Methods, "|")
		}

		cell := []string{c.Paint(console.Accent, methods)}
		if domains {
			cell = append(cell, row.Domain)
		}
		cell = append(cell, row.URI)
		if names {
			cell = append(cell, row.Name)
		}
		cells = append(cells, append(cell, label(row.Handler, handlers)))

		// Each middleware gets a line of its own under the handler.
		if r.withMiddleware || c.Verbosity >= console.Verbose {
			for _, name := range row.Middleware {
				line := make([]string, len(headers))
				line[len(line)-1] = "⇂ " + label(name, middleware)
				cells = append(cells, line)
			}
		}
	}
	table(c, headers, cells)

	return nil
}

// routeFilter is what route:list's options keep. Empty fields keep every
// route.
type routeFilter struct {
	path, method, name, handler string
}

func (f routeFilter) keeps(route web.Route) bool {
	answers := len(route.Methods) == 0 || slices.ContainsFunc(route.Methods, func(method string) bool {
		return strings.EqualFold(method, f.method)
	})

	return strings.Contains(route.URI, f.path) && strings.Contains(route.Name, f.name) &&
		strings.Contains(route.Handler, f.handler) && (f.method == "" || answers)
}

// closure matches the name Go gives a function literal, such as
// app/routes.Web.func1.
var closure = regexp.MustCompile(`\.func\d+(\.\d+)*$`)

// typePackages matches the import path before a type's name, such as the
// app/ of app/models.User.
var typePackages = regexp.MustCompile(`[\w.-]+(/[\w.-]+)*/`)

// handlerLabel returns a handler's name as route:list shows it: its
// package's last path element and the function, such as welcome.Show, with
// as many more elements as it takes to tell it from the other handlers.
// Function literals are Closure, and descriptions such as "view welcome"
// stay as they are.
func handlerLabel(handler string, handlers []string) string {
	if strings.Contains(handler, " ") {
		return handler
	}
	if closure.MatchString(handler) {
		return "Closure"
	}

	// A generic type's arguments, such as [app/models.User], name their
	// own packages, so they show by their last elements.
	last := func(name string, elements int) string {
		name, args, _ := strings.Cut(name, "[")
		parts := strings.Split(name, "/")
		if args != "" {
			args = "[" + typePackages.ReplaceAllString(args, "")
		}

		return strings.Join(parts[max(len(parts)-elements, 0):], "/") + args
	}
	base, _, _ := strings.Cut(handler, "[")
	for elements := 1; elements <= strings.Count(base, "/")+1; elements++ {
		label := last(handler, elements)
		if !slices.ContainsFunc(handlers, func(other string) bool { return other != handler && last(other, elements) == label }) {
			return label
		}
	}

	return handler
}

type keyGenerateCommand struct {
	app *App

	show, force bool
}

func (*keyGenerateCommand) Name() string        { return "key:generate" }
func (*keyGenerateCommand) Description() string { return "Generate an application key" }

func (k *keyGenerateCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&k.show, "show", false, "Print the key without changing .env")
	flags.BoolVar(&k.force, "force", false, "Replace an existing key, making previously encrypted data unreadable")
}

// keyLine matches the line of a .env file that sets APP_KEY.
var keyLine = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?APP_KEY[ \t]*=.*$`)

func (k *keyGenerateCommand) Run(_ context.Context, c *console.Console) error {
	app := k.app.Config().App
	key := crypt.GenerateKey(app.Cipher)

	if k.show {
		c.Line(key)

		return nil
	}

	if app.Key != "" && !k.force {
		return errors.New("an application key is already set; pass `--force` to replace it, which signs out every visitor and makes existing encrypted data unreadable unless the old key is in `APP_PREVIOUS_KEYS`")
	}

	path := filepath.Join(k.app.root, ".env")
	contents, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		contents, err = os.ReadFile(filepath.Join(k.app.root, ".env.example"))
		if errors.Is(err, fs.ErrNotExist) {
			contents, err = nil, nil
		}
	}
	if err != nil {
		return err
	}

	line := "APP_KEY=" + key
	updated := string(contents)
	if keyLine.MatchString(updated) {
		updated = keyLine.ReplaceAllLiteralString(updated, line)
	} else {
		if updated != "" && !strings.HasSuffix(updated, "\n") {
			updated += "\n"
		}
		updated += line + "\n"
	}

	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		return err
	}

	c.Success("Application key set.")

	return nil
}

type cacheClearCommand struct{ app *App }

func (*cacheClearCommand) Name() string        { return "cache:clear" }
func (*cacheClearCommand) Description() string { return "Clear the application cache" }

func (*cacheClearCommand) Arguments() []Argument {
	return []Argument{{Name: "STORE", Description: "The cache store to clear; omit it to clear the CACHE_STORE store"}}
}

func (cmd *cacheClearCommand) Run(ctx context.Context, c *console.Console) error {
	store, name, err := cmd.app.commandCache(c.Args)
	if err != nil {
		return err
	}
	if err := store.Flush(ctx); err != nil {
		return err
	}

	if _, ok := store.Store().(*cache.MemoryStore); ok {
		c.Warnf("Cache store `%s` only reaches this process, so other processes keep their entries.", name)
	}
	c.Successf("Cache store `%s` cleared.", name)

	return nil
}

type cachePruneCommand struct{ app *App }

func (*cachePruneCommand) Name() string        { return "cache:prune" }
func (*cachePruneCommand) Description() string { return "Prune expired cache entries" }

func (*cachePruneCommand) Arguments() []Argument {
	return []Argument{{Name: "STORE", Description: "The cache store to prune; omit it to prune the CACHE_STORE store"}}
}

func (cmd *cachePruneCommand) Run(ctx context.Context, c *console.Console) error {
	store, name, err := cmd.app.commandCache(c.Args)
	if err != nil {
		return err
	}
	prunes, err := store.Prune(ctx)
	if err != nil {
		return err
	}
	if !prunes {
		c.Infof("Cache store `%s` expires its entries itself, so there's nothing to prune.", name)
		return nil
	}
	c.Successf("Expired entries pruned from cache store `%s`.", name)

	return nil
}

// commandCache returns the cache store that a cache command's arguments
// name, or the application's cache without one, and the store's name.
func (a *App) commandCache(args []string) (*cache.Cache, string, error) {
	if len(args) == 0 {
		return a.cache, a.Config().Cache.Store, nil
	}
	store, err := a.namedCache(args[0])

	return store, args[0], err
}

// table writes a built-in listing to standard output: borderless aligned
// columns under muted headers, wrapping all but the first column to the
// terminal's width. Applications' tables, from [console.Console.Table], have
// a border.
func table(c *console.Console, headers []string, rows [][]string) {
	out := c.Stdout()
	c.Line(strings.TrimSuffix(terminal.Table(headers, rows, terminal.Detect(out), terminal.Columns(out)), "\n"))
}
