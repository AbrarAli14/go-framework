package console

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"

	"go.laravel.com/internal/terminal"
)

// Option configures the behavior, default value, presentation, or validation
// of an interactive prompt.
type Option func(*prompt)

// Default sets the answer used when the user submits an empty response or when
// the command runs non-interactively (such as with -n). Pass a value matching
// the prompt's answer type: string for [Console.Ask] and [Console.Choice], or
// type T for [Console.Select].
func Default(answer any) Option {
	return func(p *prompt) { p.answer, p.hasAnswer = answer, true }
}

// Defaults sets the initial selections for [Console.MultiChoice] and
// [Console.MultiSelect] when the user submits without changes or when running
// non-interactively. Calling Defaults() with no arguments selects nothing.
func Defaults(choices ...any) Option {
	return func(p *prompt) {
		p.values = append(p.values, choices...)
		p.hasValues = true
	}
}

// Required rejects an empty text answer or a [Console.MultiChoice] /
// [Console.MultiSelect] submission with no items selected.
func Required() Option {
	return func(p *prompt) { p.required = true }
}

// Placeholder displays dimmed example text inside an empty prompt on an
// interactive terminal. Unlike [Default], placeholder text is not submitted as
// an answer.
func Placeholder(text string) Option {
	return func(p *prompt) { p.placeholder = text }
}

// Hint displays supporting guidance alongside the prompt question, shown
// beneath the question on a terminal and above it on non-terminal output.
func Hint(text string) Option {
	return func(p *prompt) { p.hint = text }
}

// Searchable enables type-to-filter searching on interactive terminal menus
// for [Console.Choice], [Console.MultiChoice], [Console.Select], and
// [Console.MultiSelect]. On non-terminal input, users still answer by label or
// option number.
func Searchable() Option {
	return func(p *prompt) { p.searchable = true }
}

// Validate registers a validation callback run on each submitted answer (or on
// each selected item in a menu). If check returns an error, the prompt displays
// the error message and asks again. Type T must match the prompt's answer type.
func Validate[T any](check func(answer T) error) Option {
	return func(p *prompt) { p.validators = append(p.validators, check) }
}

// Suggest displays case-insensitive prefix completions from suggestions as the
// user types on an interactive terminal. Users navigate matches with the arrow
// keys and accept one with Tab. Suggestions do not restrict free-form input;
// combine with [Validate] to enforce a fixed set of values.
func Suggest(suggestions ...string) Option {
	return SuggestFunc(func(input string) []string {
		var matches []string
		for _, suggestion := range suggestions {
			if strings.HasPrefix(strings.ToLower(suggestion), strings.ToLower(input)) {
				matches = append(matches, suggestion)
			}
		}

		return matches
	})
}

// SuggestFunc displays dynamic completions returned by suggest for the current
// input text, following [Suggest]. Because suggest runs on every keystroke,
// keep it fast.
func SuggestFunc(suggest func(input string) []string) Option {
	return func(p *prompt) { p.suggest = suggest }
}

// Multiline allows multi-line answers in [Console.Ask]. On an interactive
// terminal, Enter inserts a newline, Escape toggles review mode, and Enter in
// review mode submits. On non-terminal input, an empty line terminates the
// answer.
func Multiline() Option {
	return func(p *prompt) { p.multiline = true }
}

// prompt is one question and the answers it accepts.
type prompt struct {
	question string
	// suffix follows the question, such as [y/N].
	suffix string
	// answer is what Default gives, values what Defaults gives, which may
	// be none, and validators the functions that Validate gives. Each is of
	// the type of the prompt's answers.
	answer     any
	hasAnswer  bool
	values     []any
	hasValues  bool
	validators []any
	// fallback and checks are the default and the checks of a prompt
	// whose answer is its text.
	fallback *string
	checks   []func(answer string) error
	required bool
	// hint shows under the question, and placeholder in the empty answer.
	hint, placeholder string
	searchable        bool
	// parse turns an answer into its value, such as yes for y. Nil keeps
	// the answer as it is.
	parse func(answer string) (string, error)
	// secret hides what's typed.
	secret bool
	// suggest returns the suggestions for what's typed so far, or is nil.
	suggest func(input string) []string
	// multiline accepts an answer of several lines.
	multiline bool
}

// notAccepted is the message shown for an answer that a prompt doesn't
// accept, before it asks again.
type notAccepted string

func (n notAccepted) Error() string { return string(n) }

// An answerer answers prompts in place of a person, as laraveltest's
// scripted answers do.
type answerer interface {
	Answer(question string) (string, error)
}

// Ask prompts the user with question and returns their trimmed text answer:
//
//	name, err := c.Ask(ctx, "What is the user's name?", console.Required())
//
// When [Console.Input] is nil, Ask returns the value set with [Default] or an
// error if no default was provided. If ctx is canceled before an answer is
// submitted, Ask returns ctx.Err().
func (c *Console) Ask(ctx context.Context, question string, options ...Option) (string, error) {
	p, err := newTextPrompt(question, options)
	if err != nil {
		return "", err
	}
	if p.fallback != nil && *p.fallback != "" {
		p.suffix = "[" + *p.fallback + "]"
	}

	return c.ask(ctx, p)
}

// Secret prompts the user with question while hiding typed characters on an
// interactive terminal, such as for passwords or API tokens.
func (c *Console) Secret(ctx context.Context, question string, options ...Option) (string, error) {
	p, err := newTextPrompt(question, options)
	if err != nil {
		return "", err
	}
	p.secret = true

	return c.ask(ctx, p)
}

// Confirm asks a yes-or-no question and returns the boolean result. An empty
// submission or non-interactive execution returns fallback.
func (c *Console) Confirm(ctx context.Context, question string, fallback bool) (bool, error) {
	if file, ok := c.keyboard(); ok {
		return c.confirm(ctx, file, question, fallback)
	}
	p := newPrompt(question, nil)
	p.suffix, p.fallback = "[y/N]", new("no")
	if fallback {
		p.suffix, p.fallback = "[Y/n]", new("yes")
	}
	p.parse = func(answer string) (string, error) {
		switch strings.ToLower(answer) {
		case "y", "yes":
			return "yes", nil
		case "n", "no":
			return "no", nil
		}

		return "", notAccepted("Answer yes or no.")
	}

	answer, err := c.ask(ctx, p)

	return answer == "yes", err
}

// confirm asks a yes-or-no question in raw mode on a terminal, matching the
// interactive prompt markers and muted answer styling.
func (c *Console) confirm(ctx context.Context, file *os.File, question string, fallback bool) (bool, error) {
	yes := fallback
	rows := 0
	label := func(v bool) string {
		if v {
			return "Yes"
		}
		return "No"
	}
	draw := func() {
		colors := c.colors.stderr
		yesChoice := terminal.Muted.Paint("○", colors) + " " + terminal.Muted.Paint("Yes", colors)
		noChoice := terminal.Muted.Paint("○", colors) + " " + terminal.Muted.Paint("No", colors)
		if yes {
			yesChoice = terminal.Accent.Paint("●", colors) + " Yes"
		} else {
			noChoice = terminal.Accent.Paint("●", colors) + " No"
		}
		lines := []string{
			terminal.Accent.Paint("›", colors) + " " + question,
			"  " + yesChoice + " " + terminal.Muted.Paint("/", colors) + " " + noChoice,
		}
		rows = c.redraw(rows, lines, 1, terminal.Width(lines[1]))
	}
	finish := func(answer string, cancelled bool) {
		c.finish(rows, question, answer, cancelled)
	}
	err := c.raw(ctx, file, draw, finish, func(key string) (string, bool) {
		switch key {
		case "\r", "\n":
			return label(yes), true
		case "\x1b[A", "\x1b[B", "\x1b[C", "\x1b[D", "\t", " ", "h", "l", "j", "k":
			yes = !yes
		case "y", "Y":
			yes = true
		case "n", "N":
			yes = false
		}
		return "", false
	})
	if err != nil {
		return false, err
	}

	return yes, nil
}

// Choice prompts the user to pick one string from choices. On an interactive
// terminal, choices appear as an arrow-key menu; otherwise the user enters a
// choice name or its 1-based number. To separate display labels from returned
// values or show per-choice hints, use [Console.Select].
func (c *Console) Choice(ctx context.Context, question string, choices []string, options ...Option) (string, error) {
	return c.Select(ctx, question, stringItems(choices), options...)
}

// MultiChoice prompts the user to select zero or more strings from choices and
// returns them in the order they appear in choices. On an interactive terminal,
// Space toggles items and Enter submits; otherwise the user enters
// comma-separated names or 1-based numbers:
//
//	roles, err := c.MultiChoice(ctx, "Which roles?", []string{"admin", "editor", "viewer"}, console.Defaults("editor"))
//
// Use [Defaults] to preselect choices, [Required] to reject an empty selection,
// and [Validate] to validate each selected choice. For custom labels, hints, or
// non-string values, use [Console.MultiSelect].
func (c *Console) MultiChoice(ctx context.Context, question string, choices []string, options ...Option) ([]string, error) {
	return c.MultiSelect(ctx, question, stringItems(choices), options...)
}

// Item describes one option in a [Console.Select] or [Console.MultiSelect]
// menu. Value is returned when the item is chosen, Label is displayed
// (defaulting to fmt.Sprint(Value) when empty), and Hint is shown dimmed
// beside Label.
type Item[T comparable] struct {
	Value T
	Label string
	Hint  string
}

func (i Item[T]) label() string {
	if i.Label == "" {
		return fmt.Sprint(i.Value)
	}

	return i.Label
}

func stringItems(choices []string) []Item[string] {
	items := make([]Item[string], len(choices))
	for i, choice := range choices {
		items[i] = Item[string]{Value: choice}
	}

	return items
}

// Select prompts the user to choose one option from items and returns its
// Value, displaying each item's Label and Hint:
//
//	env, err := c.Select(ctx, "Which environment?", []console.Item[Environment]{
//		{Value: Production, Label: "Production", Hint: "Live customer traffic"},
//		{Value: Staging, Label: "Staging", Hint: "Testing environment"},
//	}, console.Default(Staging))
//
// Pass values of type T to [Default] and [Validate]. Off a terminal or in
// scripted tests, answers match an item's label or 1-based number. Select
// returns an error if a configured default is not among items, if no input is
// available without a default, or if ctx is canceled.
func (c *Console) Select[T comparable](ctx context.Context, question string, items []Item[T], options ...Option) (T, error) {
	var zero T
	p, menu, err := newMenu(question, items, options)
	if err != nil {
		return zero, err
	}
	at := -1
	if answer, ok, err := defaultOf[T](p); err != nil {
		return zero, err
	} else if ok {
		if at = menu.index(answer); at < 0 {
			return zero, notAChoice(question, answer)
		}
	}

	if file, ok := c.keyboard(); ok {
		indexes, err := c.menu(ctx, file, p, menu.lines, false, max(at, 0), nil, menu.accept)
		if err != nil {
			return zero, err
		}

		return items[indexes[0]].Value, nil
	}
	if c.Input == nil {
		if at < 0 {
			return zero, unanswered(question, "a default")
		}

		return items[at].Value, nil
	}

	picked := at
	p.parse = func(answer string) (string, error) {
		i := at
		if answer != "" || at < 0 {
			if i = menu.find(answer); i < 0 {
				return "", notAccepted("Choose one of the options, by its name or its number.")
			}
		}
		if err := menu.accept([]int{i}); err != nil {
			return "", err
		}
		picked = i

		return menu.lines[i].label, nil
	}
	if at >= 0 {
		p.suffix = "[" + menu.lines[at].label + "]"
	}
	c.listChoices(menu.lines)

	if _, err := c.ask(ctx, p); err != nil {
		return zero, err
	}

	return items[picked].Value, nil
}

// MultiSelect prompts the user to select zero or more options from items and
// returns their values in item order, displaying each item's Label and Hint.
//
// Pass values of type T to [Defaults] and [Validate]. Off a terminal or in
// scripted tests, answers are comma-separated labels or 1-based numbers.
// MultiSelect returns an error if a configured default is not among items, if
// no input is available without defaults, or if ctx is canceled.
func (c *Console) MultiSelect[T comparable](ctx context.Context, question string, items []Item[T], options ...Option) ([]T, error) {
	p, menu, err := newMenu(question, items, options)
	if err != nil {
		return nil, err
	}
	defaults := slices.Clone(p.values)
	if p.hasAnswer {
		defaults = append(defaults, p.answer)
	}
	picked := make([]bool, len(items))
	for _, value := range defaults {
		choice, ok := value.(T)
		if !ok {
			return nil, mistyped[T](question, value)
		}
		i := menu.index(choice)
		if i < 0 {
			return nil, notAChoice(question, choice)
		}
		picked[i] = true
	}
	var starting []int
	for i := range picked {
		if picked[i] {
			starting = append(starting, i)
		}
	}
	values := func(indexes []int) []T {
		result := make([]T, len(indexes))
		for i, index := range indexes {
			result[i] = items[index].Value
		}

		return result
	}

	if file, ok := c.keyboard(); ok {
		indexes, err := c.menu(ctx, file, p, menu.lines, true, 0, picked, menu.accept)
		if err != nil {
			return nil, err
		}

		return values(indexes), nil
	}
	if c.Input == nil {
		if !p.hasValues && !p.hasAnswer {
			return nil, unanswered(question, "defaults")
		}

		return values(starting), nil
	}

	chosen := starting
	p.parse = func(answer string) (string, error) {
		named := slices.Clone(starting)
		if answer != "" {
			named = nil
			for part := range strings.SplitSeq(answer, ",") {
				if part = strings.TrimSpace(part); part == "" {
					continue
				}
				i := menu.find(part)
				if i < 0 {
					return "", notAccepted("Choose from the options, by their names or numbers, separated by commas.")
				}
				if !slices.Contains(named, i) {
					named = append(named, i)
				}
			}
			slices.Sort(named)
		}
		if err := menu.accept(named); err != nil {
			return "", err
		}
		chosen = named

		return answer, nil
	}
	if len(starting) > 0 {
		labels := make([]string, len(starting))
		for i, index := range starting {
			labels[i] = menu.lines[index].label
		}
		p.suffix = "[" + strings.Join(labels, ", ") + "]"
	}
	c.listChoices(menu.lines)

	if _, err := c.ask(ctx, p); err != nil {
		return nil, err
	}

	return values(chosen), nil
}

// A choices is a menu's items and the checks that each pick must pass.
type choices[T comparable] struct {
	items    []Item[T]
	lines    []item
	required bool
	checks   []func(T) error
}

// newMenu returns a menu's prompt and its choices. The prompt's own default
// and checks stay unset, since the menu checks the values picked.
func newMenu[T comparable](question string, items []Item[T], options []Option) (*prompt, *choices[T], error) {
	p := newPrompt(question, options)
	checks, err := checksOf[T](p)
	if err != nil {
		return nil, nil, err
	}
	menu := &choices[T]{items: items, required: p.required, checks: checks}
	for _, choice := range items {
		menu.lines = append(menu.lines, item{label: choice.label(), hint: choice.Hint})
	}
	p.required = false

	return p, menu, nil
}

// index returns the index of the item whose value is value, or -1.
func (m *choices[T]) index(value T) int {
	return slices.IndexFunc(m.items, func(choice Item[T]) bool { return choice.Value == value })
}

// find returns the index of the item an answer names, by its label or its
// number in the list, or -1.
func (m *choices[T]) find(answer string) int {
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(m.items) {
		return n - 1
	}

	return slices.IndexFunc(m.lines, func(line item) bool { return line.label == answer })
}

// accept returns the message to show when the items picked aren't
// accepted.
func (m *choices[T]) accept(indexes []int) error {
	if m.required && len(indexes) == 0 {
		return notAccepted("Choose at least one option.")
	}
	for _, index := range indexes {
		for _, check := range m.checks {
			if err := check(m.items[index].Value); err != nil {
				return err
			}
		}
	}

	return nil
}

// listChoices numbers the items on standard error, for a person to answer
// by number off a terminal.
func (c *Console) listChoices(lines []item) {
	if _, scripted := c.Input.(answerer); c.Input == nil || scripted {
		return
	}
	for i, line := range lines {
		hint := ""
		if line.hint != "" {
			hint = "  " + terminal.Muted.Paint(line.hint, c.colors.stderr)
		}
		fmt.Fprintf(c.stderr, "  %s %s%s\n", terminal.Muted.Paint(strconv.Itoa(i+1)+")", c.colors.stderr), line.label, hint)
	}
}

func newPrompt(question string, options []Option) *prompt {
	p := &prompt{question: question}
	for _, option := range options {
		option(p)
	}

	return p
}

// newTextPrompt returns a prompt whose answer is its text, with its
// default and checks as strings.
func newTextPrompt(question string, options []Option) (*prompt, error) {
	p := newPrompt(question, options)
	answer, ok, err := defaultOf[string](p)
	if ok {
		p.fallback = &answer
	}
	if err == nil {
		p.checks, err = checksOf[string](p)
	}

	return p, err
}

// defaultOf returns the prompt's Default as a T, and whether it has one.
func defaultOf[T any](p *prompt) (T, bool, error) {
	answer, ok := p.answer.(T)
	if p.hasAnswer && !ok {
		return answer, false, mistyped[T](p.question, p.answer)
	}

	return answer, p.hasAnswer, nil
}

// mistyped is the error of a prompt's default that isn't of the type T
// of its answers.
func mistyped[T any](question string, value any) error {
	return fmt.Errorf("console: the default %v of the prompt %q is a %T, but its answers are %v", value, question, value, reflect.TypeFor[T]())
}

// notAChoice is the error of a menu's default that isn't one of its
// choices.
func notAChoice(question string, value any) error {
	return fmt.Errorf("console: the default %v of the prompt %q isn't one of its choices", value, question)
}

// unanswered is the error of a prompt that needs an answer when there's no
// input, and without the default it names, such as "a default".
func unanswered(question, fallback string) error {
	return fmt.Errorf("the prompt `%s` needs an answer, but nobody can give one: pass the value as an option, or give the prompt %s", question, fallback)
}

// checksOf returns the prompt's Validate checks, which take a T.
func checksOf[T any](p *prompt) ([]func(T) error, error) {
	checks := make([]func(T) error, len(p.validators))
	for i, validator := range p.validators {
		check, ok := validator.(func(T) error)
		if !ok {
			return nil, fmt.Errorf("console: the prompt %q validates its answers as %v, but they're %v", p.question, reflect.TypeOf(validator).In(0), reflect.TypeFor[T]())
		}
		checks[i] = check
	}

	return checks, nil
}

// check returns an answer's value, or the message to show when the prompt
// doesn't accept it.
func (p *prompt) check(answer string) (string, error) {
	if answer == "" && p.fallback != nil {
		return *p.fallback, nil
	}
	if answer == "" && p.required {
		return "", notAccepted("An answer is required.")
	}
	if p.parse != nil {
		value, err := p.parse(answer)
		if err != nil {
			return "", err
		}
		answer = value
	}
	for _, check := range p.checks {
		if err := check(answer); err != nil {
			return "", err
		}
	}

	return answer, nil
}

// keyboard returns Input when prompts read it key by key: a terminal that
// shows the prompts' markers.
func (c *Console) keyboard() (*os.File, bool) {
	file, ok := c.Input.(*os.File)

	return file, ok && c.marks
}

// ask asks until the answer is one the prompt accepts.
func (c *Console) ask(ctx context.Context, p *prompt) (string, error) {
	switch input := c.Input.(type) {
	case nil:
		if p.fallback == nil {
			return "", unanswered(p.question, "a default")
		}

		return *p.fallback, nil
	case answerer:
		answer, err := input.Answer(p.question)
		if err != nil {
			return "", err
		}
		value, err := p.check(strings.TrimSpace(answer))
		if err != nil {
			return "", fmt.Errorf("the answer `%s` to `%s` isn't accepted: %w", answer, p.question, err)
		}

		return value, nil
	}

	if file, ok := c.keyboard(); ok && !p.secret {
		return c.edit(ctx, file, p)
	}

	c.spaceAfterPrompt()
	if p.hint != "" {
		io.WriteString(c.stderr, terminal.Muted.Paint("  "+p.hint, c.colors.stderr)+"\n")
	}
	formatQuestion := func(tone terminal.Tone) string {
		question := p.question
		if p.suffix != "" {
			question += " " + terminal.Muted.Paint(p.suffix, c.colors.stderr)
		}
		if c.marks {
			question = tone.Paint("›", c.colors.stderr) + " " + question
		}

		return question
	}
	tone := terminal.Accent

	for {
		io.WriteString(c.stderr, formatQuestion(tone)+" ")
		line, err := c.readLine(ctx, p.secret)
		for p.multiline && err == nil && strings.TrimSpace(line) != "" {
			var next string
			if next, err = c.readLine(ctx, false); strings.TrimSpace(next) != "" {
				line += next
			} else {
				break
			}
		}
		switch {
		case ctx.Err() != nil:
			io.WriteString(c.stderr, "\n")
			return "", ctx.Err()
		case err != nil && !errors.Is(err, io.EOF):
			return "", err
		}
		if p.secret || errors.Is(err, io.EOF) {
			// The terminal didn't echo the Enter key.
			io.WriteString(c.stderr, "\n")
		}

		value, invalid := p.check(strings.TrimSpace(line))
		if invalid == nil {
			if c.marks {
				c.answered = true
			} else {
				io.WriteString(c.stderr, "\n")
			}
			return value, nil
		}
		if err != nil {
			return "", fmt.Errorf("the prompt `%s` needs an answer: %w", p.question, invalid)
		}
		tone = terminal.Warning
		if c.marks {
			io.WriteString(c.stderr, "  "+terminal.Warning.Paint("▲", c.colors.stderr)+" "+invalid.Error()+"\n")
		} else {
			io.WriteString(c.stderr, "  "+invalid.Error()+"\n")
		}
	}
}

// readLine reads a line of Input, or returns early when ctx ends or the
// command's trapped Ctrl+C or SIGTERM arrives. The read then stays blocked,
// so the command should return. Other trapped signals that arrive while it
// waits are dropped. A secret line isn't shown as it's typed on a terminal.
func (c *Console) readLine(ctx context.Context, secret bool) (string, error) {
	type read struct {
		line string
		err  error
	}
	lines := make(chan read, 1)
	completed := false

	file, isFile := c.Input.(*os.File)
	if secret && isFile && term.IsTerminal(int(file.Fd())) {
		fd := int(file.Fd())
		state, err := term.GetState(fd)
		if err != nil {
			return "", err
		}
		// ReadPassword turns echo back on when it returns, which it doesn't
		// when ctx ends or a trapped signal interrupts the prompt first.
		defer func() {
			if !completed {
				term.Restore(fd, state)
			}
		}()
		go func() {
			line, err := term.ReadPassword(fd)
			lines <- read{string(line), err}
		}()
	} else {
		if c.lines == nil {
			c.lines = bufio.NewReader(c.Input)
		}
		go func() {
			line, err := c.lines.ReadString('\n')
			lines <- read{line, err}
		}()
	}

	for {
		select {
		case r := <-lines:
			completed = true
			return r.line, r.err
		case <-ctx.Done():
			return "", ctx.Err()
		case sig := <-c.Signals:
			// A command that traps Ctrl+C still stops at a prompt, as it
			// does in a menu, since its context never ends.
			if sig == os.Interrupt || sig == syscall.SIGTERM {
				io.WriteString(c.stderr, "\n")
				return "", interrupted
			}
		}
	}
}
