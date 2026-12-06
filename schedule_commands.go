package laravel

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/internal/cloud"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/internal/terminal"
	"go.laravel.com/schedule"
	"go.laravel.com/str"
)

// buildSchedule builds the application's schedule from the packages' and
// its own schedule functions, and checks every task.
func (a *App) buildSchedule(define ...func(ctx context.Context, s *schedule.Schedule)) error {
	var names []string
	for _, command := range a.commands("") {
		names = append(append(names, command.Name()), aliases(command)...)
	}

	a.schedule = schedule.New(schedule.Config{
		Cache:       a.cache,
		Events:      a.events,
		Logger:      a.kernel.Logger,
		Environment: string(a.Config().App.Env),
		BasePath:    a.Config().App.BasePath,
		Commands:    names,
		RunCommand:  a.runScheduledCommand,
		Output:      a.scheduledOutput(),
		Unit:        a.Context,
		Dispatch: func(ctx context.Context, job any, connection, queue string) error {
			q := a.queue
			if connection != "" {
				q = q.Connection(connection)
			}
			if queue != "" {
				q = q.OnQueue(queue)
			}
			_, err := q.Dispatch(ctx, job)

			return err
		},
	})
	ctx := a.Context(context.Background())
	for _, define := range define {
		if define != nil {
			define(ctx, a.schedule)
		}
	}
	if c := a.schedule.Cache(); c != nil {
		a.schedule.UseCache(c.Resolve(ctx))
	}

	return a.schedule.Check()
}

// scheduledOutput returns where a task without an output file writes: on
// Laravel Cloud, a connection of its own to Cloud's socket, so the Logs page
// shows what the task prints. Elsewhere it's nil, which discards it.
func (a *App) scheduledOutput() func() io.WriteCloser {
	cfg := a.Config()
	if !cfg.App.Cloud {
		return nil
	}

	return func() io.WriteCloser {
		conn, err := cloud.Dial(cfg.Cloud.Socket)
		if err != nil {
			return nil
		}

		return conn
	}
}

// runScheduledCommand runs a scheduled command in a new process of the
// application, or in this process in a test, whose binary has no commands.
func (a *App) runScheduledCommand(ctx context.Context, args []string, output io.Writer) (int, error) {
	args = slices.Insert(args, 1, "--no-interaction")
	if testing.Testing() {
		if output == nil {
			output = io.Discard
		}
		err := a.Call(ctx, console.New(nil, output, output), args...)
		if exit, ok := errors.AsType[*console.ExitError](err); ok {
			return exit.Code, err
		}
		if err != nil {
			return 1, err
		}

		return 0, nil
	}

	program, err := os.Executable()
	if err != nil {
		return -1, err
	}
	cmd := exec.Command(program, args...)
	cmd.Dir = a.Config().App.BasePath
	if traceEnv := telemetry.Env(ctx); len(traceEnv) > 0 {
		cmd.Env = append(os.Environ(), traceEnv...)
	}
	if output != nil {
		cmd.Stdout, cmd.Stderr = output, output
	}
	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), nil
	}

	return 0, err
}

func (a *App) scheduleCommands() []Command {
	return []Command{&scheduleRunCommand{app: a}, &scheduleWorkCommand{app: a}, &scheduleListCommand{app: a}, &scheduleClearCacheCommand{app: a}, &scheduleInterruptCommand{app: a}}
}

type scheduleRunCommand struct{ app *App }

func (*scheduleRunCommand) Name() string        { return "schedule:run" }
func (*scheduleRunCommand) Description() string { return "Run due scheduled tasks" }

func (s *scheduleRunCommand) Run(ctx context.Context, c *console.Console) error {
	return s.app.runSchedule(ctx, c, false, new(sync.Mutex))
}

// runSchedule runs the tasks due in the current minute, and prints each
// one's outcome. quietWhenIdle says nothing when no task is due, as
// schedule:work runs it every minute.
func (a *App) runSchedule(ctx context.Context, c *console.Console, quietWhenIdle bool, printMu *sync.Mutex) error {
	// Each task's run is a unit of work of its own, as Config.Unit starts.
	due, err := a.schedule.Run(a.Context(ctx), func(result schedule.Result) {
		printMu.Lock()
		defer printMu.Unlock()

		elapsed := terminal.Muted.Paint(terminal.Elapsed(result.Duration), terminal.Detect(c.Stderr()))
		if result.Succeeded() {
			c.Successf("%s  %s", result.Task.Name, elapsed)
		} else {
			c.Errorf("%s failed  %s\n%s", result.Task.Name, elapsed, result.Err)
		}
	})
	if due == 0 && !quietWhenIdle {
		c.Info("No scheduled tasks are due.")
	}
	if err != nil {
		return console.Exit(1)
	}

	return nil
}

type scheduleWorkCommand struct{ app *App }

func (*scheduleWorkCommand) Name() string        { return "schedule:work" }
func (*scheduleWorkCommand) Description() string { return "Run the scheduler every minute" }
func (*scheduleWorkCommand) LongRunning() bool   { return true }

func (cmd *scheduleWorkCommand) Run(ctx context.Context, c *console.Console) error {
	c.Info("Running scheduled tasks every minute. Press Ctrl+C to stop.")

	var printMu sync.Mutex
	var runs sync.WaitGroup
	defer runs.Wait()
	for {
		timer := time.NewTimer(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		// A run with a sub-minute task lasts the whole minute, so the next
		// minute's run starts alongside it. Each run stops starting tasks
		// once ctx ends, and waits for the ones in progress.
		runs.Go(func() { cmd.app.runSchedule(ctx, c, true, &printMu) })
	}
}

type scheduleListCommand struct {
	app *App

	asJSON bool
}

func (*scheduleListCommand) Name() string        { return "schedule:list" }
func (*scheduleListCommand) Description() string { return "List scheduled tasks" }

func (l *scheduleListCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&l.asJSON, "json", false, "Print the tasks as JSON")
}

func (l *scheduleListCommand) Run(ctx context.Context, c *console.Console) error {
	now := date.Now(ctx).UTC()
	tasks, err := l.app.schedule.List(ctx, now)
	if err != nil {
		return err
	}
	locks := slices.ContainsFunc(tasks, func(task schedule.Listed) bool { return task.OnOneRunner || task.WithoutOverlapping })
	if _, ok := l.app.schedule.Cache().Store().(*cache.MemoryStore); ok && locks {
		c.Warnf("Cache store `%s` keeps its locks in one process, so `WithoutOverlapping` and `OnOneRunner` can't see the other runs of the scheduler. Set `CACHE_STORE=database`, or call `UseCache` with a shared store.", l.app.scheduleCacheName("memory"))
	}

	if l.asJSON {
		return listScheduleJSON(c, tasks, now)
	}
	if len(tasks) == 0 {
		c.Info("No scheduled tasks found.")

		return nil
	}

	program := filepath.Base(os.Args[0])
	verbose := c.Verbosity >= console.Verbose
	repeats := slices.ContainsFunc(tasks, func(task schedule.Listed) bool { return task.Repeat > 0 })
	headers := []string{"Task"}
	if verbose {
		headers = append(headers, "Command")
	}
	headers = append(headers, "Schedule")
	if repeats {
		headers = append(headers, "Repeat")
	}
	headers = append(headers, "Next run (UTC)")

	var rows [][]string
	for _, task := range tasks {
		label := task.Name
		if task.Locked {
			label += " [locked]"
		}
		row := []string{label}
		if verbose {
			row = append(row, task.CommandLine(program))
		}
		row = append(row, task.Expression)
		if repeats {
			row = append(row, repeatLabel(task.Repeat))
		}
		next := "No occurrence within four years"
		if !task.Next.IsZero() {
			next = task.Next.Format(time.DateTime)
		}
		rows = append(rows, append(row, next))
	}
	table(c, headers, rows)

	return nil
}

func repeatLabel(d time.Duration) string {
	if d == 0 {
		return ""
	}

	return d.String()
}

// listScheduleJSON prints the tasks in the shape that Laravel's
// schedule:list --json prints them.
func listScheduleJSON(c *console.Console, tasks []schedule.Listed, now time.Time) error {
	type row struct {
		Expression       string   `json:"expression"`
		Command          string   `json:"command"`
		Description      *string  `json:"description"`
		NextDueDate      string   `json:"next_due_date"`
		NextDueDateHuman string   `json:"next_due_date_human"`
		Timezone         string   `json:"timezone"`
		HasMutex         bool     `json:"has_mutex"`
		RepeatSeconds    *int     `json:"repeat_seconds"`
		Environments     []string `json:"environments"`
		OnOneServer      bool     `json:"on_one_server"`
	}

	rows := []row{}
	for _, task := range tasks {
		if task.Next.IsZero() {
			return fmt.Errorf("scheduled task `%s` has no occurrence within four years", task.Name)
		}
		r := row{
			Expression:       task.Expression,
			Command:          task.CommandLine("app"),
			NextDueDate:      task.Next.Format("2006-01-02 15:04:05 -07:00"),
			NextDueDateHuman: fromNow(now, task.Next),
			Timezone:         "UTC",
			HasMutex:         task.Locked,
			Environments:     task.Environments,
			OnOneServer:      task.OnOneRunner,
		}
		if r.Environments == nil {
			r.Environments = []string{}
		}
		if task.Named {
			r.Description = &task.Name
		}
		if task.Repeat > 0 {
			seconds := int(task.Repeat / time.Second)
			r.RepeatSeconds = &seconds
		}
		rows = append(rows, r)
	}

	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	c.Line(string(encoded))

	return nil
}

// fromNow says how far next is from now, such as 5 minutes from now.
func fromNow(now, next time.Time) string {
	months := date.DiffInMonths(now, next)
	seconds := int(next.Sub(now) / time.Second)
	for _, unit := range []struct {
		count int
		name  string
	}{
		{months / 12, "year"}, {months, "month"}, {seconds / (7 * 86400), "week"}, {seconds / 86400, "day"},
		{seconds / 3600, "hour"}, {seconds / 60, "minute"}, {seconds, "second"},
	} {
		if unit.count > 0 {
			return fmt.Sprintf("%d %s from now", unit.count, str.Plural(unit.name, unit.count))
		}
	}

	return "0 seconds from now"
}

type scheduleClearCacheCommand struct{ app *App }

func (*scheduleClearCacheCommand) Name() string        { return "schedule:clear-cache" }
func (*scheduleClearCacheCommand) Description() string { return "Clear scheduled task overlap locks" }

func (cmd *scheduleClearCacheCommand) Run(ctx context.Context, c *console.Console) error {
	cleared, err := cmd.app.schedule.ClearLocks(ctx)
	for _, name := range cleared {
		c.Successf("Overlap lock cleared for `%s`.", name)
	}
	if err == nil && len(cleared) == 0 {
		c.Info("No overlap locks found.")
	}

	return err
}

type scheduleInterruptCommand struct{ app *App }

func (*scheduleInterruptCommand) Name() string        { return "schedule:interrupt" }
func (*scheduleInterruptCommand) Description() string { return "Interrupt the current scheduler run" }

func (cmd *scheduleInterruptCommand) Run(ctx context.Context, c *console.Console) error {
	switch cmd.app.schedule.Cache().Store().(type) {
	case cache.DiscardStore, *cache.DiscardStore:
		return fmt.Errorf("cache store `%s` keeps nothing, so no scheduler would see this; set `CACHE_STORE` to a shared store, such as `database`, or call `UseCache` with one", cmd.app.scheduleCacheName("discard"))
	case *cache.MemoryStore:
		c.Warnf("Cache store `%s` only reaches this process. Set `CACHE_STORE` to a shared store, such as `database`, or call `UseCache` with one.", cmd.app.scheduleCacheName("memory"))
	}
	if err := cmd.app.schedule.Interrupt(ctx); err != nil {
		return err
	}
	c.Success("Interrupt signal sent.")

	return nil
}

// scheduleCacheName returns the configured name of the scheduler's cache
// store, or fallback when UseCache installed another store.
func (a *App) scheduleCacheName(fallback string) string {
	if a.schedule.Cache() == a.cache {
		return cmp.Or(a.Config().Cache.Store, fallback)
	}

	return fallback
}
