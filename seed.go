package laravel

import (
	"context"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/factory"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/terminal"
)

// Seeder populates the database with initial or sample data, such as a
// default user or application roles. Register seeders in [Options.Seeders]
// (typically defined in database/seeders) so db:seed can run them:
//
//	var All = []laravel.Seeder{
//		{Name: "users", Run: users},
//	}
//
//	func users(ctx context.Context) error {
//		password, err := hash.Make(ctx, "password")
//		if err != nil {
//			return err
//		}
//
//		return db.Table("users").Insert(ctx, db.Values{"email": "taylor@laravel.com", "password": password})
//	}
type Seeder struct {
	// Name identifies the seeder when passed to db:seed, [App.Seed], or
	// [CallSeeder].
	Name string
	// WithoutEvents suppresses model and application events while this seeder
	// runs, as [event.Muted] does.
	WithoutEvents bool
	// Run inserts the seeder's rows using ctx. Every seeder in a run shares
	// one database transaction so a failure rolls back the entire run, and
	// factories share one faker instance. The context also carries the
	// application scope for services such as hashing and storage.
	Run func(ctx context.Context) error
}

type dbSeedCommand struct {
	app *App

	force    bool
	database string
}

func (*dbSeedCommand) Name() string        { return "db:seed" }
func (*dbSeedCommand) Description() string { return "Seed the database" }

func (*dbSeedCommand) Arguments() []Argument {
	return []Argument{{Name: "SEEDER", Description: "The seeder to run; omit it to run every seeder"}}
}

func (s *dbSeedCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&s.force, "force", false, "Run without asking in production")
	flags.StringVar(&s.database, "database", "", "Seed the connection with this `name`, instead of the default database")
}

// Run runs the seeder that the argument names, or every seeder.
func (s *dbSeedCommand) Run(ctx context.Context, c *console.Console) error {
	target, err := s.app.migrationTarget(s.database)
	if err != nil {
		return err
	}
	seeders := s.app.seeders
	if len(c.Args) > 0 {
		if seeders, err = s.app.seeder(c.Args[0]); err != nil {
			return err
		}
	}
	if err := s.app.confirmInProduction(ctx, c, s.force); err != nil {
		return err
	}

	return s.app.runSeeders(ctx, c, target.conn, seeders)
}

// Seed runs the named seeders in order, or every registered seeder when names
// is empty, using ctx so writes join any active transaction (such as a test
// transaction from laraveltest's client.Seed):
//
//	err := app.Seed(ctx, "roles", "products")
//
// It returns an error if any name does not match a registered seeder or if a
// seeder returns an error.
func (a *App) Seed(ctx context.Context, names ...string) error {
	seeders := a.seeders
	if len(names) > 0 {
		seeders = nil
		for _, name := range names {
			named, err := a.seeder(name)
			if err != nil {
				return err
			}
			seeders = append(seeders, named...)
		}
	}
	ctx, run := a.seeding(ctx, nil)
	for _, seeder := range seeders {
		if err := run.call(ctx, seeder); err != nil {
			return fmt.Errorf("seeding `%s`: %w", seeder.Name, err)
		}
	}

	return nil
}

// seeders returns the packages' seeders, then the application's, leaving
// out a package's seeder that one of the application's replaces.
func seeders(packages, own []Seeder) []Seeder {
	kept := slices.DeleteFunc(slices.Clone(packages), func(seeder Seeder) bool {
		return slices.ContainsFunc(own, func(mine Seeder) bool { return mine.Name == seeder.Name })
	})

	return slices.Concat(kept, own)
}

// seeder returns the seeder called name, alone in a list. A name that isn't
// a seeder's is an error, since it comes from the command line.
func (a *App) seeder(name string) ([]Seeder, error) {
	names := make([]string, len(a.seeders))
	for i, seeder := range a.seeders {
		if seeder.Name == name {
			return []Seeder{seeder}, nil
		}
		names[i] = seeder.Name
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("seeder `%s` isn't defined; add it to Options.Seeders", name)
	}

	return nil, fmt.Errorf("seeder `%s` isn't defined; the seeders are `%s`", name, strings.Join(names, "`, `"))
}

// runSeeders runs the seeders in order, in one transaction, so that when
// one fails, nothing the run wrote is kept.
func (a *App) runSeeders(ctx context.Context, c *console.Console, conn *db.DB, seeders []Seeder) error {
	if len(seeders) == 0 {
		c.Info("No seeders found.")

		return nil
	}

	reported := false
	ctx, run := a.seeding(ctx, func(name string, took time.Duration, err error) {
		elapsed := terminal.Muted.Paint(terminal.Elapsed(took), terminal.Detect(c.Stderr()))
		switch {
		case err == nil:
			c.Successf("%s  %s", name, elapsed)
		case reported:
			c.Errorf("%s failed  %s", name, elapsed)
		default:
			reported = true
			c.Errorf("%s failed  %s\n%s", name, elapsed, err)
		}
	})
	err := db.Transaction(conn.Context(ctx), func(ctx context.Context) error {
		for _, seeder := range seeders {
			if err := run.call(ctx, seeder); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		if reported {
			scope.Get[interface {
				ReportFailure(ctx context.Context, err error, attrs ...any)
			}](ctx, "laravel.dbSeedCommand").ReportFailure(context.WithValue(ctx, printedKey{}, true), err)
			return console.Exit(1)
		}

		return err
	}
	c.Success("Database seeded.")

	return nil
}

// CallSeeder runs the named seeder from inside another seeder using ctx so
// both share the same seeding transaction:
//
//	func comments(ctx context.Context) error {
//		if err := laravel.CallSeeder(ctx, "posts"); err != nil {
//			return err
//		}
//
//		// Add comments to the posts.
//	}
//
// Each seeder runs at most once per seeding run, even when invoked by both
// db:seed and CallSeeder, so seeders can declare dependencies safely without
// inserting duplicate rows. CallSeeder returns an error if no seeder has the
// given name, and panics when ctx is not from an active seeding run.
func CallSeeder(ctx context.Context, name string) error {
	run, ok := ctx.Value(seedRunKey{}).(*seedRun)
	if !ok {
		panic("laravel.CallSeeder needs a seeding run's context: call it from a seeder, with the ctx that its Run received")
	}
	seeder, err := run.app.seeder(name)
	if err != nil {
		return err
	}

	return run.call(ctx, seeder[0])
}

type seedRunKey struct{}

// A seedRun is one run of seeders, which runs each seeder at most once.
type seedRun struct {
	app *App
	// done reports a seeder that finished, how long it took, and its error,
	// or is nil.
	done func(name string, took time.Duration, err error)
	ran  map[string]bool
}

// call runs the seeder with ctx, unless it already ran in the run.
func (run *seedRun) call(ctx context.Context, seeder Seeder) error {
	if run.ran[seeder.Name] {
		return nil
	}
	run.ran[seeder.Name] = true
	start := time.Now()
	runCtx := ctx
	if seeder.WithoutEvents {
		runCtx = event.Muted(runCtx)
	}
	err := seeder.Run(runCtx)
	if run.done != nil {
		run.done(seeder.Name, time.Since(start), err)
	}

	return err
}

// seeding starts a seeding run in ctx, with a faker that the run's
// factories share, unless ctx has one, such as a test's.
func (a *App) seeding(ctx context.Context, done func(name string, took time.Duration, err error)) (context.Context, *seedRun) {
	run := &seedRun{app: a, done: done, ran: map[string]bool{}}
	ctx = factory.WithFaker(ctx, factory.FakerOf(ctx))

	return context.WithValue(ctx, seedRunKey{}, run), run
}
