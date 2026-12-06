// Package terminal paints console output: the tones and markers of
// Laravel's messages, help, and tables, colored when the stream is a
// terminal that shows colors.
package terminal

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// Colors are the colors a stream can show.
type Colors int

const (
	// Plain is uncolored output: a stream that isn't a terminal, NO_COLOR,
	// or TERM=dumb.
	Plain Colors = iota
	// ANSI is the 16 ANSI colors.
	ANSI
	// Indexed is the xterm 256 colors.
	Indexed
	// RGB is 24-bit color.
	RGB
)

// Detect returns the colors w shows.
func Detect(w io.Writer) Colors {
	if !IsTerminal(w) || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return Plain
	}

	switch term := os.Getenv("TERM"); {
	case os.Getenv("COLORTERM") == "truecolor" || os.Getenv("COLORTERM") == "24bit":
		return RGB
	case strings.Contains(term, "256color"):
		return Indexed
	default:
		return ANSI
	}
}

// IsTerminal reports whether w is a terminal.
func IsTerminal(w io.Writer) bool {
	_, ok := terminalFile(w)

	return ok
}

// terminalFile returns the file w writes to, and whether it's a terminal.
func terminalFile(w io.Writer) (*os.File, bool) {
	if w == Stderr {
		w = os.Stderr
	}
	file, ok := w.(*os.File)

	return file, ok && term.IsTerminal(int(file.Fd()))
}

// A Tone is a role in console output, each with one Tailwind shade.
type Tone int

const (
	// Info is neutral status, such as ● messages and 3xx statuses.
	Info Tone = iota
	// Success is completed work, such as ◆ messages and 2xx statuses.
	Success
	// Warning is warnings and 4xx statuses.
	Warning
	// Error is failures and 5xx statuses.
	Error
	// Accent is what the reader acts on: command names, options, and HTTP
	// methods.
	Accent
	// Muted is supporting detail: headers, placeholders, and durations.
	Muted
)

// shades are each tone's Tailwind shade, the nearest xterm 256 color, and
// the nearest of the 16 ANSI colors.
var shades = [...]struct {
	rgb     [3]uint8
	indexed uint8
	ansi    uint8
}{
	Info:    {[3]uint8{0x51, 0xa2, 0xff}, 75, 4},  // blue-400
	Success: {[3]uint8{0x00, 0xd4, 0x92}, 42, 2},  // emerald-400
	Warning: {[3]uint8{0xff, 0xb9, 0x00}, 214, 3}, // amber-400
	Error:   {[3]uint8{0xff, 0x63, 0x7e}, 204, 1}, // rose-400
	Accent:  {[3]uint8{0x74, 0xd4, 0xff}, 117, 6}, // sky-300
	Muted:   {[3]uint8{0x71, 0x71, 0x7b}, 243, 8}, // zinc-500
}

// Paint returns text in the tone, or text unchanged for plain output.
func (t Tone) Paint(text string, colors Colors) string {
	shade := shades[t]

	var code string
	switch colors {
	case Plain:
		return text
	case ANSI:
		code = fmt.Sprint(30 + shade.ansi)
		if shade.ansi >= 8 {
			code = fmt.Sprint(90 + shade.ansi - 8)
		}
	case Indexed:
		code = fmt.Sprintf("38;5;%d", shade.indexed)
	case RGB:
		code = fmt.Sprintf("38;2;%d;%d;%d", shade.rgb[0], shade.rgb[1], shade.rgb[2])
	}

	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// Bold returns text in bold, for headings, or unchanged for plain output.
func Bold(text string, colors Colors) string {
	if colors == Plain {
		return text
	}

	return "\x1b[1m" + text + "\x1b[0m"
}

// Elapsed formats how long something took, as 12.3ms or 1.25s, and from a
// minute up as its two largest units, leaving out a second unit of zero:
// 1m 5s, 3m, 2h 15m, or 4d 6h.
func Elapsed(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000)
	case d < time.Minute:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}

	units := []struct {
		size time.Duration
		name string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}}
	for i, unit := range units {
		if d < unit.size {
			continue
		}
		text := fmt.Sprintf("%d%s", d/unit.size, unit.name)
		if next := units[i+1]; d%unit.size/next.size > 0 {
			text += fmt.Sprintf(" %d%s", d%unit.size/next.size, next.name)
		}

		return text
	}

	return ""
}

// Marked returns message with the marker before its first line and its
// later lines indented beneath it.
func Marked(marker, message string) string {
	lines := strings.Split(message, "\n")

	var b strings.Builder
	b.WriteString(marker)
	if lines[0] != "" {
		b.WriteString(" " + lines[0])
	}
	for _, line := range lines[1:] {
		b.WriteString("\n")
		if line != "" {
			b.WriteString("  " + line)
		}
	}

	return b.String()
}

// escapes matches terminal escape sequences: CSI sequences such as colors,
// and OSC sequences such as links and titles.
var escapes = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?`)

// StripEscapes returns text without its terminal escape sequences.
func StripEscapes(text string) string {
	return escapes.ReplaceAllString(text, "")
}

// Width returns how many columns text takes on a terminal, leaving out
// its escape sequences.
func Width(text string) int {
	return utf8.RuneCountInString(StripEscapes(text))
}
