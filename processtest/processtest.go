// Package processtest replaces an application's process runner with a [Fake]
// that returns scripted process results and records every invocation, so tests
// never execute real programs.
//
// Install a fake on a test client with [New], stub command results with
// [Fake.Respond], and assert on the commands your code ran:
//
//	func TestShowsTheDeployedCommit(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		processes := processtest.New(client).
//			Respond("git log *", processtest.Result{Output: "a1b2c3 Fix the login redirect\n"})
//
//		client.Get("/deploys/current").AssertOK().AssertSee("a1b2c3")
//
//		processes.AssertRan("git log -1 '--format=%h %s'")
//	}
//
// Each application under test gets its own fake, so parallel tests never share
// stubs or recorded processes.
package processtest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.laravel.com/internal/fake"
	"go.laravel.com/process"
)

// Fake intercepts external commands started by the application, returns
// scripted results, and records each command that runs. Unmatched commands
// receive an empty, successful [Result] unless [Fake.PreventStrayProcesses] is
// enabled. Assertions report failures on the test associated with the client
// passed to [New]. Fake is safe for concurrent use.
type Fake struct {
	t testing.TB

	mu       sync.Mutex
	patterns []pattern
	prevent  bool

	ran fake.List[*process.Command]
}

type pattern struct {
	match  *regexp.Regexp
	answer Answer
}

// New installs a [Fake] on the application that client tests and returns it.
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a process fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }) *Fake {
	f := &Fake{}
	f.t = fake.Install(client, "processtest.New", "keep the fake that call returned, and assert on it", func(app interface{ Process() *process.Runner }) bool {
		return app.Process().Fake(f)
	})

	return f
}

// Respond registers answer for commands whose formatted command line matches
// commandPattern and returns f for chaining. Patterns match the full string
// returned by [process.Command.String], with * matching any sequence of
// characters. When multiple patterns match, the first one registered wins:
//
//	processes.Respond("git rev-parse *", processtest.Result{Output: "a1b2c3\n"}).
//		Respond("bash import.sh", processtest.Result{ErrorOutput: "No such file\n", ExitCode: 1})
func (f *Fake) Respond(commandPattern string, answer Answer) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patterns = append(f.patterns, pattern{match: compile(commandPattern), answer: answer})

	return f
}

// PreventStrayProcesses configures f to fail any command that matches no
// registered pattern with [process.ErrNotFaked] instead of returning an empty,
// successful result, and returns f for chaining.
func (f *Fake) PreventStrayProcesses() *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prevent = true

	return f
}

// Run answers cmd using the matching [Answer] and records the command unless
// it fails with [process.ErrNotFaked]. The application's process runner calls
// Run instead of spawning an OS process.
func (f *Fake) Run(cmd *process.Command) (*process.Result, error) {
	line := cmd.String()

	f.mu.Lock()
	var answer Answer
	for _, p := range f.patterns {
		if p.match.MatchString(line) {
			answer = p.answer
			break
		}
	}
	prevent := f.prevent
	f.mu.Unlock()

	switch {
	case answer == nil && prevent:
		return nil, fmt.Errorf("%w: no fake matches `%s`, and stray processes are prevented: fake it with Respond", process.ErrNotFaked, line)
	case answer == nil:
		answer = Result{}
	}

	// The answer may call back into the fake, so it runs without the lock.
	res, err := answer.answer(cmd)
	if errors.Is(err, process.ErrNotFaked) {
		return nil, err
	}
	f.ran.Add(cmd)

	return res, err
}

// Ran returns a copy of every recorded command, in the order they ran.
// Commands rejected with [process.ErrNotFaked] are not included.
func (f *Fake) Ran() []*process.Command {
	return f.ran.All()
}

// AssertRan fails the test unless a command with the exact formatted command
// line ran.
func (f *Fake) AssertRan(command string) {
	f.t.Helper()
	if ran := f.Ran(); count(ran, command) == 0 {
		f.t.Errorf("processtest: expected `%s` to run, but it didn't. Ran:\n%s", command, describe(ran))
	}
}

// AssertRanTimes fails the test unless a command with the exact formatted
// command line ran the exact number of times given by times.
func (f *Fake) AssertRanTimes(command string, times int) {
	f.t.Helper()
	ran := f.Ran()
	if n := count(ran, command); n != times {
		f.t.Errorf("processtest: expected `%s` to run %d times, but it ran %d. Ran:\n%s", command, times, n, describe(ran))
	}
}

// AssertNotRan fails the test if any command with the exact formatted command
// line ran.
func (f *Fake) AssertNotRan(command string) {
	f.t.Helper()
	if ran := f.Ran(); count(ran, command) > 0 {
		f.t.Errorf("processtest: expected `%s` not to run, but it did. Ran:\n%s", command, describe(ran))
	}
}

// AssertRanInOrder fails the test unless the recorded commands match commands
// exactly, in the same order.
func (f *Fake) AssertRanInOrder(commands ...string) {
	f.t.Helper()
	lines := commandLines(f.Ran())
	if !slices.Equal(lines, commands) {
		f.t.Errorf("processtest: expected exactly these processes to run, in order:\n%s\nRan:\n%s", indent(commands), indent(lines))
	}
}

// AssertRanWhere fails the test unless at least one recorded command satisfies
// match:
//
//	processes.AssertRanWhere(func(cmd *process.Command) bool {
//		return cmd.Program == "convert" && slices.Equal(cmd.Args, []string{"my photo.png", "thumbnail.png"})
//	})
func (f *Fake) AssertRanWhere(match func(cmd *process.Command) bool) {
	f.t.Helper()
	ran := f.Ran()
	if !slices.ContainsFunc(ran, match) {
		f.t.Errorf("processtest: expected a matching process to run, but none did. Ran:\n%s", describe(ran))
	}
}

// AssertNothingRan fails the test if any command ran.
func (f *Fake) AssertNothingRan() {
	f.t.Helper()
	if ran := f.Ran(); len(ran) > 0 {
		f.t.Errorf("processtest: expected no processes to run, but %d did. Ran:\n%s", len(ran), describe(ran))
	}
}

func count(ran []*process.Command, command string) int {
	n := 0
	for _, cmd := range ran {
		if cmd.String() == command {
			n++
		}
	}

	return n
}

func commandLines(ran []*process.Command) []string {
	lines := make([]string, len(ran))
	for i, cmd := range ran {
		lines[i] = cmd.String()
	}

	return lines
}

func describe(ran []*process.Command) string {
	return indent(commandLines(ran))
}

func indent(lines []string) string {
	if len(lines) == 0 {
		return "  (nothing)"
	}

	return "  " + strings.Join(lines, "\n  ")
}

// compile returns a pattern that matches a whole command line, where *
// matches anything.
func compile(commandPattern string) *regexp.Regexp {
	parts := strings.Split(commandPattern, "*")
	for i, part := range parts {
		parts[i] = regexp.QuoteMeta(part)
	}

	return regexp.MustCompile("^(?s:" + strings.Join(parts, ".*") + ")$")
}
