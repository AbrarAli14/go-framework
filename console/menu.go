package console

import (
	"context"
	"os"
	"strings"
	"syscall"
	"unicode"

	"go.laravel.com/internal/terminal"
)

// interrupted is Ctrl+C pressed while a menu has the terminal, which then
// sends no signal.
var interrupted = &ExitError{Code: 130}

// maxMenuRows is how many choices a menu shows at once.
const maxMenuRows = 10

// An item is a menu's line for one choice: its label, and a dimmed hint
// beside it.
type item struct{ label, hint string }

// A picker is the state of a menu that's answered on a terminal in raw
// mode.
type picker struct {
	items             []item
	multi, searchable bool
	// accept returns the message to show when the choices picked aren't
	// accepted.
	accept func(indexes []int) error
	// picked says which choices a multiple-choice menu has picked.
	picked []bool
	// search is what's typed to filter a searchable menu, and visible the
	// indexes of the choices that match it.
	search  []rune
	visible []int
	// at is the highlighted choice's place in visible.
	at int
	// invalid is why the last answer submitted wasn't accepted.
	invalid string
	// rows is how many rows the last draw took, to redraw over them.
	rows int
}

// menu shows the items under the question, with the item at highlighted,
// and returns the indexes of the items picked with the arrow keys, the space
// bar for a multiple-choice menu, and Enter, once accept takes them.
func (c *Console) menu(ctx context.Context, file *os.File, p *prompt, items []item, multi bool, at int, picked []bool, accept func(indexes []int) error) ([]int, error) {
	m := &picker{items: items, multi: multi, searchable: p.searchable, picked: picked, accept: accept}
	m.filter()
	m.at = max(at, 0)

	var indexes []int
	err := c.raw(ctx, file, func() { c.drawMenu(m, p) }, func(answer string, cancelled bool) { c.finish(m.rows, p.question, answer, cancelled) },
		func(key string) (string, bool) {
			var done bool
			if indexes, done = m.press(key); !done {
				return "", false
			}
			names := make([]string, len(indexes))
			for i, index := range indexes {
				names[i] = items[index].label
			}

			return strings.Join(names, ", "), true
		})

	return indexes, err
}

// press handles one key, and reports the choices picked once they're
// accepted.
func (m *picker) press(key string) ([]int, bool) {
	switch key {
	case "\x1b[A":
		m.move(-1)
	case "\x1b[B", "\t":
		m.move(1)
	case " ":
		if !m.multi {
			m.typed(key)
		} else if len(m.visible) > 0 {
			m.picked[m.visible[m.at]] = !m.picked[m.visible[m.at]]
			m.invalid = ""
		}
	case "\r", "\n":
		var indexes []int
		switch {
		case m.multi:
			for i, picked := range m.picked {
				if picked {
					indexes = append(indexes, i)
				}
			}
		case len(m.visible) == 0:
			return nil, false
		default:
			indexes = []int{m.visible[m.at]}
		}
		if err := m.accept(indexes); err != nil {
			m.invalid = err.Error()
			return nil, false
		}

		return indexes, true
	case "\x7f", "\b":
		if m.searchable && len(m.search) > 0 {
			m.search = m.search[:len(m.search)-1]
			m.filter()
		}
	case "\x15":
		m.search = m.search[:0]
		m.filter()
	default:
		m.typed(key)
	}

	return nil, false
}

// typed handles printable keys: they filter a searchable menu, and k and j
// move through another.
func (m *picker) typed(key string) {
	switch {
	case m.searchable:
		if r := []rune(key); len(r) > 0 && unicode.IsPrint(r[0]) {
			m.search = append(m.search, r...)
			m.filter()
		}
	case key == "k":
		m.move(-1)
	case key == "j":
		m.move(1)
	}
}

// move highlights the choice by places after the highlighted one, wrapping
// around the visible choices.
func (m *picker) move(by int) {
	if len(m.visible) > 0 {
		m.at = (m.at + by + len(m.visible)) % len(m.visible)
	}
}

// filter finds the items whose labels contain what's typed, ignoring case.
func (m *picker) filter() {
	search := strings.ToLower(string(m.search))
	m.visible, m.at = m.visible[:0], 0
	for i, choice := range m.items {
		if strings.Contains(strings.ToLower(choice.label), search) {
			m.visible = append(m.visible, i)
		}
	}
}

// drawMenu draws the question, the search, and the choices around the
// highlighted one.
func (c *Console) drawMenu(m *picker, p *prompt) {
	colors := c.colors.stderr
	accent := func(text string) string { return terminal.Accent.Paint(text, colors) }
	muted := func(text string) string { return terminal.Muted.Paint(text, colors) }
	markerTone := terminal.Accent
	if m.invalid != "" {
		markerTone = terminal.Warning
	}

	lines := []string{markerTone.Paint("›", colors) + " " + p.question}
	if m.searchable {
		lines[0] += " " + string(m.search)
	}
	column := terminal.Width(lines[0])
	if m.searchable && len(m.search) == 0 && p.placeholder != "" {
		lines[0] += muted(p.placeholder)
	}
	if p.hint != "" {
		lines = append(lines, muted("  "+p.hint))
	}
	if m.invalid != "" {
		lines = append(lines, "  "+terminal.Warning.Paint("▲", colors)+" "+m.invalid)
	}
	if len(m.visible) == 0 {
		lines = append(lines, muted("  No matches."))
	}

	first := max(0, m.at-maxMenuRows+1)
	for i, index := range m.visible[first:min(len(m.visible), first+maxMenuRows)] {
		selected := i+first == m.at
		marker := "○"
		if m.multi {
			marker = "◻"
			if m.picked[index] {
				marker = "◼"
			}
		} else if selected {
			marker = "●"
		}
		painted := muted(marker)
		if selected {
			painted = accent(marker)
		}
		choice := m.items[index]
		line := "  " + painted + " " + choice.label
		if choice.hint != "" {
			line += "  " + muted(choice.hint)
		}
		lines = append(lines, line)
	}
	if m.multi {
		lines = append(lines, muted("  Press Space to pick, then Enter to submit."))
	}

	m.rows = c.redraw(m.rows, lines, 0, column)
}

// readKey reads the next key pressed, such as \x1b[A for the up arrow, or
// returns early when ctx ends or a trapped SIGINT or SIGTERM arrives.
func (c *Console) readKey(ctx context.Context, file *os.File) (string, error) {
	type read struct {
		key string
		err error
	}
	keys := make(chan read, 1)
	go func() {
		buf := make([]byte, 8)
		n, err := file.Read(buf)
		keys <- read{string(buf[:n]), err}
	}()

	for {
		select {
		case r := <-keys:
			return r.key, r.err
		case <-ctx.Done():
			return "", ctx.Err()
		case sig := <-c.Signals:
			if sig == os.Interrupt || sig == syscall.SIGTERM {
				return "", interrupted
			}
		}
	}
}
