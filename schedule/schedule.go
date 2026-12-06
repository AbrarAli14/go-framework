// Package schedule defines recurring application tasks, such as a nightly
// report or an hourly cleanup, in Go rather than in separate cron entries.
//
// Define your tasks in the function assigned to the Schedule field of
// [laravel.Options]. That function receives a [*Schedule] and a context
// carrying the application:
//
//	func Schedule(ctx context.Context, s *schedule.Schedule) {
//		s.Call("prune-recent-users", func(ctx context.Context) error {
//			_, err := db.Table("recent_users").Delete(ctx)
//
//			return err
//		}).Daily()
//
//		s.Command("emails:send --force").Weekdays().At("08:00")
//	}
//
// Register tasks with [Schedule.Call], [Schedule.Command], [Schedule.Exec],
// [Schedule.Shell], or [Schedule.Job], and configure their timing and options
// on the returned [*Task].
//
// The schedule:run command calls [Schedule.Run] to execute tasks due in the
// current minute, so a server needs only a single cron entry running it every
// minute. During local development, run schedule:work instead.
//
// [laravel.Options]: https://pkg.go.dev/go.laravel.com#Options
package schedule

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode"

	"go.laravel.com/cache"
	"go.laravel.com/event"
)

// Schedule holds an application's scheduled tasks in the order they were
// registered. Each call adds a new task, so the same command can be scheduled
// more than once with different settings.
type Schedule struct {
	config Config
	tasks  []*Task
}

// Config configures how a [Schedule] executes its tasks. The laravel package
// constructs this automatically for applications.
type Config struct {
	// Cache stores locks for [Task.WithoutOverlapping] and [Task.OnOneRunner],
	// as well as the signal sent by [Schedule.Interrupt].
	Cache *cache.Cache
	// Events receives the lifecycle events in this package as tasks run. If
	// nil, no events are dispatched.
	Events *event.Dispatcher
	// Logger receives errors reported by tasks and hooks. If nil, [New] uses
	// [slog.Default].
	Logger *slog.Logger
	// Environment is the application's current environment name, matched
	// against [Task.Environments].
	Environment string
	// BasePath is the working directory for external programs and the base
	// directory for relative output file paths.
	BasePath string
	// Commands lists the registered console command names that
	// [Schedule.Command] may schedule.
	Commands []string
	// RunCommand runs the application command args[0] with the remaining
	// arguments, writing its output to output when non-nil, and returns its
	// exit status.
	RunCommand func(ctx context.Context, args []string, output io.Writer) (int, error)
	// Dispatch pushes a job onto the application's queue, using connection and
	// queue when non-empty to override the job's defaults.
	Dispatch func(ctx context.Context, job any, connection, queue string) error
	// Output returns a fallback writer for commands, programs, and shell
	// scripts that do not configure an output file, such as Laravel Cloud's
	// logs stream. Return nil, or leave Output nil, to discard that output.
	Output func() io.WriteCloser
	// Unit wraps ctx to start a fresh unit of work for each task run, such as
	// resetting per-run feature values and laravel.Once caches. If nil, tasks
	// run with the context passed to [Schedule.Run].
	Unit func(ctx context.Context) context.Context
}

// New returns an empty [Schedule] configured with config.
func New(config Config) *Schedule {
	if config.Logger == nil {
		config.Logger = slog.Default()
	}

	return &Schedule{config: config}
}

// UseCache configures the schedule to store locks for
// [Task.WithoutOverlapping], [Task.OnOneRunner], and [Schedule.Interrupt] in c
// instead of the application's default cache. Use this when CACHE_STORE points
// to a single-process store:
//
//	s.UseCache(cache.Use("database"))
//
// UseCache applies to every task on the schedule regardless of whether it is
// called before or after registering tasks.
func (s *Schedule) UseCache(c *cache.Cache) {
	s.config.Cache = c
}

// Cache returns the cache used for task locks and the interrupt signal.
func (s *Schedule) Cache() *cache.Cache {
	return s.config.Cache
}

// Call schedules a Go function under the given name, which appears in
// schedule:list, dispatched events, and logs:
//
//	s.Call("prune-recent-users", func(ctx context.Context) error {
//		_, err := db.Table("recent_users").Delete(ctx)
//
//		return err
//	}).Daily()
//
// The function runs inside the schedule:run process, so a deploy can stop it
// partway through. For work that takes more than a few seconds, dispatch a
// queued job from the function or schedule it with [Schedule.Job]. Returning
// an error or panicking marks the task as failed.
func (s *Schedule) Call(name string, run func(ctx context.Context) error) *Task {
	task := newTask(runFunc, name)
	task.run, task.named = run, true

	return s.add(task)
}

// Command schedules one of the application's console commands. Pass line as
// you would type it after "go run .". It is split into words using POSIX
// quoting rules without invoking a shell, so variables like $HOME and globs
// like * remain literal. Any extra args are appended verbatim, which makes
// them safe for runtime values:
//
//	s.Command("emails:send Taylor --force").DailyAt("08:00")
//	s.Command("backup:run --disk", config.From(ctx).Filesystems.Default).Daily()
//
// During schedule:run, the command runs in a child process of the application
// with --no-interaction in the application's base path. In tests, it runs in
// the current process.
func (s *Schedule) Command(line string, args ...string) *Task {
	line = strings.TrimSpace(line)
	words, err := split(line)
	task := newTask(runCommand, line)
	if err != nil {
		task.fail("the command line %q %v", line, err)
	} else if len(words) == 0 {
		task.fail("the command line is empty")
	} else {
		task.command, task.args = words[0], append(words[1:], args...)
	}
	if len(args) > 0 {
		task.name = strings.TrimSpace(line + " " + strings.Join(quoted(args), " "))
	}

	return s.add(task)
}

// Exec schedules an external program to run directly without a shell, using
// the given arguments, in the application's base path:
//
//	s.Exec("node", "scripts/report.js").Hourly()
func (s *Schedule) Exec(program string, args ...string) *Task {
	task := newTask(runProgram, strings.Join(quoted(append([]string{program}, args...)), " "))
	task.command, task.args = program, args

	return s.add(task)
}

// Shell schedules a command string to run through the system shell (sh -c on
// Unix and cmd /C on Windows) when you need pipes or redirects:
//
//	s.Shell("node scripts/report.js | gzip > storage/report.gz").Daily()
//
// Pass only static command strings that you control, never user input.
func (s *Schedule) Shell(script string) *Task {
	task := newTask(runShell, script)
	task.command = script

	return s.add(task)
}

// Job schedules a job to be pushed onto the application's queue for a worker
// to process:
//
//	s.Job(jobs.SendWeeklyDigest{}).WeeklyOn(time.Monday, "08:00")
func (s *Schedule) Job(job any) *Task {
	task := newTask(runJob, fmt.Sprintf("%T", job))
	task.job = job

	return s.add(task)
}

func (s *Schedule) add(task *Task) *Task {
	s.tasks = append(s.tasks, task)

	return task
}

// Check validates every registered task and returns a joined error describing
// any invalid configuration, such as a malformed time of day or an unknown
// command name.
func (s *Schedule) Check() error {
	var errs []error
	for _, task := range s.tasks {
		errs = append(errs, task.check(s.config.Commands))
	}

	return errors.Join(errs...)
}

// Tasks returns a snapshot of the schedule's tasks in the order they were
// registered.
func (s *Schedule) Tasks() []TaskInfo {
	infos := make([]TaskInfo, len(s.tasks))
	for i, task := range s.tasks {
		infos[i] = task.info()
	}

	return infos
}

// split splits a command line into words as a POSIX shell does, without
// expanding anything. A word that starts with # starts a comment.
func split(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	var quote rune
	escaped := false
	for _, r := range line {
		switch {
		case escaped:
			// Inside double quotes, a backslash escapes only $, `, ", \, and a
			// newline. Before anything else it stays, as in C:\data.
			if quote == '"' && !strings.ContainsRune("$`\"\\\n", r) {
				word.WriteRune('\\')
			}
			word.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escaped = true
			default:
				word.WriteRune(r)
			}
		case r == '\\':
			escaped, inWord = true, true
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case unicode.IsSpace(r):
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case r == '#' && !inWord:
			return words, nil
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("has an unmatched quote or escape")
	}
	if inWord {
		words = append(words, word.String())
	}

	return words, nil
}

// quoted quotes the arguments that a shell would split or expand.
func quoted(args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		if arg != "" && !strings.ContainsFunc(arg, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./:=,@%+", r)
		}) {
			out[i] = arg
			continue
		}
		out[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}

	return out
}
