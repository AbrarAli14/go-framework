package terminal

import (
	"io"
	"strings"

	"golang.org/x/term"
)

// Columns returns how many columns wide w's terminal is, or 0 when w isn't
// a terminal.
func Columns(w io.Writer) int {
	file, ok := terminalFile(w)
	if !ok {
		return 0
	}
	width, _, err := term.GetSize(int(file.Fd()))
	if err != nil {
		return 0
	}

	return width
}

// Table returns rows as aligned columns two spaces apart, under muted
// headers, each line ending in a newline. Each row has a cell for each
// column, and a cell may hold several lines. A cell may be painted
// already, and lines up by the text it shows. With a width, the columns
// after the first wrap to fit it, since the first identifies each row.
func Table(headers []string, rows [][]string, colors Colors, width int) string {
	if len(headers) == 0 {
		return ""
	}
	painted := make([]string, len(headers))
	for i, header := range headers {
		if header != "" {
			painted[i] = Muted.Paint(header, colors)
		}
	}
	widths := layout(append([][]string{headers}, rows...), width, 2*(len(headers)-1), true)
	all := append([][]string{painted}, rows...)

	var b strings.Builder
	for _, row := range all {
		for _, line := range wrapRow(row, widths) {
			var out strings.Builder
			for i, cell := range line {
				if i > 0 {
					out.WriteString("  ")
				}
				out.WriteString(pad(cell, widths[i]))
			}
			b.WriteString(strings.TrimRight(out.String(), " ") + "\n")
		}
	}

	return b.String()
}

// Boxed returns rows in a table with a border, its header ruled off from
// the rows, each line ending in a newline. Cells wrap as [Table]'s do, but
// any column may wrap.
func Boxed(headers []string, rows [][]string, width int) string {
	if len(headers) == 0 {
		return ""
	}
	all := append([][]string{headers}, rows...)
	widths := layout(all, width, 3*len(headers)+1, false)

	rule := func(left, line, middle, right string) string {
		parts := make([]string, len(widths))
		for i, w := range widths {
			parts[i] = strings.Repeat(line, w+2)
		}

		return left + strings.Join(parts, middle) + right + "\n"
	}

	var b strings.Builder
	b.WriteString(rule("┌", "─", "┬", "┐"))
	for at, row := range all {
		for _, line := range wrapRow(row, widths) {
			cells := make([]string, len(line))
			for i, cell := range line {
				cells[i] = " " + pad(cell, widths[i]) + " "
			}
			b.WriteString("│" + strings.Join(cells, "┆") + "│\n")
		}
		if at == 0 {
			b.WriteString(rule("╞", "═", "╪", "╡"))
		}
	}
	b.WriteString(rule("└", "─", "┴", "┘"))

	return b.String()
}

// minColumn is the narrowest a wrapped column gets.
const minColumn = 8

// layout returns each column's width: the width of its widest line, or
// narrower when the table and its overhead, the columns' separators and
// borders, would be wider than width. A narrowed column takes an equal
// share of what the columns that fit leave, but no less than minColumn,
// past which the terminal wraps the line instead. With keepFirst, the first
// column keeps its width. A column with painted text doesn't narrow, since
// its text can't wrap.
func layout(rows [][]string, width, overhead int, keepFirst bool) []int {
	columns := len(rows[0])
	widths := make([]int, columns)
	fixed := make([]bool, columns)
	for _, row := range rows {
		for i, cell := range row[:min(len(row), columns)] {
			for line := range strings.SplitSeq(cell, "\n") {
				widths[i] = max(widths[i], Width(line))
			}
			fixed[i] = fixed[i] || cell != StripEscapes(cell)
		}
	}
	fixed[0] = fixed[0] || keepFirst
	if width <= 0 {
		return widths
	}

	available := width - overhead
	for i := range widths {
		if fixed[i] {
			available -= widths[i]
		}
	}
	// Each pass fixes the columns that fit in an equal share of what's
	// left, until the rest all need narrowing.
	for {
		flexible := 0
		for i := range widths {
			if !fixed[i] {
				flexible++
			}
		}
		if flexible == 0 {
			return widths
		}
		share := max(available/flexible, minColumn)
		settled := false
		for i, w := range widths {
			if !fixed[i] && w <= share {
				fixed[i], available, settled = true, available-w, true
			}
		}
		if settled {
			continue
		}
		extra := max(available-share*flexible, 0)
		for i := range widths {
			if !fixed[i] {
				widths[i] = share
				if extra > 0 {
					widths[i]++
					extra--
				}
			}
		}

		return widths
	}
}

// wrapRow returns a row's lines: each cell's lines, wrapped to its
// column's width, side by side, with empty cells below a shorter cell.
func wrapRow(row []string, widths []int) [][]string {
	cells := make([][]string, len(widths))
	height := 1
	for i, w := range widths {
		cell := ""
		if i < len(row) {
			cell = row[i]
		}
		cells[i] = wrap(cell, w)
		height = max(height, len(cells[i]))
	}
	lines := make([][]string, height)
	for at := range lines {
		lines[at] = make([]string, len(widths))
		for i, cell := range cells {
			if at < len(cell) {
				lines[at][i] = cell[at]
			}
		}
	}

	return lines
}

// wrap returns text's lines, each broken between words to fit width. A word
// longer than width fills what the line has left, if more than two columns,
// and goes on in the next lines. Painted text keeps its lines.
func wrap(text string, width int) []string {
	if text != StripEscapes(text) || width <= 0 {
		return strings.Split(text, "\n")
	}

	const minFree = 2
	var lines []string
	for paragraph := range strings.SplitSeq(text, "\n") {
		if Width(paragraph) <= width {
			lines = append(lines, paragraph)
			continue
		}
		line := ""
		// full ends the line once no more than minFree columns are left.
		full := func() {
			if Width(line) > width-minFree {
				lines, line = append(lines, line), ""
			}
		}
		words := strings.Split(paragraph, " ")
		for len(words) > 0 {
			word := words[0]
			words = words[1:]
			room := width - Width(line)
			if line != "" {
				room--
			}
			switch {
			case Width(word) <= room:
				if line != "" {
					line += " "
				}
				line += word
				full()
			case line != "" && room <= minFree:
				lines, line, words = append(lines, line), "", append([]string{word}, words...)
			case Width(word) > width:
				if line != "" {
					line += " "
				}
				runes := []rune(word)
				lines, line = append(lines, line+string(runes[:room])), ""
				words = append([]string{string(runes[room:])}, words...)
			default:
				lines, line = append(lines, line), word
				full()
			}
		}
		if line != "" {
			lines = append(lines, line)
		}
	}

	return lines
}

// pad returns text with spaces after it to fill width columns.
func pad(text string, width int) string {
	return text + strings.Repeat(" ", max(width-Width(text), 0))
}
