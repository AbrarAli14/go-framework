package schedule

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/callsite"
	"go.laravel.com/internal/querylog"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/internal/values"
)

// Run executes all tasks due in the current minute, waits for every started
// task to finish, and returns the count of due tasks along with an error if
// any task failed.
//
// Due tasks start in registration order and run concurrently, except that a
// [Task.Blocking] task finishes before later tasks start. Sub-minute tasks
// keep Run active for the remainder of the minute and repeat on their
// configured interval. If a previous repeat is still running when the next one
// comes due, that repeat is skipped. When ctx is canceled or
// [Schedule.Interrupt] is called, Run stops starting new tasks or repeats and
// waits for in-flight tasks to finish with an uncanceled context. If report is
// non-nil, it is called with each completed or failed task's [Result].
//
// The current minute is read from the application clock carried by ctx, so
// time travel in tests runs the tasks due at the simulated time. Sub-minute
// repeats wait in real time for the remainder of that minute.
//
// If a task fails, Run logs and reports the error and continues running the
// remaining due tasks. Missed minutes are not replayed.
func (s *Schedule) Run(ctx context.Context, report func(Result)) (due int, err error) {
	now := scope.Now(ctx)
	minute := now.UTC().Truncate(time.Minute)
	end := time.Now().Add(minute.Add(time.Minute).Sub(now))

	var tasks []*Task
	for _, task := range s.tasks {
		if task.due(minute, s.config.Environment) {
			tasks = append(tasks, task)
		}
	}

	r := &run{schedule: s, minute: minute, report: report, active: map[*Task]bool{}, won: map[*Task]bool{}}
	work := context.WithoutCancel(ctx)

	interrupt := &interruption{schedule: s}
	if slices.ContainsFunc(tasks, func(task *Task) bool { return task.repeat > 0 }) {
		interrupt.sent(ctx)
	}

	next := map[*Task]time.Time{}
	for _, task := range tasks {
		if ctx.Err() != nil {
			break
		}
		if task.repeat > 0 {
			next[task] = time.Now().Add(task.repeat)
		}
		r.start(work, task)
	}

	for len(next) > 0 && ctx.Err() == nil {
		at := end
		for _, when := range next {
			if when.Before(at) {
				at = when
			}
		}
		if !at.Before(end) {
			break
		}

		timer := time.NewTimer(min(time.Until(at), interruptPoll))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil || interrupt.sent(ctx) {
			break
		}

		now := time.Now()
		for _, task := range tasks {
			if when, ok := next[task]; ok && !when.After(now) && now.Before(end) && ctx.Err() == nil {
				next[task] = now.Add(task.repeat)
				r.start(work, task)
			}
		}
	}

	r.running.Wait()
	if r.failed {
		err = errors.New("schedule: a scheduled task failed")
	}

	return len(tasks), err
}

const (
	// interruptKey is the cache key of [Schedule.Interrupt]'s signal.
	interruptKey = "laravel:schedule-interrupt"
	// interruptPoll is how often a run with sub-minute tasks checks for
	// the signal.
	interruptPoll = time.Second
)

// Interrupt signals every running [Schedule.Run] sharing the schedule's cache
// to stop starting further repeats of sub-minute tasks. Each active run waits
// for in-flight tasks to finish and observes the signal within one second.
// Runs started after Interrupt are not affected. The schedule:interrupt
// command calls Interrupt during deploys so the previous release stops
// repeating tasks.
func (s *Schedule) Interrupt(ctx context.Context) error {
	// The signal outlasts every run that it interrupts.
	return s.config.Cache.Put(ctx, interruptKey, time.Now().Format(time.RFC3339Nano), time.Hour)
}

// An interruption watches for [Schedule.Interrupt]'s signal during one run.
type interruption struct {
	schedule    *Schedule
	read        bool
	startedWith string
}

// sent reports whether a new signal arrived since the first successful
// check.
func (i *interruption) sent(ctx context.Context) bool {
	signal, ok, err := i.schedule.config.Cache.Get[string](telemetry.Untraced(querylog.Quiet(ctx)), interruptKey)
	switch {
	case err != nil:
		i.schedule.config.Logger.WarnContext(ctx, "the scheduler couldn't read the interrupt signal from the cache", "error", err)

		return false
	case !i.read:
		i.read, i.startedWith = true, signal

		return false
	}

	// A signal that expired or that cache:clear removed doesn't interrupt.
	return ok && signal != i.startedWith
}

// A run is one call of [Schedule.Run].
type run struct {
	schedule *Schedule
	minute   time.Time
	report   func(Result)
	running  sync.WaitGroup

	mu     sync.Mutex
	active map[*Task]bool
	// won holds the outcome of each OnOneRunner task's lock, which the
	// task's repeats within the minute share.
	won    map[*Task]bool
	failed bool
}

// start runs the task, unless its previous run is still in progress. A
// blocking task finishes before start returns.
func (r *run) start(ctx context.Context, task *Task) {
	r.mu.Lock()
	if r.active[task] {
		r.mu.Unlock()
		return
	}
	r.active[task] = true
	r.mu.Unlock()

	done := make(chan struct{})
	r.running.Go(func() {
		defer close(done)
		failed := r.attempt(ctx, task)

		r.mu.Lock()
		defer r.mu.Unlock()
		r.active[task] = false
		r.failed = r.failed || failed
	})
	if task.blocking {
		<-done
	}
}

// attempt runs the task once, if nothing stops it, and reports whether it
// or a listener failed.
func (r *run) attempt(ctx context.Context, task *Task) (failed bool) {
	if unit := r.schedule.config.Unit; unit != nil {
		ctx = unit(ctx)
	}
	ctx = values.WithEntry(ctx, slog.String("task", task.name))
	info := task.info()

	admitted, release, err := r.admit(ctx, task)
	if err == nil && !admitted {
		return r.emit(ctx, TaskSkipped{Task: info})
	}

	// A task is a span inside schedule:run's, or starts a trace of its own
	// under schedule:work, which is long-running and has no span.
	var span trace.Span
	if tracer := telemetry.Tracer(ctx); tracer != nil {
		ctx, span = tracer.Start(ctx, task.name)
	}
	result, fromWork := Result{Task: info, ExitCode: -1, Err: err}, false
	if err == nil {
		failed = r.emit(ctx, TaskStarting{Task: info})
		result = task.execute(ctx, r.schedule.config)
		fromWork = result.Err != nil
		if err := release(); err != nil && result.Err == nil {
			result.Err = err
		}
		failed = r.emit(ctx, TaskFinished{Result: result}) || failed
	}
	if result.Err != nil {
		r.reportFailure(ctx, task, result.Err, fromWork)
		r.emit(ctx, TaskFailed{Result: result})
		failed = true
	}
	if r.report != nil {
		r.report(result)
	}
	if span != nil {
		switch {
		case result.Err != nil:
			telemetry.End(span, result.Err)
		case failed:
			telemetry.End(span, telemetry.Failure{Type: "_OTHER", Description: "a listener of the task failed"})
		default:
			span.End()
		}
	}

	return failed
}

// reportFailure reports a task's error to the application that ctx carries,
// which logs it and passes it to its Errors.Report hook. A command or
// program that exited with a status other than 0 is only logged, as is
// every error when ctx carries no application. Its location is where the
// task panicked, or else where a function task is declared when its work
// failed with err.
func (r *run) reportFailure(ctx context.Context, task *Task, err error, fromWork bool) {
	var attrs []any
	var at string
	if panicked, isPanic := errors.AsType[*PanicError](err); isPanic {
		at = callsite.Location(panicked.Stack)
		attrs = append(attrs, "stack", string(panicked.Stack))
	} else if fromWork && task.kind == runFunc {
		at = callsite.Declared(task.run)
	}
	if at != "" {
		attrs = append(attrs, "location", at)
	}
	app, ok := scope.Find[interface {
		ReportFailure(ctx context.Context, err error, attrs ...any)
	}](ctx)
	if _, exited := errors.AsType[*ExitError](err); exited || !ok {
		r.schedule.config.Logger.ErrorContext(telemetry.LoggingError(ctx, err), err.Error(), attrs...)
		return
	}
	app.ReportFailure(ctx, err, attrs...)
}

// admit checks the task's constraints and takes its locks. release
// releases its overlap lock once it has run.
func (r *run) admit(ctx context.Context, task *Task) (admitted bool, release func() error, err error) {
	release = func() error { return nil }
	if ok, err := task.passes(ctx, r.minute); err != nil || !ok {
		return false, release, err
	}

	if task.overlapFor > 0 {
		lock := r.schedule.config.Cache.Lock(task.overlapKey(), task.overlapFor)
		ok, err := lock.Acquire(ctx)
		if err != nil || !ok {
			return false, release, err
		}
		release = func() error {
			_, err := lock.Release(ctx)

			return err
		}
	}

	if task.onOneRunner {
		won, err := r.elect(ctx, task)
		if err != nil || !won {
			return false, release, errors.Join(err, release())
		}
	}

	return true, release, nil
}

// elect takes the task's lock for the minute, which the first server to
// reach the task wins. The lock outlasts the run, so a server that reaches
// the task late in the minute doesn't run it again. A task's repeats never
// overlap within a run, so only one of them elects at a time.
func (r *run) elect(ctx context.Context, task *Task) (bool, error) {
	r.mu.Lock()
	won, decided := r.won[task]
	r.mu.Unlock()
	if decided {
		return won, nil
	}
	name := fmt.Sprintf("%s:%d", task.lockName(), r.minute.Unix()/60)
	won, err := r.schedule.config.Cache.Lock(name, time.Hour).Acquire(ctx)
	if err == nil {
		r.mu.Lock()
		r.won[task] = won
		r.mu.Unlock()
	}

	return won, err
}

// emit dispatches a scheduler event, and reports whether a listener
// failed. Its error is logged, since nothing waits for it.
func (r *run) emit(ctx context.Context, e any) bool {
	events := r.schedule.config.Events
	if events == nil {
		return false
	}
	if err := events.Dispatch(ctx, e); err != nil {
		r.schedule.config.Logger.ErrorContext(telemetry.LoggingError(ctx, err), err.Error(), "event", fmt.Sprintf("%T", e))

		return true
	}

	return false
}

// passes reports whether the task's windows and checks let it run in the
// minute.
func (t *Task) passes(ctx context.Context, minute time.Time) (bool, error) {
	for _, w := range t.windows {
		if !w.admits(minute) {
			return false, nil
		}
	}
	for _, check := range t.when {
		if ok, err := recovered(ctx, check); err != nil || !ok {
			return false, err
		}
	}
	for _, check := range t.skip {
		if skip, err := recovered(ctx, check); err != nil || skip {
			return false, err
		}
	}

	return true, nil
}

// execute runs the task's Before hooks, the task, and its other hooks.
func (t *Task) execute(ctx context.Context, config Config) Result {
	started := time.Now()
	code, err := 0, error(nil)
	for _, before := range t.before {
		if err = safely(ctx, before); err != nil {
			break
		}
	}
	if err == nil {
		code, err = t.perform(ctx, config)
	}
	if err != nil && code == 0 {
		code = -1
	}

	result := Result{Task: t.info(), ExitCode: code, Err: err, Duration: time.Since(started)}
	if t.output != "" {
		result.Output = config.path(t.output)
	}

	var hookErrs []error
	for _, h := range t.after {
		if !h.on(result.Succeeded()) {
			continue
		}
		if err := safely(ctx, func(ctx context.Context) error { return h.run(ctx, result) }); err != nil {
			config.Logger.ErrorContext(telemetry.LoggingError(ctx, err), err.Error())
			hookErrs = append(hookErrs, err)
		}
	}
	if result.Err == nil {
		result.Err = errors.Join(hookErrs...)
	}

	return result
}

// perform runs the task's work, and returns its exit status.
func (t *Task) perform(ctx context.Context, config Config) (int, error) {
	switch t.kind {
	case runFunc:
		return 0, safely(ctx, t.run)
	case runJob:
		return 0, config.Dispatch(ctx, t.job, t.connection, t.queue)
	}

	output, err := t.openOutput(config)
	if err != nil {
		return -1, err
	}
	var w io.Writer
	switch {
	case output != nil:
		defer output.Close()
		w = output
	case config.Output != nil:
		if fallback := config.Output(); fallback != nil {
			defer fallback.Close()
			w = fallback
		}
	}

	if t.kind == runCommand {
		code, err := config.RunCommand(ctx, append([]string{t.command}, t.args...), w)
		if err == nil && code != 0 {
			err = &ExitError{Code: code}
		}

		return code, err
	}

	var cmd *exec.Cmd
	switch {
	case t.kind == runProgram:
		cmd = exec.Command(t.command, t.args...)
	case runtime.GOOS == "windows":
		cmd = exec.Command("cmd", "/C", t.command)
	default:
		cmd = exec.Command("sh", "-c", t.command)
	}
	cmd.Dir = config.BasePath
	if traceEnv := telemetry.Env(ctx); len(traceEnv) > 0 {
		cmd.Env = append(os.Environ(), traceEnv...)
	}
	if w != nil {
		cmd.Stdout, cmd.Stderr = w, w
	}
	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), &ExitError{Code: exit.ExitCode()}
	}

	return 0, err
}

func (t *Task) openOutput(config Config) (*os.File, error) {
	if t.output == "" {
		return nil, nil
	}
	mode := os.O_TRUNC
	if t.appendOutput {
		mode = os.O_APPEND
	}

	return os.OpenFile(config.path(t.output), os.O_CREATE|os.O_WRONLY|mode, 0o644)
}

func (c Config) path(name string) string {
	if filepath.IsAbs(name) {
		return name
	}

	return filepath.Join(c.BasePath, name)
}

// ExitError reports that a scheduled command or external program exited with a
// non-zero status code or was terminated by a signal.
type ExitError struct {
	// Code is the process exit status, or -1 if the process was terminated by
	// a signal.
	Code int
}

// Error returns a message describing the exit status or signal termination.
func (e *ExitError) Error() string {
	if e.Code < 0 {
		return "schedule: a signal ended the process"
	}

	return fmt.Sprintf("schedule: the process exited with status %d", e.Code)
}

// TraceSummary describes the exit by its status.
func (e *ExitError) TraceSummary() (string, string) {
	if e.Code < 0 {
		return "signal", "the process exited with a signal"
	}

	return strconv.Itoa(e.Code), fmt.Sprintf("exited with code %d", e.Code)
}

// PanicError reports that a scheduled function, check, or hook panicked.
type PanicError struct {
	// Value is the recovered panic value.
	Value any
	// Stack is the stack trace of the goroutine that panicked.
	Stack []byte
}

// Error returns a message containing the recovered panic value.
func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// recovered calls fn, and returns a panic in it as a [PanicError].
func recovered[T any](ctx context.Context, fn func(ctx context.Context) (T, error)) (value T, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = &PanicError{Value: r, Stack: callsite.Stack()}
		}
	}()

	return fn(ctx)
}

// safely calls fn, and returns a panic in it as a [PanicError].
func safely(ctx context.Context, fn func(ctx context.Context) error) error {
	_, err := recovered(ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, fn(ctx) })

	return err
}

// Listed describes a scheduled task for schedule:list, including its next run
// time and overlap lock status.
type Listed struct {
	TaskInfo
	// Next is the next time the task is scheduled in UTC, or
	// the zero [time.Time] if the expression does not match within four years.
	Next time.Time
	// WithoutOverlapping reports whether the task uses an overlap lock to
	// prevent concurrent runs.
	WithoutOverlapping bool
	// Locked reports whether a run of the task currently holds its overlap
	// lock.
	Locked bool
	// Named reports whether the task has an explicit name rather than one
	// derived from its command line or job type.
	Named bool
}

// List returns each scheduled task along with its next run time after now and
// whether its overlap lock is currently held.
func (s *Schedule) List(ctx context.Context, now time.Time) ([]Listed, error) {
	now = now.UTC()
	listed := make([]Listed, len(s.tasks))
	for i, task := range s.tasks {
		listed[i].TaskInfo = task.info()
		listed[i].Next, _ = task.next(now)
		listed[i].Named = task.named
		if task.overlapFor > 0 {
			listed[i].WithoutOverlapping = true
			locked, err := s.locked(ctx, task)
			if err != nil {
				return nil, err
			}
			listed[i].Locked = locked
		}
	}

	return listed, nil
}

// ClearLocks forcefully releases any held overlap locks across the schedule's
// tasks and returns the names of the tasks whose locks were cleared.
func (s *Schedule) ClearLocks(ctx context.Context) ([]string, error) {
	var cleared []string
	seen := map[string]bool{}
	for _, task := range s.tasks {
		if task.overlapFor == 0 {
			continue
		}
		key := task.overlapKey()
		if seen[key] {
			continue
		}
		seen[key] = true
		lock := s.config.Cache.RestoreLock(key, "")
		locked, err := lock.IsLocked(ctx)
		if err != nil {
			return cleared, err
		}
		if !locked {
			continue
		}
		if err := lock.ForceRelease(ctx); err != nil {
			return cleared, err
		}
		cleared = append(cleared, task.name)
	}

	return cleared, nil
}

func (s *Schedule) locked(ctx context.Context, task *Task) (bool, error) {
	return s.config.Cache.RestoreLock(task.overlapKey(), "").IsLocked(ctx)
}
