package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// What a task runs.
type kind int

const (
	runFunc kind = iota
	runCommand
	runProgram
	runShell
	runJob
)

// Task represents a single scheduled function, command, program, shell script,
// or job. Methods on [Schedule] return a *Task whose configuration methods
// return the same *Task so calls can be chained:
//
//	s.Command("emails:send").Weekdays().At("08:00").WithoutOverlapping()
//
// The scheduler evaluates frequencies and time windows in UTC. By default a
// task runs every minute. Configuration errors, such as an invalid time of day, are
// reported by [Schedule.Check] and prevent the application from booting.
type Task struct {
	kind kind
	// name is the task's name in schedule:list, events, and the log: the
	// name it was given, or else its command line or job type.
	name       string
	named      bool
	command    string
	args       []string
	run        func(ctx context.Context) error
	job        any
	queue      string
	connection string

	fields [5]string
	repeat time.Duration

	blocking     bool
	onOneRunner  bool
	overlapFor   time.Duration
	environments []string
	windows      []window
	when, skip   []func(ctx context.Context) (bool, error)

	before []func(ctx context.Context) error
	after  []hook

	output       string
	appendOutput bool

	// invalid is the first mistake in the task's definition.
	invalid string
}

type hook struct {
	on  func(succeeded bool) bool
	run func(ctx context.Context, result Result) error
}

func newTask(kind kind, name string) *Task {
	return &Task{kind: kind, name: name, fields: [5]string{"*", "*", "*", "*", "*"}}
}

func (t *Task) fail(format string, args ...any) *Task {
	if t.invalid == "" {
		t.invalid = fmt.Sprintf(format, args...)
	}

	return t
}

// Name sets the task name shown in schedule:list, dispatched events, and logs,
// overriding the default command line or job type name.
func (t *Task) Name(name string) *Task {
	t.name, t.named = name, true

	return t
}

// OnQueue dispatches a scheduled job onto the named queue instead of the job's
// or connection's default queue. It applies only to tasks registered with
// [Schedule.Job].
func (t *Task) OnQueue(queue string) *Task {
	t.queue = queue

	return t
}

// OnConnection dispatches a scheduled job onto the named queue connection
// instead of the job's or application's default connection. It applies only to
// tasks registered with [Schedule.Job].
func (t *Task) OnConnection(connection string) *Task {
	t.connection = connection

	return t
}

// Blocking makes tasks registered after this one wait for it and its hooks to
// finish before they start. It does not wait for tasks registered earlier.
func (t *Task) Blocking() *Task {
	t.blocking = true

	return t
}

// OnOneRunner ensures that only one server running the scheduler executes the
// task and its sub-minute repeats during a given minute. The first server to
// reach the task acquires a cache lock for that minute, and other servers skip
// it, so all servers must share a cache store such as the database or Redis
// store. To prevent a long run from overlapping the next minute, also call
// [Task.WithoutOverlapping].
//
// Servers identify a task by its name, schedule, and command line. If you
// schedule the same function or job type more than once with different
// arguments, give each task a distinct name with [Task.Name].
func (t *Task) OnOneRunner() *Task {
	t.onOneRunner = true

	return t
}

// WithoutOverlapping skips a scheduled run when a previous run of the same
// task is still in progress. The run holds a cache lock that expires after 24
// hours in case the process crashes, and schedule:clear-cache releases it
// manually.
func (t *Task) WithoutOverlapping() *Task {
	return t.WithoutOverlappingFor(24 * time.Hour)
}

// WithoutOverlappingFor skips a scheduled run while a previous run is still in
// progress, holding a cache lock that expires after d. Choose a duration
// longer than the task's maximum runtime, because another run can start once
// the lock expires. Passing a duration less than or equal to zero causes
// [Schedule.Check] to fail.
func (t *Task) WithoutOverlappingFor(d time.Duration) *Task {
	if d <= 0 {
		return t.fail("the overlap lock needs a lifetime longer than zero, but it was given %s", d)
	}
	t.overlapFor = d

	return t
}

// Environments restricts the task to run only when APP_ENV matches one of the
// given environment names, such as "staging" or "production".
func (t *Task) Environments(environments ...string) *Task {
	t.environments = environments

	return t
}

// Between restricts the task to run only between start and end, inclusive,
// formatted as 24-hour times such as "08:00" and "17:00". The window may cross
// midnight, such as "23:00" to "04:00".
func (t *Task) Between(start, end string) *Task {
	return t.window(start, end, true)
}

// UnlessBetween skips the task between start and end, inclusive, using the
// same 24-hour time format as [Task.Between].
func (t *Task) UnlessBetween(start, end string) *Task {
	return t.window(start, end, false)
}

func (t *Task) window(start, end string, inside bool) *Task {
	from, err := parseTime(start)
	if err != nil {
		return t.fail("%v", err)
	}
	to, err := parseTime(end)
	if err != nil {
		return t.fail("%v", err)
	}
	t.windows = append(t.windows, window{from, to, inside})

	return t
}

// When adds a condition that must return true for the task to run. All When
// checks must pass before the task starts, and returning an error marks the
// task as failed.
func (t *Task) When(check func(ctx context.Context) (bool, error)) *Task {
	t.when = append(t.when, check)

	return t
}

// Skip adds a condition that skips the task when it returns true. Skip checks
// run after [Task.When] checks, and returning an error marks the task as
// failed.
func (t *Task) Skip(check func(ctx context.Context) (bool, error)) *Task {
	t.skip = append(t.skip, check)

	return t
}

// Before registers a hook to run immediately before the task. If the hook
// returns an error, the task is marked as failed and its body does not run.
func (t *Task) Before(run func(ctx context.Context) error) *Task {
	t.before = append(t.before, run)

	return t
}

// After registers a hook to run after the task finishes, whether it succeeded
// or failed. Hooks run in registration order, and an error from one hook does
// not stop later hooks from running.
func (t *Task) After(run func(ctx context.Context, result Result) error) *Task {
	t.after = append(t.after, hook{func(bool) bool { return true }, run})

	return t
}

// OnSuccess registers a hook to run after the task succeeds. Hooks run in
// registration order, and an error from one hook does not stop later hooks
// from running.
func (t *Task) OnSuccess(run func(ctx context.Context, result Result) error) *Task {
	t.after = append(t.after, hook{func(succeeded bool) bool { return succeeded }, run})

	return t
}

// OnFailure registers a hook to run after the task fails. Hooks run in
// registration order, and an error from one hook does not stop later hooks
// from running.
func (t *Task) OnFailure(run func(ctx context.Context, result Result) error) *Task {
	t.after = append(t.after, hook{func(succeeded bool) bool { return !succeeded }, run})

	return t
}

// SendOutputTo writes the combined stdout and stderr of a command, program, or
// shell task to path, truncating any existing contents. Relative paths resolve
// against the application's base path, and the parent directory must already
// exist. Without an output file, output goes to [Config.Output] or is
// discarded.
func (t *Task) SendOutputTo(path string) *Task {
	t.output, t.appendOutput = path, false

	return t
}

// AppendOutputTo appends the combined stdout and stderr of a command, program,
// or shell task to path, creating the file if it does not exist. Relative
// paths resolve against the application's base path, and the parent directory
// must already exist.
func (t *Task) AppendOutputTo(path string) *Task {
	t.output, t.appendOutput = path, true

	return t
}

// check returns the first reason the task can't run.
func (t *Task) check(commands []string) error {
	problem := t.invalid
	switch {
	case problem != "":
	case t.kind == runFunc && t.name == "":
		problem = "a function needs a name"
	case (t.kind == runFunc || t.kind == runJob) && t.output != "":
		problem = "only commands, programs, and shell commands have output to send to a file: log from a function or job instead"
	case t.kind != runJob && (t.queue != "" || t.connection != ""):
		problem = "OnQueue and OnConnection only apply to jobs scheduled with Schedule.Job"
	case t.kind == runCommand && strings.HasPrefix(t.command, "schedule:"):
		problem = "the scheduler's commands can't be scheduled"
	case t.kind == runCommand && !slices.Contains(commands, t.command):
		problem = fmt.Sprintf("the application has no command named %s", t.command)
	}
	if problem == "" {
		if _, err := parseExpression(t.expression()); err != nil {
			problem = err.Error()
		}
	}
	if problem != "" {
		return fmt.Errorf("schedule: the task %s: %s", t.name, problem)
	}

	return nil
}

func (t *Task) expression() string {
	return strings.Join(t.fields[:], " ")
}

// parsed returns the task's expression, which check has parsed before.
func (t *Task) parsed() expression {
	e, _ := parseExpression(t.expression())

	return e
}

// due reports whether the task runs in the minute that starts at minute.
func (t *Task) due(minute time.Time, environment string) bool {
	if len(t.environments) > 0 && !slices.Contains(t.environments, environment) {
		return false
	}

	return t.parsed().matches(minute)
}

// next returns when the task runs next after now, counting its repeats in
// the current minute.
func (t *Task) next(now time.Time) (time.Time, bool) {
	e := t.parsed()
	if t.repeat > 0 && e.matches(now) {
		if next := now.Truncate(t.repeat).Add(t.repeat); e.matches(next) {
			return next, true
		}
	}

	return e.next(now)
}

// lockName is the name of the task's locks, which every server must work
// out the same way for the same task.
func (t *Task) lockName() string {
	hash := sha256.New()
	write := func(value string) {
		binary.Write(hash, binary.BigEndian, uint64(len(value)))
		hash.Write([]byte(value))
	}
	write(t.expression())
	write("") // Preserve lock keys for tasks that already used the default UTC schedule.
	write(t.repeat.String())
	write(t.name)
	write(fmt.Sprint(t.kind))
	write(t.command)
	for _, arg := range t.args {
		write(arg)
	}

	return "framework/schedule-" + hex.EncodeToString(hash.Sum(nil))
}

// overlapKey is the name of the task's WithoutOverlapping lock.
func (t *Task) overlapKey() string {
	return t.lockName() + ":overlap"
}

func (t *Task) info() TaskInfo {
	return TaskInfo{
		kind: t.kind, Name: t.name, Command: t.command, Args: t.args, Expression: t.expression(),
		Repeat: t.repeat, Environments: t.environments, OnOneRunner: t.onOneRunner,
	}
}

// A window is a span of the day that Between or UnlessBetween names.
type window struct {
	start, end int
	inside     bool
}

// admits reports whether the UTC minute falls within the allowed window.
func (w window) admits(minute time.Time) bool {
	at := minute.Hour()*60 + minute.Minute()
	within := w.start <= at && at <= w.end
	if w.start > w.end {
		within = at >= w.start || at <= w.end
	}

	return within == w.inside
}

// parseTime returns a time of day such as 13:00 as minutes after midnight.
func parseTime(text string) (int, error) {
	at, err := time.Parse("15:04", text)
	if err != nil {
		return 0, fmt.Errorf("the time %q isn't a time of day such as 13:00", text)
	}

	return at.Hour()*60 + at.Minute(), nil
}
