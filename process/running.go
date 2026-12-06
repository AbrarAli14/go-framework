package process

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.laravel.com/internal/cause"
)

// drain is how long a run waits for the pipes to close once the process
// has exited, for programs it left running in the background that hold
// them open.
const drain = 100 * time.Millisecond

var (
	errTimedOut = errors.New("process: timed out")
	errIdle     = errors.New("process: idle")
	errStopped  = errors.New("process: stopped")
)

// Running represents an in-flight process started with [Runner.Start] or
// [Runner.StartShell]. Its standard output and standard error are drained
// continuously so the process never blocks on a full pipe.
//
// Call [Running.Wait] to await completion or [Running.Stop] to terminate the
// process gracefully. If the context passed to Start or StartShell is canceled,
// the process is killed automatically.
type Running struct {
	cmd              *Command
	process          *exec.Cmd
	output           *output
	cancel           context.CancelCauseFunc
	ensureSuccessful bool

	done   chan struct{}
	result *Result
	err    error
}

// PID returns the operating-system process ID, or 0 for a faked process.
func (r *Running) PID() int {
	if r.process == nil {
		return 0
	}

	return r.process.Process.Pid
}

// Done returns a channel that closes once the process exits and all of its
// output has been read.
func (r *Running) Done() <-chan struct{} {
	return r.done
}

// Wait blocks until the process finishes and returns its [*Result], applying
// the same error rules as [Runner.Run].
func (r *Running) Wait() (*Result, error) {
	<-r.done
	if r.err != nil {
		return nil, r.err
	}
	if r.ensureSuccessful && r.result.Failed() {
		return nil, &ExitError{Result: r.result}
	}

	return r.result, nil
}

// Stop terminates the process gracefully and returns its [*Result]. On Unix,
// Stop sends SIGTERM to the process group and escalates to SIGKILL if it is
// still running after grace elapses. On Windows, Stop kills the process
// immediately.
//
// If the process exits on its own before being killed, Stop returns its normal
// result. Stop does not enforce [Runner.EnsureSuccessful]; a killed process
// returns a result with ExitCode set to -1.
func (r *Running) Stop(grace time.Duration) (*Result, error) {
	select {
	case <-r.done:
		return r.result, r.err
	default:
	}

	if terminate(r.process) == nil {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-r.done:
			return r.result, r.err
		case <-timer.C:
		}
	}
	r.cancel(errStopped)
	<-r.done

	return r.result, r.err
}

// Signal delivers sig to the running process and, on Unix, to its entire
// process group. Faked processes ignore signals and return nil. Signal returns
// an error if the process has already finished or on Windows.
func (r *Running) Signal(sig os.Signal) error {
	if r.process == nil {
		return nil
	}
	select {
	case <-r.done:
		return fmt.Errorf("process: `%s` has already finished", r.cmd)
	default:
	}

	return signal(r.process, sig)
}

// Chunks returns an iterator over output chunks from standard output and
// standard error as they arrive, ending when the process closes its output or
// ctx is canceled.
//
// Chunks yields unread chunks in arrival order, resuming where any previous
// Chunks loop or [Running.WaitUntil] call left off. Each chunk contains
// whatever bytes the process wrote in a single read, which may be part of a
// line or multiple lines. Unread chunks remain buffered in memory until the
// Running handle is discarded.
func (r *Running) Chunks(ctx context.Context) iter.Seq[string] {
	return func(yield func(string) bool) {
		for ctx.Err() == nil {
			chunk, ok, arrived := r.output.next()
			switch {
			case ok:
				if !yield(chunk) {
					return
				}
			case arrived == nil:
				return
			default:
				select {
				case <-arrived:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// WaitUntil consumes output chunks from [Running.Chunks] until match returns
// true, such as waiting for a dev server to log that it is ready. It returns
// false if the process closes its output or ctx is canceled before a match is
// found. Because match inspects one chunk at a time, text split across chunk
// boundaries does not match.
func (r *Running) WaitUntil(ctx context.Context, match func(chunk string) bool) bool {
	for chunk := range r.Chunks(ctx) {
		if match(chunk) {
			return true
		}
	}

	return false
}

func (r *Runner) start(ctx context.Context, cmd *Command, waitable bool) (*Running, error) {
	if ctx.Err() != nil {
		return nil, ended(cmd, cause.Of(ctx))
	}
	out := &output{quietly: r.quietly, writers: [2]io.Writer{r.stdout, r.stderr}, keep: waitable}
	running := &Running{cmd: cmd, output: out, ensureSuccessful: r.ensureSuccessful, done: make(chan struct{})}
	if fake, ok := r.fake.Get(); ok {
		return running, replay(fake, running, cmd)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	process := r.execCmd(ctx, cmd, out)
	var killed atomic.Bool
	process.Cancel = func() error {
		err := kill(process)
		killed.Store(err == nil)
		return err
	}
	running.process, running.cancel = process, cancel

	var timers []*time.Timer
	if cmd.Timeout > 0 {
		timers = append(timers, time.AfterFunc(cmd.Timeout, func() { cancel(errTimedOut) }))
	}
	if cmd.IdleTimeout > 0 {
		out.idle, out.idleFor = time.AfterFunc(cmd.IdleTimeout, func() { cancel(errIdle) }), cmd.IdleTimeout
		timers = append(timers, out.idle)
	}
	stopTimers := func() {
		for _, timer := range timers {
			timer.Stop()
		}
	}

	started := time.Now()
	if err := process.Start(); err != nil {
		stopTimers()
		cancel(nil)
		return nil, startError(cmd, err)
	}

	go func() {
		waitErr := process.Wait()
		stopTimers()
		stopped := cause.Of(ctx)
		cancel(nil)

		running.result, running.err = finish(cmd, out, process.ProcessState, waitErr, killed.Load(), stopped)
		r.log(ctx, cmd, process.ProcessState, killed.Load(), running.err, started)
		out.close()
		close(running.done)
	}()

	return running, nil
}

// replay finishes a faked process with the fake's answer. A process that a
// fake can't start, or doesn't answer, fails to start.
func replay(fake Fake, running *Running, cmd *Command) error {
	defer close(running.done)
	defer running.output.close()

	res, err := fake.Run(cmd)
	var timedOut *TimeoutError
	if err != nil && !errors.As(err, &timedOut) {
		return err
	}
	written := res
	if timedOut != nil {
		written = timedOut.Result
	}
	running.output.replay(written.Output, written.ErrorOutput)

	result := running.output.result(cmd.String(), written.ExitCode)
	switch {
	case timedOut != nil:
		result.ExitCode = -1
		running.err = &TimeoutError{Result: result, Timeout: timedOut.Timeout, Idle: timedOut.Idle}
	case running.output.err() != nil:
		running.err = writeError(cmd, running.output.err())
	default:
		running.result = result
	}

	return nil
}

// execCmd returns the os/exec command that runs cmd, which writes its output
// to out.
func (r *Runner) execCmd(ctx context.Context, cmd *Command, out *output) *exec.Cmd {
	var process *exec.Cmd
	if cmd.Script != "" {
		process = shell(ctx, cmd.Script)
	} else {
		process = exec.CommandContext(ctx, cmd.Program, cmd.Args...)
	}
	prepare(process)
	process.Dir = cmd.Dir
	process.Env = environment(cmd)
	if cmd.Input != "" {
		process.Stdin = strings.NewReader(cmd.Input)
	}
	process.Stdout = stream{output: out, kind: stdout}
	process.Stderr = stream{output: out, kind: stderr}
	process.WaitDelay = drain

	return process
}

func environment(cmd *Command) []string {
	env := []string{}
	if cmd.InheritEnv {
		env = os.Environ()
	}
	env = slices.DeleteFunc(env, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(cmd.UnsetEnv, name)
	})
	// os/exec keeps the last value of a name that appears twice, so these
	// replace inherited values.
	for _, name := range slices.Sorted(maps.Keys(cmd.Env)) {
		env = append(env, name+"="+cmd.Env[name])
	}

	return env
}

func finish(cmd *Command, out *output, state *os.ProcessState, waitErr error, killed bool, stopped error) (*Result, error) {
	if state == nil {
		return nil, fmt.Errorf("process: can't wait for `%s`: %w", cmd, waitErr)
	}

	result := out.result(cmd.String(), state.ExitCode())
	if killed {
		result.ExitCode = -1
		switch {
		case errors.Is(stopped, errTimedOut):
			return nil, &TimeoutError{Result: result, Timeout: cmd.Timeout}
		case errors.Is(stopped, errIdle):
			return nil, &TimeoutError{Result: result, Timeout: cmd.IdleTimeout, Idle: true}
		case errors.Is(stopped, errStopped):
		default:
			return nil, ended(cmd, stopped)
		}
	}
	if err := out.err(); err != nil {
		return nil, writeError(cmd, err)
	}

	return result, nil
}

func (r *Runner) log(ctx context.Context, cmd *Command, state *os.ProcessState, killed bool, err error, started time.Time) {
	exitCode := -1
	if state != nil && !killed {
		exitCode = state.ExitCode()
	}
	attrs := []any{"program", cmp.Or(cmd.Program, shellProgram), "exit_code", exitCode, "duration_ms", float64(time.Since(started).Microseconds()) / 1000}
	if err != nil {
		attrs = append(attrs, "error", err)
	}

	r.logger.DebugContext(ctx, "process finished", attrs...)
}

func startError(cmd *Command, err error) error {
	if strings.ContainsAny(cmd.Program, " \t") {
		err = fmt.Errorf(`%w; pass each argument separately, as in Run(ctx, "node", "report.js")`, err)
	}

	return &StartError{Command: cmd.String(), Dir: cmd.Dir, Err: err}
}

func writeError(cmd *Command, err error) error {
	return fmt.Errorf("process: can't write the output of `%s`: %w", cmd, err)
}

// ended returns the error of a process that was killed, or never started,
// because its context ended.
func ended(cmd *Command, err error) error {
	return fmt.Errorf("process: `%s` was stopped because its context ended: %w", cmd, err)
}
