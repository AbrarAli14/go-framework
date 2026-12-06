package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/internal/terminal"
)

// Progress displays a live progress bar for bounded work or an animated spinner
// for work of unknown length. Start one with [Console.Progress] or
// [Console.Spinner], update it with [Progress.Advance], [Progress.Message], or
// [Progress.Hint], and close it with [Progress.Finish], [Progress.Cancel], or
// [Progress.Fail].
//
// On an interactive terminal, the display redraws in place on standard error
// while command output written with [Console.Line], [Console.Warn], or other
// methods scrolls above it. On non-terminal output, such as a log file or test
// buffer, only the final message is written.
type Progress struct {
	b *board
	// total is how much work there is, or -1 for a spinner.
	total int

	// These change under b.mu.
	done    int
	message string
	hint    string
	ended   bool
}

// ProgressGroup renders multiple concurrent [Progress] bars and spinners under
// a single heading. Start one with [Console.ProgressGroup], create child
// displays with [ProgressGroup.Progress] and [ProgressGroup.Spinner], end each
// child, and finish the group with [ProgressGroup.Finish],
// [ProgressGroup.Cancel], or [ProgressGroup.Fail].
//
// When a child ends, it leaves the group and prints its final message above
// the group. If any child was canceled or failed, ending the group reflects
// the worst child outcome even when [ProgressGroup.Finish] is called.
type ProgressGroup struct {
	b       *board
	message string

	// These change under b.mu.
	outcome outcome
	ended   bool
}

// outcome is how a display ended, from best to worst.
type outcome int

const (
	finished outcome = iota
	cancelled
	failed
)

// A board is what redraws in place below the command's output: a lone bar
// or spinner, or a group's heading and its bars and spinners.
type board struct {
	c *Console
	// group is the group the board shows, or nil for a lone display.
	group *ProgressGroup

	mu    sync.Mutex
	bars  []*Progress
	frame int
	drawn time.Time
	// rows is how many rows the last draw took, to redraw over them.
	rows int
	// stop ends the animation, and stopped closes once it has.
	stop, stopped chan struct{}
	// hide stops the log's lines from going above the board, for a board
	// on the process's standard error.
	hide func()
}

// progressWidth is the bar's width, in cells.
const progressWidth = 24

// progressFrames are the spinner's frames, which advance with each redraw.
var progressFrames = []string{"◒", "◐", "◓", "◑"}

// Progress starts a progress bar tracking total units of work under the label
// message. Call [Progress.Advance] as units complete, and end the bar with
// [Progress.Finish], [Progress.Cancel], or [Progress.Fail]:
//
//	bar := c.Progress(len(drafts), "Deleting drafts...")
//	for _, draft := range drafts {
//		if err := model.Delete(ctx, &draft); err != nil {
//			bar.Fail("Couldn't delete the drafts.")
//			return err
//		}
//		bar.Advance(1)
//	}
//	bar.Finish("Drafts deleted.")
//
// Only one top-level progress display should run at a time. To show several
// concurrent tasks, use [Console.ProgressGroup].
func (c *Console) Progress(total int, message string) *Progress {
	return c.lone(max(total, 0), message)
}

// Spinner starts an animated spinner for work of unknown length under the
// label message. End it with [Progress.Finish], [Progress.Cancel], or
// [Progress.Fail], or use [Console.Spin] to manage the lifecycle around a
// callback.
func (c *Console) Spinner(message string) *Progress {
	return c.lone(-1, message)
}

// ProgressGroup starts a [ProgressGroup] displaying multiple bars and spinners
// beneath the heading message:
//
//	group := c.ProgressGroup("Preparing the application...")
//	assets := group.Spinner("Building assets...")
//	records := group.Progress(len(rows), "Importing records...")
//
//	// Advance and end each display from any goroutine...
//
//	group.Finish("Application ready.")
func (c *Console) ProgressGroup(message string) *ProgressGroup {
	b := &board{c: c}
	g := &ProgressGroup{b: b, message: message}
	b.group = g
	b.show(true)

	return g
}

// Spin runs work while showing an animated spinner labeled with message, then
// finishes the spinner with message on success or fails it with message when
// work returns an error:
//
//	users, err := c.Spin("Loading users...", func() ([]models.User, error) {
//		return model.Query[models.User]().Get(ctx)
//	})
func (c *Console) Spin[T any](message string, work func() (T, error)) (T, error) {
	spinner := c.Spinner(message)
	value, err := work()
	if err != nil {
		spinner.Fail(message)

		return value, err
	}
	spinner.Finish(message)

	return value, nil
}

// ProgressEach iterates over items while updating a progress bar labeled with
// message, advancing by 1 after each item and finishing the bar when all items
// succeed:
//
//	err := c.ProgressEach("Deleting drafts...", drafts, func(draft models.Post, bar *console.Progress) error {
//		bar.Message("Deleting " + draft.Title + "...")
//
//		return model.Delete(ctx, &draft)
//	})
//
// The callback may update the bar's label or hint. On the first error,
// ProgressEach stops immediately, ends the bar with its current label (as
// canceled for [context.Canceled] or [context.DeadlineExceeded], or as failed
// otherwise), and returns that error.
func (c *Console) ProgressEach[T any](message string, items []T, work func(item T, bar *Progress) error) error {
	bar := c.Progress(len(items), message)
	for _, item := range items {
		if err := work(item, bar); err != nil {
			ending := failed
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				ending = cancelled
			}
			bar.end(ending, bar.label())

			return err
		}
		bar.Advance(1)
	}
	bar.Finish(message)

	return nil
}

// Progress adds a progress bar for total units of work to the group, following
// [Console.Progress].
func (g *ProgressGroup) Progress(total int, message string) *Progress {
	return g.add(max(total, 0), message)
}

// Spinner adds a spinner to the group, following [Console.Spinner].
func (g *ProgressGroup) Spinner(message string) *Progress {
	return g.add(-1, message)
}

func (g *ProgressGroup) add(total int, message string) *Progress {
	p := &Progress{b: g.b, total: total, message: message}

	g.b.mu.Lock()
	defer g.b.mu.Unlock()
	if g.ended {
		p.ended = true
		return p
	}
	g.b.bars = append(g.b.bars, p)
	if g.b.shown() {
		g.b.draw()
	}

	return p
}

// Finish closes the group and writes message with a ◆ completion marker,
// unless a child bar or spinner was canceled or failed.
func (g *ProgressGroup) Finish(message string) { g.end(finished, message) }

// Cancel closes the group and writes message with a ▲ warning marker, unless a
// child bar or spinner failed.
func (g *ProgressGroup) Cancel(message string) { g.end(cancelled, message) }

// Fail closes the group and writes message with a ■ error marker. To exit the
// command with a non-zero status, also return an error from the command.
func (g *ProgressGroup) Fail(message string) { g.end(failed, message) }

// end stops the group's display and writes message in its place. The bars
// and spinners still running leave without a message. Only the first end
// writes.
func (g *ProgressGroup) end(ending outcome, message string) {
	g.b.mu.Lock()
	if g.ended {
		g.b.mu.Unlock()
		return
	}
	g.ended = true
	ending = max(ending, g.outcome)
	for _, p := range g.b.bars {
		p.ended = true
	}
	g.b.bars = nil
	g.b.mu.Unlock()

	g.b.close()
	g.b.c.ended(ending)(message)
}

func (c *Console) lone(total int, message string) *Progress {
	b := &board{c: c}
	p := &Progress{b: b, total: total, message: message}
	b.bars = []*Progress{p}
	b.show(total < 0)

	return p
}

// show draws the board and keeps it below the output, on a terminal. An
// animated board redraws itself as its spinners turn.
func (b *board) show(animate bool) {
	if !b.c.animates() {
		return
	}

	b.c.spaceAfterPrompt()
	b.c.board.Store(b)
	if b.c.stderr == io.Writer(os.Stderr) {
		b.hide = terminal.Show(b.c.above)
	}
	b.mu.Lock()
	b.draw()
	b.mu.Unlock()
	if animate {
		b.stop, b.stopped = make(chan struct{}), make(chan struct{})
		go b.spin()
	}
}

// animates reports whether displays redraw in place: on a terminal, unless
// the command is quiet.
func (c *Console) animates() bool {
	return c.marks && c.Verbosity != Quiet
}

func (b *board) spin() {
	defer close(b.stopped)

	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.mu.Lock()
			if b.shown() {
				b.draw()
			}
			b.mu.Unlock()
		}
	}
}

// shown reports whether the board is the console's display.
func (b *board) shown() bool {
	return b.c.board.Load() == b
}

// close stops the board's animation and clears it from the terminal.
func (b *board) close() {
	if b.stop != nil {
		close(b.stop)
		<-b.stopped
	}
	if b.hide != nil {
		b.hide()
	}
	if b.c.board.CompareAndSwap(b, nil) {
		b.mu.Lock()
		var clear strings.Builder
		b.clear(&clear)
		io.WriteString(b.c.stderr, clear.String())
		b.mu.Unlock()
	}
}

// Advance increments the completed count by n. It is safe to call concurrently
// from multiple goroutines.
func (p *Progress) Advance(n int) {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()

	p.done += n
	// A redraw for every unit would flood the terminal in a fast loop.
	if p.b.shown() && !p.ended && (p.done >= p.total || time.Since(p.b.drawn) >= 50*time.Millisecond) {
		p.b.draw()
	}
}

// Message updates the display's primary label, such as naming the current item
// being processed.
func (p *Progress) Message(message string) { p.set(func() { p.message = message }) }

// Hint sets dimmed secondary text shown beneath the display, such as the
// current filename. Pass an empty string to clear the hint.
func (p *Progress) Hint(text string) { p.set(func() { p.hint = text }) }

// set changes the display and redraws it.
func (p *Progress) set(change func()) {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()

	change()
	if p.b.shown() && !p.ended {
		p.b.draw()
	}
}

func (p *Progress) label() string {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()

	return p.message
}

// Finish closes the display and writes message with a ◆ marker like
// [Console.Success].
func (p *Progress) Finish(message string) { p.end(finished, message) }

// Cancel closes the display and writes message with a ▲ marker like
// [Console.Warn].
func (p *Progress) Cancel(message string) { p.end(cancelled, message) }

// Fail closes the display and writes message with a ■ marker like
// [Console.Error]. To exit the command with a non-zero status, also return an
// error from the command.
func (p *Progress) Fail(message string) { p.end(failed, message) }

// end stops the display and writes message in its place. A bar or spinner
// of a group leaves the group instead, and its message appears above it.
// Only the first end writes.
func (p *Progress) end(ending outcome, message string) {
	b := p.b
	b.mu.Lock()
	if p.ended {
		b.mu.Unlock()
		return
	}
	p.ended = true
	b.bars = slices.DeleteFunc(b.bars, func(other *Progress) bool { return other == p })
	if b.group != nil {
		b.group.outcome = max(b.group.outcome, ending)
	}
	b.mu.Unlock()

	if b.group == nil {
		b.close()
	}
	b.c.ended(ending)(message)
}

// ended returns the function that writes a display's last message.
func (c *Console) ended(ending outcome) func(message string) {
	switch ending {
	case cancelled:
		return c.Warn
	case failed:
		return c.Error
	}

	return c.Success
}

// draw replaces the board's rows. The caller holds b.mu.
func (b *board) draw() {
	colors := b.c.colors.stderr
	frame := terminal.Accent.Paint(progressFrames[b.frame%len(progressFrames)], colors)
	b.frame++
	b.drawn = time.Now()

	var lines []string
	indent := ""
	if b.group != nil {
		lines = append(lines, frame+" "+oneLine(b.group.message))
		indent = "  "
	}
	for _, p := range b.bars {
		lines = append(lines, indent+p.line(frame, colors))
		if p.hint != "" {
			lines = append(lines, indent+"  "+terminal.Muted.Paint(oneLine(p.hint), colors))
		}
	}

	var out strings.Builder
	b.clear(&out)
	out.WriteString(strings.Join(lines, "\n"))
	b.rows = b.c.rows(lines)
	io.WriteString(b.c.stderr, out.String())
}

// line returns the display's row: a spinner's frame and label, and a bar's
// fill and count.
func (p *Progress) line(frame string, colors terminal.Colors) string {
	line := frame + " " + oneLine(p.message)
	if p.total < 0 {
		return line
	}

	filled := progressWidth
	if p.total > 0 {
		filled = min(p.done, p.total) * progressWidth / p.total
	}

	return line + "  " + terminal.Accent.Paint(strings.Repeat("━", filled), colors) +
		terminal.Muted.Paint(strings.Repeat("━", progressWidth-filled), colors) +
		"  " + strconv.Itoa(p.done) + "/" + strconv.Itoa(p.total)
}

func oneLine(text string) string {
	return strings.ReplaceAll(text, "\n", " ")
}

// clear moves to the board's first row and clears it and the rows below.
// The caller holds b.mu.
func (b *board) clear(w *strings.Builder) {
	if b.rows > 1 {
		fmt.Fprintf(w, "\x1b[%dA", b.rows-1)
	}
	w.WriteString("\r\x1b[2K")
	if b.rows > 1 {
		w.WriteString("\x1b[J")
	}
	b.rows = 0
}

// above writes with the active display, if any, cleared first and redrawn
// after, so the output appears above it.
func (c *Console) above(write func()) {
	b := c.board.Load()
	if b == nil {
		write()
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	var clear strings.Builder
	b.clear(&clear)
	io.WriteString(c.stderr, clear.String())
	write()
	if b.shown() {
		b.draw()
	}
}
