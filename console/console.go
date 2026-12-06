// Package console provides terminal output, styled markup, interactive prompts,
// and live progress displays for console commands.
//
// Write command results to standard output with [Console.Line], [Console.Table],
// and [Console.Markup]. Status messages written with helpers such as
// [Console.Info], [Console.Success], [Console.Warn], and [Console.Error] go to
// standard error, so scripts piping stdout get only the command's results:
//
//	func (p *PrunePosts) Run(ctx context.Context, c *console.Console) error {
//		c.Info("Deleting stale drafts...")
//
//		deleted, err := pruneDrafts(ctx, p.days)
//		if err != nil {
//			return err
//		}
//		c.Successf("Deleted %d drafts.", deleted)
//
//		return nil
//	}
//
// For interactive commands, ask questions with [Console.Ask],
// [Console.Confirm], [Console.Choice], and [Console.Select], and track
// long-running work with [Console.Progress], [Console.Spinner], and
// [Console.Spin]. Return [Exit] to terminate a command with a specific status
// code.
package console

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync/atomic"

	"go.laravel.com/internal/terminal"
)

// Verbosity controls which output levels a [Console] writes.
type Verbosity int

const (
	// Quiet suppresses all output except errors written with [Console.Error].
	// Selected by the -q flag.
	Quiet Verbosity = iota - 1
	// Normal writes standard results and status messages. This is the default.
	Normal
	// Verbose also writes messages from [Console.Verbose]. Selected by the -v
	// flag.
	Verbose
	// VeryVerbose also writes messages from [Console.VeryVerbose]. Selected by
	// the -vv flag.
	VeryVerbose
	// Debug also writes messages from [Console.Debug]. Selected by the -vvv
	// flag.
	Debug
)

// Console represents a command's terminal interface. Laravel passes a
// configured Console to each command after applying the standard verbosity and
// interactivity flags (-q, -v, -vv, -vvv, and -n).
type Console struct {
	// Args holds the positional arguments passed to the command after flags.
	Args []string
	// Verbosity is the active output level. Check it before computing expensive
	// diagnostic details:
	//
	//	if c.Verbosity >= console.Verbose {
	//		c.Verbosef("%d users before the import", count(ctx))
	//	}
	Verbosity Verbosity
	// Signals receives operating-system signals trapped by the command's
	// Signals method instead of canceling its context. It is nil when the
	// command traps no signals.
	Signals <-chan os.Signal
	// Input is the reader used by interactive prompts. When nil (such as with
	// -n or non-terminal standard input), prompts fall back to their configured
	// defaults or return an error.
	Input io.Reader

	stdout, stderr io.Writer
	// colors are the colors each stream shows.
	colors struct{ stdout, stderr terminal.Colors }
	// marks says whether messages show their markers, which they do on a
	// terminal, uncolored under NO_COLOR.
	marks bool
	// lines reads Input a line at a time.
	lines *bufio.Reader
	// board is the display that's redrawing in place, if any.
	board atomic.Pointer[board]
	// answered reports whether a prompt was just answered on a terminal, so
	// the next output starts after a blank line.
	answered bool
}

// New creates a [Console] that writes results to stdout, writes status
// messages, prompts, and progress displays to stderr, and reads
// prompt answers from stdin.
//
// If stdin is an [*os.File] that is not an interactive terminal (such as a pipe
// or redirected file), New leaves Input nil so prompts do not block waiting for
// input. If stdin implements Answer(question string) (string, error), such as
// scripted test input from laraveltest, prompts read answers from that method
// instead of scanning lines.
func New(stdin io.Reader, stdout, stderr io.Writer) *Console {
	c := &Console{
		Input:  stdin,
		stdout: stdout,
		stderr: stderr,
	}
	dumb := os.Getenv("TERM") == "dumb"
	c.marks = terminal.IsTerminal(stderr) && !dumb
	if file, ok := stdin.(*os.File); ok && (!terminal.IsTerminal(file) || dumb) {
		c.Input = nil
	}
	c.colors.stdout = terminal.Detect(stdout)
	c.colors.stderr = terminal.Detect(stderr)

	return c
}

// Stdout returns the standard output [io.Writer] for libraries that stream
// directly to a writer, such as encoding/csv. When [Verbosity] is [Quiet],
// Stdout returns [io.Discard].
func (c *Console) Stdout() io.Writer {
	if c.Verbosity == Quiet {
		return io.Discard
	}

	return c.stdout
}

// Stderr returns the standard error [io.Writer]. When [Verbosity] is [Quiet],
// Stderr returns [io.Discard].
func (c *Console) Stderr() io.Writer {
	if c.Verbosity == Quiet {
		return io.Discard
	}

	return c.stderr
}

// Line writes text followed by a newline to standard output.
func (c *Console) Line(text string) { c.print(c.Stdout(), text+"\n") }

// NewLine writes a blank line to standard output.
func (c *Console) NewLine() { c.Line("") }

// Linef formats text with [fmt.Sprintf] and writes it followed by a newline to
// standard output.
func (c *Console) Linef(format string, args ...any) { c.Line(fmt.Sprintf(format, args...)) }

// Table writes rows to standard output in a bordered table under headers.
// Each row should contain one cell per header, and a cell may hold several
// lines. On a terminal, the table wraps to the terminal's width. Cells styled
// with [Console.Paint] align according to their visible text width:
//
//	c.Table([]string{"Invoice", "Status"}, [][]string{
//		{"1024", c.Paint(console.Success, "Paid")},
//		{"1025", c.Paint(console.Warning, "Overdue")},
//	})
func (c *Console) Table(headers []string, rows [][]string) {
	c.print(c.Stdout(), terminal.Boxed(headers, rows, terminal.Columns(c.stdout)))
}

// Tone identifies a semantic color role shared with Laravel's built-in
// commands, such as [Success] for completed migrations.
type Tone = terminal.Tone

const (
	// Info represents neutral status, matching the marker color of
	// [Console.Info].
	Info = terminal.Info
	// Success represents completed work, matching the marker color of
	// [Console.Success].
	Success = terminal.Success
	// Warning represents conditions that need attention, matching the marker
	// color of [Console.Warn].
	Warning = terminal.Warning
	// Error represents failures, matching the marker color of [Console.Error].
	Error = terminal.Error
	// Accent highlights actionable text such as command names and flags.
	Accent = terminal.Accent
	// Muted dims supporting details such as table headers and durations.
	Muted = terminal.Muted
)

// Paint styles text with tone when standard output supports color, and returns
// text unchanged otherwise. Pass the result to [Console.Line] or
// [Console.Table] to highlight individual values.
func (c *Console) Paint(tone Tone, text string) string {
	return tone.Paint(text, c.colors.stdout)
}

// Info writes a neutral status message to standard error prefixed with ●.
func (c *Console) Info(message string) { c.message("●", terminal.Info, message) }

// Success writes a completion message to standard error prefixed with ◆.
func (c *Console) Success(message string) { c.message("◆", terminal.Success, message) }

// Step writes an in-progress step message to standard error prefixed with ◇.
func (c *Console) Step(message string) { c.message("◇", terminal.Success, message) }

// Warn writes a warning message to standard error prefixed with ▲.
func (c *Console) Warn(message string) { c.message("▲", terminal.Warning, message) }

// Error writes an error message to standard error prefixed with ■. Unlike
// other output methods, Error still writes when [Verbosity] is [Quiet].
func (c *Console) Error(message string) {
	c.write(c.stderr, "■", terminal.Error, message)
}

// Note writes a titled message to standard error prefixed with ● like
// [Console.Info], placing body on the line beneath title.
func (c *Console) Note(title, body string) { c.Info(title + "\n" + body) }

// Verbose writes a plain detail line to standard error when [Verbosity] is
// [Verbose] (-v) or higher.
func (c *Console) Verbose(message string) { c.detail(Verbose, message) }

// VeryVerbose writes a plain detail line to standard error when [Verbosity]
// is [VeryVerbose] (-vv) or higher.
func (c *Console) VeryVerbose(message string) { c.detail(VeryVerbose, message) }

// Debug writes a plain detail line to standard error when [Verbosity] is
// [Debug] (-vvv).
func (c *Console) Debug(message string) { c.detail(Debug, message) }

func (c *Console) detail(level Verbosity, message string) {
	if c.Verbosity >= level {
		c.print(c.stderr, message+"\n")
	}
}

// Infof formats a message with [fmt.Sprintf] and writes it with
// [Console.Info]:
//
//	c.Infof("Importing %d users.", len(users))
func (c *Console) Infof(format string, args ...any) { c.Info(fmt.Sprintf(format, args...)) }

// Successf formats a message with [fmt.Sprintf] and writes it with
// [Console.Success].
func (c *Console) Successf(format string, args ...any) { c.Success(fmt.Sprintf(format, args...)) }

// Stepf formats a message with [fmt.Sprintf] and writes it with
// [Console.Step].
func (c *Console) Stepf(format string, args ...any) { c.Step(fmt.Sprintf(format, args...)) }

// Warnf formats a message with [fmt.Sprintf] and writes it with
// [Console.Warn].
func (c *Console) Warnf(format string, args ...any) { c.Warn(fmt.Sprintf(format, args...)) }

// Errorf formats a message with [fmt.Sprintf] and writes it with
// [Console.Error].
func (c *Console) Errorf(format string, args ...any) { c.Error(fmt.Sprintf(format, args...)) }

// Verbosef formats a detail line with [fmt.Sprintf] and writes it with
// [Console.Verbose].
func (c *Console) Verbosef(format string, args ...any) { c.Verbose(fmt.Sprintf(format, args...)) }

// VeryVerbosef formats a detail line with [fmt.Sprintf] and writes it with
// [Console.VeryVerbose].
func (c *Console) VeryVerbosef(format string, args ...any) {
	c.VeryVerbose(fmt.Sprintf(format, args...))
}

// Debugf formats a detail line with [fmt.Sprintf] and writes it with
// [Console.Debug].
func (c *Console) Debugf(format string, args ...any) { c.Debug(fmt.Sprintf(format, args...)) }

func (c *Console) message(marker string, tone terminal.Tone, message string) {
	c.write(c.Stderr(), marker, tone, message)
}

// write writes a message to w, standard error or nothing under [Quiet]. On
// a terminal, the marker comes first and the message's later lines are
// indented under its first.
func (c *Console) write(w io.Writer, marker string, tone terminal.Tone, message string) {
	if c.marks {
		message = terminal.Marked(tone.Paint(marker, c.colors.stderr), message)
	}
	c.print(w, message+"\n")
}

// print writes text to w above any progress display, after the blank line
// that follows an answered prompt. Nothing is written to [io.Discard], the
// stream under [Quiet].
func (c *Console) print(w io.Writer, text string) {
	if w != io.Discard {
		c.spaceAfterPrompt()
	}
	c.above(func() { io.WriteString(w, text) })
}

// spaceAfterPrompt leaves one blank line after an answered prompt on a
// terminal, before whatever output or prompt comes next.
func (c *Console) spaceAfterPrompt() {
	if c.answered {
		c.answered = false
		io.WriteString(c.stderr, "\n")
	}
}

// ExitError signals that a command should exit with a specific status code
// other than 1. When a command returns an ExitError, Laravel prints Err (if
// non-nil) and exits with Code.
type ExitError struct {
	Code int
	Err  error
}

// Exit returns an [*ExitError] that terminates a command with the given status
// code without printing an error message:
//
//	if len(problems) > 0 {
//		return console.Exit(3)
//	}
func Exit(code int) error {
	return &ExitError{Code: code}
}

// Error returns the wrapped error's message, or "exit status N" when Err is
// nil.
func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}

	return fmt.Sprintf("exit status %d", e.Code)
}

// TraceSummary describes an exit without an error by its status. One with
// an error is described by its error.
func (e *ExitError) TraceSummary() (string, string) {
	if e.Err != nil {
		return "", ""
	}

	return strconv.Itoa(e.Code), fmt.Sprintf("exited with code %d", e.Code)
}

// Unwrap returns the underlying error, or nil if none was set.
func (e *ExitError) Unwrap() error {
	return e.Err
}

// UsageError is a mistake on the command line that a command finds itself,
// such as an option's value it doesn't accept. Laravel prints the message
// with the command's usage and exits with status 2, as it does for an
// option the command doesn't have.
type UsageError struct {
	message string
}

// Usagef returns a [*UsageError] whose message it formats with
// [fmt.Sprintf]. Write the message as an error, in lowercase without a
// final period:
//
//	if v.visibility != "public" && v.visibility != "private" {
//		return console.Usagef("`--visibility` must be `public` or `private`, not `%s`", v.visibility)
//	}
func Usagef(format string, args ...any) error {
	return &UsageError{fmt.Sprintf(format, args...)}
}

// Error returns the message, without the usage.
func (e *UsageError) Error() string {
	return e.message
}
