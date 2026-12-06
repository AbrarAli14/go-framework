package mail

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// textFromHTML converts the markup of an email's text render into its
// plain text body: paragraphs become blocks, headings are underlined,
// links show their URLs, lists keep their markers, and data tables become
// rows of cells. A <head>, scripts, styles, and comments disappear.
func textFromHTML(markup string) string {
	doc, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		return markup
	}

	var w textWriter
	w.children(doc)

	return w.finish()
}

// skipped are the elements whose contents never show in text.
var skipped = []string{"head", "script", "style", "template", "title", "noscript"}

// blockElements start and end a block of text.
var blockElements = []string{
	"address", "article", "aside", "body", "center", "dd", "div", "dl", "dt", "figcaption", "figure",
	"footer", "form", "header", "html", "main", "nav", "p", "section", "tbody", "td", "th",
}

// textWriter collects blocks of text, which finish separates with a blank
// line, and the line of inline text being written.
type textWriter struct {
	blocks []string
	line   string
}

func (w *textWriter) children(n *html.Node) {
	for child := range n.ChildNodes() {
		switch child.Type {
		case html.TextNode:
			w.text(child.Data)
		case html.ElementNode:
			w.element(child)
		case html.DocumentNode:
			w.children(child)
		}
	}
}

// text adds inline text, collapsing each run of whitespace to one space.
func (w *textWriter) text(text string) {
	for i, word := range splitWhitespace(text) {
		if i > 0 && w.line != "" && !strings.HasSuffix(w.line, " ") && !strings.HasSuffix(w.line, "\n") {
			w.line += " "
		}
		w.line += word
	}
}

func (w *textWriter) element(n *html.Node) {
	name := n.Data
	switch {
	case slices.Contains(skipped, name):
	case name == "br":
		w.line += "\n"
	case name == "hr":
		w.block("---")
	case name == "img":
		if alt := attribute(n, "alt"); strings.TrimSpace(alt) != "" {
			w.text(alt)
		}
	case name == "a":
		w.link(n)
	case name == "h1" || name == "h2":
		title := inline(n)
		rule := "="
		if name == "h2" {
			rule = "-"
		}
		w.block(title + "\n" + strings.Repeat(rule, utf8.RuneCountInString(title)))
	case name == "h3" || name == "h4" || name == "h5" || name == "h6":
		w.block(inline(n))
	case name == "blockquote":
		for _, quoted := range blocks(n) {
			w.block(indent(quoted, "    ", "    "))
		}
	case name == "ul" || name == "ol":
		w.list(n)
	case name == "li":
		w.block("- " + strings.Join(blocks(n), "\n"))
	case name == "pre":
		w.flush()
		if text := strings.Trim(rawText(n), "\n"); text != "" {
			w.blocks = append(w.blocks, text)
		}
	case name == "table" && attribute(n, "role") != "presentation":
		w.table(n)
	case name == "table" || name == "tr" || name == "thead" || name == "tfoot" || slices.Contains(blockElements, name):
		w.flush()
		w.children(n)
		w.flush()
	default:
		w.children(n)
	}
}

// link writes a link's text and its URL, or only one of them when they're
// the same or the link goes nowhere.
func (w *textWriter) link(n *html.Node) {
	text := inline(n)
	href := strings.TrimSpace(attribute(n, "href"))
	shown := strings.TrimPrefix(href, "mailto:")
	linked := href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(href, "javascript:")

	switch {
	case !linked || text == shown:
		w.text(text)
	case text == "":
		w.text(shown)
	default:
		w.text(text + ": " + shown)
	}
}

func (w *textWriter) list(n *html.Node) {
	var items []string
	number := 0
	for item := range n.ChildNodes() {
		if item.Type != html.ElementNode || item.Data != "li" {
			continue
		}
		number++
		marker := "- "
		if n.Data == "ol" {
			marker = strconv.Itoa(number) + ". "
		}
		text := indent(strings.Join(blocks(item), "\n"), marker, strings.Repeat(" ", len(marker)))
		if strings.TrimSpace(text) != "" {
			items = append(items, text)
		}
	}
	if len(items) > 0 {
		w.block(strings.Join(items, "\n"))
	}
}

func (w *textWriter) table(n *html.Node) {
	var lines []string
	for _, cells := range rows(n) {
		if line := strings.Join(cells, " | "); strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		w.block(strings.Join(lines, "\n"))
	}
}

func (w *textWriter) block(text string) {
	w.flush()
	if strings.TrimSpace(text) != "" {
		w.blocks = append(w.blocks, text)
	}
}

// flush ends the line of inline text as a block.
func (w *textWriter) flush() {
	lines := strings.Split(w.line, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	if text := strings.Trim(strings.Join(lines, "\n"), "\n"); text != "" {
		w.blocks = append(w.blocks, text)
	}
	w.line = ""
}

func (w *textWriter) finish() string {
	w.flush()

	return strings.Join(w.blocks, "\n\n")
}

func blocks(n *html.Node) []string {
	var w textWriter
	w.children(n)
	w.flush()

	return w.blocks
}

func inline(n *html.Node) string {
	return strings.Join(strings.Fields(strings.Join(blocks(n), " ")), " ")
}

// rawText returns n's text with its whitespace as it is, for <pre>.
func rawText(n *html.Node) string {
	var text strings.Builder
	for child := range n.ChildNodes() {
		switch {
		case child.Type == html.TextNode:
			text.WriteString(child.Data)
		case child.Type == html.ElementNode && child.Data == "br":
			text.WriteString("\n")
		default:
			text.WriteString(rawText(child))
		}
	}

	return text.String()
}

func rows(n *html.Node) [][]string {
	var all [][]string
	for child := range n.ChildNodes() {
		if child.Type != html.ElementNode {
			continue
		}
		switch child.Data {
		case "tr":
			var cells []string
			for cell := range child.ChildNodes() {
				if cell.Type == html.ElementNode && (cell.Data == "td" || cell.Data == "th") {
					cells = append(cells, inline(cell))
				}
			}
			all = append(all, cells)
		case "thead", "tbody", "tfoot":
			all = append(all, rows(child)...)
		}
	}

	return all
}

func attribute(n *html.Node, name string) string {
	for _, attr := range n.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}

	return ""
}

// indent prefixes block's first line with first and each later line with
// rest.
func indent(block, first, rest string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		prefix := rest
		if i == 0 {
			prefix = first
		}
		if line == "" {
			lines[i] = strings.TrimRight(prefix, " ")
		} else {
			lines[i] = prefix + line
		}
	}

	return strings.Join(lines, "\n")
}

// splitWhitespace splits text at every whitespace character, keeping the
// empty pieces between adjacent ones.
func splitWhitespace(text string) []string {
	var words []string
	start := 0
	for i, r := range text {
		if unicode.IsSpace(r) {
			words = append(words, text[start:i])
			start = i + utf8.RuneLen(r)
		}
	}

	return append(words, text[start:])
}
