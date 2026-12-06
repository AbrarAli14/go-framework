package processtest

import (
	"fmt"

	"go.laravel.com/internal/fake"
	"go.laravel.com/process"
)

// Answer produces a fake process result or error for a [process.Command].
// Build one with [Result], [NewSequence], [TimedOut], [FailedToStart], or
// [AnswerFunc].
type Answer interface {
	answer(cmd *process.Command) (*process.Result, error)
}

// Result is a scripted process outcome. The zero value succeeds with exit code
// 0 and empty output. Setting a non-zero ExitCode marks the returned
// [process.Result] as failed.
type Result struct {
	// Output is the text written to standard output.
	Output string
	// ErrorOutput is the text written to standard error.
	ErrorOutput string
	// ExitCode is the process exit status code.
	ExitCode int
}

func (r Result) answer(cmd *process.Command) (*process.Result, error) {
	return &process.Result{Command: cmd.String(), ExitCode: r.ExitCode, Output: r.Output, ErrorOutput: r.ErrorOutput}, nil
}

// TimedOut returns an [Answer] that simulates a process exceeding its timeout
// after producing result's output. The run fails with [*process.TimeoutError],
// whose Result contains that output.
func TimedOut(result Result) Answer {
	return timedOut{result}
}

type timedOut struct {
	result Result
}

func (a timedOut) answer(cmd *process.Command) (*process.Result, error) {
	res, _ := a.result.answer(cmd)
	res.ExitCode = -1
	timeout, idle := cmd.Timeout, false
	if timeout == 0 && cmd.IdleTimeout > 0 {
		timeout, idle = cmd.IdleTimeout, true
	}

	return nil, &process.TimeoutError{Result: res, Timeout: timeout, Idle: idle}
}

// FailedToStart returns an [Answer] that simulates a command that cannot
// start, such as a missing executable. The run fails with [*process.StartError]
// wrapping err (for example, exec.ErrNotFound).
func FailedToStart(err error) Answer {
	return failedToStart{err}
}

type failedToStart struct {
	err error
}

func (a failedToStart) answer(cmd *process.Command) (*process.Result, error) {
	return nil, &process.StartError{Command: cmd.String(), Dir: cmd.Dir, Err: a.err}
}

// AnswerFunc adapts a function to an [Answer] when the fake result depends on
// the [process.Command] being run:
//
//	processtest.AnswerFunc(func(cmd *process.Command) processtest.Answer {
//		return processtest.Result{Output: fmt.Sprintf("%d\n", strings.Count(cmd.Input, "\n"))}
//	})
type AnswerFunc func(cmd *process.Command) Answer

func (f AnswerFunc) answer(cmd *process.Command) (*process.Result, error) {
	return f(cmd).answer(cmd)
}

// Sequence answers successive matching commands with each [Answer] in order.
// Create one with [NewSequence]. Sequence is safe for concurrent use.
type Sequence struct {
	answers fake.Sequence[Answer]
}

// NewSequence returns a [Sequence] that serves answers in order, such as
// timing out once before succeeding:
//
//	processtest.NewSequence(
//		processtest.TimedOut(processtest.Result{}),
//		processtest.Result{Output: "Synced\n"},
//	)
//
// Once all answers are consumed, further commands fail with
// [process.ErrNotFaked] unless a fallback is configured with
// [Sequence.WhenEmpty].
func NewSequence(answers ...Answer) *Sequence {
	s := &Sequence{}
	s.answers.Add(answers...)

	return s
}

// WhenEmpty configures answer as the fallback result once every answer in s
// has been consumed, instead of failing with [process.ErrNotFaked], and
// returns s for chaining.
func (s *Sequence) WhenEmpty(answer Answer) *Sequence {
	s.answers.WhenEmpty(answer)

	return s
}

func (s *Sequence) answer(cmd *process.Command) (*process.Result, error) {
	next := s.answers.Next()
	if next == nil {
		return nil, fmt.Errorf("%w: the fake sequence for `%s` has no answers left: add more, or one for WhenEmpty", process.ErrNotFaked, cmd)
	}

	return next.answer(cmd)
}
