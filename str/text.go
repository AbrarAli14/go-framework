package str

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// After returns the substring following the first occurrence of search, or all
// of s if search is empty or not found. For example,
// After("app/Http/Kernel", "/") returns "Http/Kernel".
func After(s, search string) string {
	if search == "" {
		return s
	}
	if _, after, found := strings.Cut(s, search); found {
		return after
	}

	return s
}

// AfterLast returns the substring following the last occurrence of search, or
// all of s if search is empty or not found. For example,
// AfterLast("app/Http/Kernel", "/") returns "Kernel".
func AfterLast(s, search string) string {
	if search == "" {
		return s
	}
	if i := strings.LastIndex(s, search); i >= 0 {
		return s[i+len(search):]
	}

	return s
}

// Before returns the substring before the first occurrence of search, or all of
// s if search is empty or not found. For example,
// Before("app/Http/Kernel", "/") returns "app".
func Before(s, search string) string {
	if search == "" {
		return s
	}
	before, _, _ := strings.Cut(s, search)

	return before
}

// BeforeLast returns the substring before the last occurrence of search, or all
// of s if search is empty or not found. For example,
// BeforeLast("app/Http/Kernel", "/") returns "app/Http".
func BeforeLast(s, search string) string {
	if search == "" {
		return s
	}
	if i := strings.LastIndex(s, search); i >= 0 {
		return s[:i]
	}

	return s
}

// Between returns the substring between the first occurrence of from and the
// last occurrence of to that follows it. For example,
// Between("[a] and [b]", "[", "]") returns "a] and [b".
//
// If either delimiter is empty, Between returns s unchanged. If a delimiter is
// absent, that boundary is not trimmed, so Between("[a", "[", "]") returns "a".
// Use [strings.Cut] when you need to know whether a delimiter was present.
func Between(s, from, to string) string {
	if from == "" || to == "" {
		return s
	}

	return BeforeLast(After(s, from), to)
}

// BetweenFirst returns the substring between the first occurrence of from and
// the first occurrence of to that follows it. For example,
// BetweenFirst("[a] and [b]", "[", "]") returns "a". Like [Between], it returns
// s unchanged when either delimiter is empty and leaves missing boundaries
// untrimmed.
func BetweenFirst(s, from, to string) string {
	if from == "" || to == "" {
		return s
	}

	return Before(After(s, from), to)
}

// Take returns the first n Unicode characters of s, or an empty string when n
// is zero or negative. For example, Take("Build something amazing!", 5) returns
// "Build".
func Take(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}

	return s
}

// Start ensures that s begins with a single instance of prefix, collapsing any
// repeated leading copies. For example, both Start("this/string", "/") and
// Start("//this/string", "/") return "/this/string".
func Start(s, prefix string) string {
	if prefix == "" {
		return s
	}
	for strings.HasPrefix(s, prefix) {
		s = s[len(prefix):]
	}

	return prefix + s
}

// Finish ensures that s ends with a single instance of cap, collapsing any
// repeated trailing copies. For example, both Finish("this/string", "/") and
// Finish("this/string//", "/") return "this/string/".
func Finish(s, cap string) string {
	if cap == "" {
		return s
	}
	for strings.HasSuffix(s, cap) {
		s = s[:len(s)-len(cap)]
	}

	return s + cap
}

// ReplaceLast replaces only the final occurrence of search in s with replace.
// For example, ReplaceLast("the fox the dog", "the", "a") returns
// "the fox a dog".
func ReplaceLast(s, search, replace string) string {
	i := strings.LastIndex(s, search)
	if search == "" || i < 0 {
		return s
	}

	return s[:i] + replace + s[i+len(search):]
}

// ReplaceStart replaces search with replace only if s begins with search. For
// example, ReplaceStart("Hello World", "Hello", "Laravel") returns
// "Laravel World".
func ReplaceStart(s, search, replace string) string {
	if rest, found := strings.CutPrefix(s, search); search != "" && found {
		return replace + rest
	}

	return s
}

// ReplaceEnd replaces search with replace only if s ends with search. For
// example, ReplaceEnd("Hello World", "World", "Laravel") returns
// "Hello Laravel".
func ReplaceEnd(s, search, replace string) string {
	if rest, found := strings.CutSuffix(s, search); search != "" && found {
		return rest + replace
	}

	return s
}

// Swap replaces every key in replacements with its corresponding value in a
// single pass, matching longer keys first so replacement text is never
// substituted again:
//
//	str.Swap("Tacos are great!", map[string]string{
//		"Tacos": "Burritos",
//		"great": "fantastic",
//	}) // "Burritos are fantastic!"
func Swap(s string, replacements map[string]string) string {
	keys := slices.SortedFunc(maps.Keys(replacements), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	var pairs []string
	for _, key := range keys {
		if key != "" {
			pairs = append(pairs, key, replacements[key])
		}
	}

	return strings.NewReplacer(pairs...).Replace(s)
}

// Resembles reports whether s matches pattern using case-sensitive wildcard
// matching where * matches zero or more characters. For example,
// Resembles("posts/1/edit", "posts/*") returns true.
func Resembles(s, pattern string) bool {
	first := strings.IndexByte(pattern, '*')
	if first < 0 {
		return s == pattern
	}
	if !strings.HasPrefix(s, pattern[:first]) {
		return false
	}
	s = s[first:]
	rest := pattern[first+1:]
	last := strings.LastIndexByte(rest, '*')
	if last < 0 {
		return strings.HasSuffix(s, rest)
	}
	suffix := rest[last+1:]
	if !strings.HasSuffix(s, suffix) {
		return false
	}
	s = s[:len(s)-len(suffix)]
	wild := pattern[first : first+1+last+1]

	// UTF-8 is self-synchronizing and '*' is ASCII, so matching bytes gives the
	// same result as matching runes without allocating []rune copies.
	p, t := 0, 0
	star, starText := -1, 0
	for t < len(s) {
		switch {
		case p < len(wild) && wild[p] == '*':
			star, starText = p, t
			p++
		case p < len(wild) && wild[p] == s[t]:
			p++
			t++
		case star >= 0:
			starText++
			p, t = star+1, starText
		default:
			return false
		}
	}
	for p < len(wild) && wild[p] == '*' {
		p++
	}

	return p == len(wild)
}

// Limit truncates s to at most n characters and appends "..." when characters
// are removed. For example, Limit("The quick brown fox", 9) returns
// "The quick...". To use a custom suffix, call [LimitWith].
func Limit(s string, n int) string {
	return LimitWith(s, n, "...")
}

// LimitWith truncates s to at most n characters like [Limit] and appends end
// when characters are removed. For example,
// LimitWith("The quick brown fox", 9, " →") returns "The quick →".
func LimitWith(s string, n int, end string) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}

	return strings.TrimRightFunc(string(runes[:max(n, 0)]), unicode.IsSpace) + end
}

// Words truncates s to at most n whitespace-separated words and appends "..."
// when words are removed. For example,
// Words("Perfectly balanced, as all things should be.", 3) returns
// "Perfectly balanced, as...". To use a custom suffix, call [WordsWith].
func Words(s string, n int) string {
	return WordsWith(s, n, "...")
}

// WordsWith truncates s to at most n words like [Words] and appends end when
// words are removed, preserving the original whitespace between retained words.
func WordsWith(s string, n int, end string) string {
	seen, inWord := 0, false
	for i, r := range s {
		if unicode.IsSpace(r) {
			inWord = false
			continue
		}
		if !inWord {
			if seen == n {
				return strings.TrimRightFunc(s[:i], unicode.IsSpace) + end
			}
			seen++
			inWord = true
		}
	}

	return s
}

// WordCount returns the number of whitespace-separated words in s.
func WordCount(s string) int {
	return len(strings.Fields(s))
}

// Excerpt extracts a snippet surrounding the first case-insensitive match of
// phrase in s, keeping up to radius characters on each side and adding "..."
// where text is omitted. For example, Excerpt("This is my name", "my", 3)
// returns "...is my na...", true. If s does not contain phrase, Excerpt returns
// "", false.
func Excerpt(s, phrase string, radius int) (string, bool) {
	start, end, found := indexFold(s, phrase)
	if !found {
		return "", false
	}
	radius = max(radius, 0)

	before := []rune(strings.TrimLeftFunc(s[:start], unicode.IsSpace))
	kept := strings.TrimLeftFunc(string(before[max(len(before)-radius, 0):]), unicode.IsSpace)
	if kept != string(before) {
		kept = "..." + kept
	}

	after := []rune(strings.TrimRightFunc(s[end:], unicode.IsSpace))
	tail := strings.TrimRightFunc(string(after[:min(radius, len(after))]), unicode.IsSpace)
	if tail != string(after) {
		tail += "..."
	}

	return kept + s[start:end] + tail, true
}

// indexFold returns the byte bounds of the first case-insensitive match of
// phrase in s.
func indexFold(s, phrase string) (start, end int, found bool) {
	length := utf8.RuneCountInString(phrase)
	for start = range len(s) + 1 {
		if start < len(s) && !utf8.RuneStart(s[start]) {
			continue
		}
		end = start
		for range length {
			if end == len(s) {
				break
			}
			_, size := utf8.DecodeRuneInString(s[end:])
			end += size
		}
		if strings.EqualFold(s[start:end], phrase) {
			return start, end, true
		}
	}

	return 0, 0, false
}

// WordWrap wraps lines in s at spaces so each line is at most width characters
// long whenever possible. A single word longer than width remains unbroken on
// its own line. For example, WordWrap("The quick brown fox", 10) returns
// "The quick\nbrown fox".
func WordWrap(s string, width int) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		var wrapped strings.Builder
		length := 0
		for j, word := range strings.Split(line, " ") {
			wordLength := utf8.RuneCountInString(word)
			if j > 0 {
				if length > 0 && length+1+wordLength > width {
					wrapped.WriteByte('\n')
					length = 0
				} else {
					wrapped.WriteByte(' ')
					length++
				}
			}
			wrapped.WriteString(word)
			length += wordLength
		}
		lines[i] = wrapped.String()
	}

	return strings.Join(lines, "\n")
}

// PadStart prepends pad runes to s until it is at least width characters long.
// For example, PadStart("42", 5, '0') returns "00042".
func PadStart(s string, width int, pad rune) string {
	return strings.Repeat(string(pad), missing(s, width)) + s
}

// PadEnd appends pad runes to s until it is at least width characters long. For
// example, PadEnd("Alien", 8, '-') returns "Alien---".
func PadEnd(s string, width int, pad rune) string {
	return s + strings.Repeat(string(pad), missing(s, width))
}

// PadBoth pads both sides of s with pad runes until it is at least width
// characters long, placing any odd extra rune at the end. For example,
// PadBoth("James", 10, '_') returns "__James___".
func PadBoth(s string, width int, pad rune) string {
	n := missing(s, width)

	return strings.Repeat(string(pad), n/2) + s + strings.Repeat(string(pad), n-n/2)
}

func missing(s string, width int) int {
	return max(width-utf8.RuneCountInString(s), 0)
}

// Mask replaces a range of characters in s with mask, starting at index and
// continuing to the end of s (or for the optional length). A negative index
// counts backward from the end of s, and a negative length leaves that many
// trailing characters unmasked:
//
//	str.Mask("taylor@example.com", '*', 3)      // "tay***************"
//	str.Mask("taylor@example.com", '*', -11, 3) // "taylor@***mple.com"
//	str.Mask("4242424242424242", '*', 0, -4)    // "************4242"
func Mask(s string, mask rune, index int, length ...int) string {
	runes := []rune(s)
	start := index
	if start < 0 {
		start = max(len(runes)+start, 0)
	}
	end := len(runes)
	if len(length) > 0 {
		if length[0] >= 0 {
			end = start + length[0]
		} else {
			end = len(runes) + length[0]
		}
	}

	for i := start; i < min(end, len(runes)); i++ {
		runes[i] = mask
	}

	return string(runes)
}

// Deduplicate collapses consecutive runs of r in s into a single r. For
// example, Deduplicate("The   Laravel   Framework", ' ') returns
// "The Laravel Framework".
func Deduplicate(s string, r rune) string {
	var b strings.Builder
	afterR := false
	for _, c := range s {
		if c != r || !afterR {
			b.WriteRune(c)
		}
		afterR = c == r
	}

	return b.String()
}

// Digits strips every non-ASCII-digit character from s. For example,
// Digits("(555) 123-4567") returns "5551234567".
func Digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}

		return -1
	}, s)
}
