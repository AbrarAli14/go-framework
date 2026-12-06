package console

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.laravel.com/internal/terminal"
)

// Markup renders inline style tags in text and writes the result followed by a
// newline to standard output. Opening tags combine semicolon-separated
// attributes (fg, bg, and comma-separated options) and close with </>:
//
//	c.Markup("<fg=black;bg=cyan> Notice </> <fg=emerald-400;options=bold>Ready</>")
//
// Colors accept ANSI names (such as "red" or "bright-blue"), Tailwind CSS
// shades (such as "emerald-400"), or hex values (such as "#ff8800"). Supported
// options are bold, underscore, blink, reverse, and conceal. On terminals
// without 24-bit color support, colors fall back to the nearest available
// palette entry.
//
// Nested tags inherit and extend outer styles until their closing </>. Invalid
// tags and unmatched </> tokens remain literal text. Use \< and \\ for literal
// < and \ characters. Raw ANSI escape sequences and control characters other
// than newlines and tabs are stripped. When standard output is not a terminal
// or NO_COLOR is set, tags are removed and plain text is written; [Quiet] (-q)
// suppresses output like [Console.Line].
//
// Pass untrusted or dynamic text through [Escape] before interpolating it into
// markup so literal < characters are not parsed as tags.
func (c *Console) Markup(text string) {
	c.Line(render(text, c.colors.stdout))
}

// Escape prepares dynamic text for safe inclusion in [Console.Markup] by
// escaping < and \ characters and stripping raw ANSI escape sequences and
// control characters other than newlines and tabs:
//
//	c.Markup("<fg=sky-400>Hello, " + console.Escape(name) + ".</>")
func Escape(text string) string {
	var b strings.Builder
	for _, r := range clean(text) {
		if r == '\\' || r == '<' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}

	return b.String()
}

// clean removes escape sequences, and control characters other than
// newlines and tabs, so text can't style the terminal itself.
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}

		return r
	}, terminal.StripEscapes(text))
}

// style is the style that a run of markup text shows in.
type style struct {
	fg, bg  *color
	options []int
}

// color is one color of markup: one of the 16 ANSI colors, or an RGB color.
type color struct {
	ansi int // -1 for an RGB color
	rgb  [3]uint8
}

// render returns markup as text styled for colors.
func render(text string, colors terminal.Colors) string {
	text = clean(text)

	var out, literal strings.Builder
	current := style{}
	type opened struct {
		outer style
		valid bool
	}
	var stack []opened
	flush := func() {
		out.WriteString(current.paint(literal.String(), colors))
		literal.Reset()
	}

	for text != "" {
		if len(text) > 1 && text[0] == '\\' && (text[1] == '\\' || text[1] == '<') {
			literal.WriteByte(text[1])
			text = text[2:]
			continue
		}
		if text[0] != '<' {
			literal.WriteByte(text[0])
			text = text[1:]
			continue
		}

		end := strings.IndexByte(text, '>')
		if end < 0 {
			literal.WriteString(text)
			break
		}
		tag := text[1:end]
		flush()

		switch {
		case tag == "/" && len(stack) > 0:
			last := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !last.valid {
				literal.WriteString("</>")
			}
			current = last.outer
		case tag == "/":
			literal.WriteString("</>")
		default:
			inner, valid := current.with(tag)
			stack = append(stack, opened{current, valid})
			if valid {
				current = inner
			} else {
				literal.WriteString(text[:end+1])
			}
		}
		text = text[end+1:]
	}
	flush()

	return out.String()
}

// with returns the style with a tag's attributes added, such as
// fg=red;options=bold, and whether the tag is valid.
func (s style) with(tag string) (style, bool) {
	seen := map[string]bool{}
	for attribute := range strings.SplitSeq(tag, ";") {
		key, value, ok := strings.Cut(attribute, "=")
		if !ok || seen[key] {
			return s, false
		}
		seen[key] = true

		switch key {
		case "fg", "bg":
			c, ok := parseColor(value)
			if !ok {
				return s, false
			}
			if key == "fg" {
				s.fg = &c
			} else {
				s.bg = &c
			}
		case "options":
			options := []int{}
			for option := range strings.SplitSeq(value, ",") {
				code, ok := markupOptions[option]
				if !ok {
					return s, false
				}
				options = append(options, code)
			}
			s.options = slices.Concat(s.options, options)
		default:
			return s, false
		}
	}

	return s, true
}

// paint returns text in the style, or unchanged for plain output.
func (s style) paint(text string, colors terminal.Colors) string {
	if text == "" || colors == terminal.Plain || (s.fg == nil && s.bg == nil && len(s.options) == 0) {
		return text
	}

	var b strings.Builder
	if s.fg != nil {
		b.WriteString(s.fg.sgr(false, colors))
	}
	if s.bg != nil {
		b.WriteString(s.bg.sgr(true, colors))
	}
	for _, option := range s.options {
		fmt.Fprintf(&b, "\x1b[%dm", option)
	}

	return b.String() + text + "\x1b[0m"
}

// markupOptions maps each markup option name to its SGR code.
var markupOptions = map[string]int{
	"bold":       1,
	"underscore": 4,
	"blink":      5,
	"reverse":    7,
	"conceal":    8,
}

// ansiNames are the 16 ANSI colors' names, in order.
var ansiNames = []string{
	"black", "red", "green", "yellow", "blue", "magenta", "cyan", "white",
	"gray", "bright-red", "bright-green", "bright-yellow", "bright-blue", "bright-magenta", "bright-cyan", "bright-white",
}

// shades are the Tailwind shades in the order the palette lists them.
var shades = []string{"50", "100", "200", "300", "400", "500", "600", "700", "800", "900", "950"}

func parseColor(value string) (color, bool) {
	if i := slices.Index(ansiNames, value); i >= 0 {
		return color{ansi: i}, true
	}

	if hex, ok := strings.CutPrefix(value, "#"); ok {
		if len(hex) == 3 {
			hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
		}
		n, err := strconv.ParseUint(hex, 16, 32)
		if len(hex) != 6 || err != nil {
			return color{}, false
		}

		return rgb(uint32(n)), true
	}

	dash := strings.LastIndexByte(value, '-')
	if dash < 0 {
		return color{}, false
	}
	values, known := palette[value[:dash]]
	at := slices.Index(shades, value[dash+1:])
	if !known || at < 0 {
		return color{}, false
	}

	return rgb(values[at]), true
}

// rgb returns the color of a hex value, such as 0xff8800.
func rgb(n uint32) color {
	return color{ansi: -1, rgb: [3]uint8{uint8(n >> 16), uint8(n >> 8), uint8(n)}}
}

// sgr returns the escape sequence that selects the color for the text, or
// its background, as colors can show it.
func (c color) sgr(background bool, colors terminal.Colors) string {
	layer := 38
	if background {
		layer = 48
	}

	index := c.ansi
	if index < 0 {
		switch colors {
		case terminal.RGB:
			return fmt.Sprintf("\x1b[%d;2;%d;%d;%dm", layer, c.rgb[0], c.rgb[1], c.rgb[2])
		case terminal.Indexed:
			return fmt.Sprintf("\x1b[%d;5;%dm", layer, nearest(c.rgb, 16, 255))
		}
		index = nearest(c.rgb, 0, 15)
	}

	code := 30 + index
	if index >= 8 {
		code = 90 + index - 8
	}
	if background {
		code += 10
	}

	return fmt.Sprintf("\x1b[%dm", code)
}

// nearest returns the xterm color from first to last nearest to rgb.
func nearest(rgb [3]uint8, first, last int) int {
	best, bestDistance := first, -1
	for index := first; index <= last; index++ {
		distance := 0
		for i, channel := range xterm(index) {
			d := int(channel) - int(rgb[i])
			distance += d * d
		}
		if bestDistance < 0 || distance < bestDistance {
			best, bestDistance = index, distance
		}
	}

	return best
}

// xterm returns the RGB of one of xterm's 256 colors.
func xterm(index int) [3]uint8 {
	ansi := [16][3]uint8{
		{0, 0, 0}, {128, 0, 0}, {0, 128, 0}, {128, 128, 0}, {0, 0, 128}, {128, 0, 128}, {0, 128, 128}, {192, 192, 192},
		{128, 128, 128}, {255, 0, 0}, {0, 255, 0}, {255, 255, 0}, {0, 0, 255}, {255, 0, 255}, {0, 255, 255}, {255, 255, 255},
	}
	levels := [6]uint8{0, 95, 135, 175, 215, 255}
	switch {
	case index < 16:
		return ansi[index]
	case index < 232:
		index -= 16
		return [3]uint8{levels[index/36], levels[index/6%6], levels[index%6]}
	}
	gray := uint8(8 + (index-232)*10)

	return [3]uint8{gray, gray, gray}
}
