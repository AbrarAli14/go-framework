package slack

import (
	"cmp"
	"strings"
)

// Block represents a Block Kit block in a [Message]: [Header], [Section],
// [Divider], [Image], [Context], [Actions], or [JSONBlock] for custom blocks.
type Block interface {
	// kind names the block in Slack's limit errors, such as section.
	kind() string
	wire() any
}

// Element represents an interactive control or image inside an [Actions] block
// or a [Section] accessory: [Button], [Select], [Overflow], [UsersSelect],
// [ConversationsSelect], or [Image] (in sections only).
type Element interface {
	element() any
}

// ContextElement represents an item inside a [Context] block: [Markdown] or
// [Image].
type ContextElement interface {
	contextElement() any
}

type text struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func plain(s string) *text {
	return &text{Type: "plain_text", Text: s}
}

func mrkdwn(m Markdown) *text {
	return &text{Type: "mrkdwn", Text: string(m)}
}

func (m Markdown) contextElement() any {
	return mrkdwn(m)
}

// Header displays large, bold plain text of up to 150 characters.
type Header struct {
	// Text is the plain-text heading displayed by the block.
	Text string
}

func (Header) kind() string { return "header" }

func (h Header) wire() any {
	return struct {
		Type string `json:"type"`
		Text *text  `json:"text"`
	}{"header", plain(h.Text)}
}

// Section displays [Markdown] text, up to ten two-column [Field] entries, and
// an optional [Element] accessory such as a button, menu, or image:
//
//	slack.Section{
//		Text:      slack.Markdownf("%s paid invoice *#42*.", customer.Name),
//		Fields:    []slack.Field{{Label: "Amount", Value: "$1,200"}, {Label: "Plan", Value: slack.Escape(plan)}},
//		Accessory: slack.Button{Label: "View", URL: "https://example.com/invoices/42"},
//	}
type Section struct {
	// Text is the section's main mrkdwn content, up to 3,000 characters.
	Text Markdown
	// Fields lists up to ten labeled key-value entries shown in two columns.
	Fields []Field
	// Accessory places a button, menu, or image beside the section content.
	Accessory Element
}

// Field is a labeled key-value entry inside a [Section], rendered with Label
// in bold above Value.
type Field struct {
	// Label is the field heading, rendered in bold.
	Label Markdown
	// Value is the field body shown below Label.
	Value Markdown
}

func (Section) kind() string { return "section" }

func (s Section) wire() any {
	section := struct {
		Type      string  `json:"type"`
		Text      *text   `json:"text,omitzero"`
		Fields    []*text `json:"fields,omitzero"`
		Accessory any     `json:"accessory,omitzero"`
	}{Type: "section"}
	if s.Text != "" {
		section.Text = mrkdwn(s.Text)
	}
	for _, field := range s.Fields {
		section.Fields = append(section.Fields, mrkdwn(field.markdown()))
	}
	if s.Accessory != nil {
		section.Accessory = s.Accessory.element()
	}

	return section
}

func (f Field) markdown() Markdown {
	return "*" + f.Label + "*\n" + f.Value
}

// Divider renders a horizontal rule between blocks.
type Divider struct{}

func (Divider) kind() string { return "divider" }

func (Divider) wire() any {
	return struct {
		Type string `json:"type"`
	}{"divider"}
}

// Image displays an image from a public URL with alternative text for screen
// readers. It can be used as a standalone [Block], a [Section] accessory, or a
// [Context] element. Title is only allowed when Image is a standalone block.
type Image struct {
	// URL is the public image URL, up to 3,000 characters.
	URL string
	// AltText describes the image for screen readers, up to 2,000 characters.
	AltText string
	// Title is an optional plain-text caption shown only on standalone image
	// blocks, up to 2,000 characters.
	Title string
}

func (Image) kind() string { return "image" }

func (i Image) wire() any {
	return struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url"`
		AltText  string `json:"alt_text"`
		Title    *text  `json:"title,omitzero"`
	}{"image", i.URL, i.AltText, i.title()}
}

func (i Image) title() *text {
	if i.Title == "" {
		return nil
	}

	return plain(i.Title)
}

func (i Image) element() any {
	return i.wire()
}

func (i Image) contextElement() any {
	return i.wire()
}

// Context displays secondary information, such as small text and icons, in a
// compact row of up to ten [ContextElement] items.
type Context struct {
	// Elements holds between 1 and 10 [Markdown] or [Image] items.
	Elements []ContextElement
}

func (Context) kind() string { return "context" }

func (c Context) wire() any {
	elements := make([]any, len(c.Elements))
	for i, element := range c.Elements {
		elements[i] = element.contextElement()
	}

	return struct {
		Type     string `json:"type"`
		Elements []any  `json:"elements"`
	}{"context", elements}
}

// Actions groups interactive buttons and menus side by side in a row of up to
// 25 elements. Images are not allowed inside an Actions block.
type Actions struct {
	// Elements holds between 1 and 25 interactive [Element] controls.
	Elements []Element
}

func (Actions) kind() string { return "actions" }

func (a Actions) wire() any {
	elements := make([]any, len(a.Elements))
	for i, element := range a.Elements {
		elements[i] = element.element()
	}

	return struct {
		Type     string `json:"type"`
		Elements []any  `json:"elements"`
	}{"actions", elements}
}

// JSONBlock sends raw Slack Block Kit JSON for block types without a dedicated
// Go struct in this package, such as rich_text:
//
//	slack.JSONBlock{
//		"type":     "rich_text",
//		"elements": []any{map[string]any{"type": "rich_text_section", "elements": []any{map[string]any{"type": "text", "text": "v2.0"}}}},
//	}
//
// [Message.Validate] counts JSONBlock toward Slack's 50-block limit but does
// not validate its internal fields.
type JSONBlock map[string]any

func (JSONBlock) kind() string { return "JSON" }

func (b JSONBlock) wire() any {
	return map[string]any(b)
}

// Style sets the visual emphasis of a [Button].
type Style string

const (
	// Primary styles the button green for the primary action in a block.
	Primary Style = "primary"
	// Danger styles the button red for destructive actions.
	Danger Style = "danger"
)

// Button renders a clickable button that either opens a URL or triggers an
// [Action]:
//
//	slack.Button{Label: "View invoice", URL: "https://example.com/invoices/42", Style: slack.Primary}
//	slack.Button{Label: "Refund", Action: actions.Refund{InvoiceID: 42}, Style: slack.Danger, Confirm: &slack.Confirm{Text: "Refund $1,200?"}}
//
// Set either URL or Action, not both.
type Button struct {
	// Label is the button's plain text, up to 75 characters.
	Label string
	// URL opens the given web page in the user's browser, up to 3,000
	// characters.
	URL string
	// Action runs when a user clicks the button. Its JSON encoding may be up
	// to 2,000 characters.
	Action Action
	// Style sets optional [Primary] or [Danger] button styling.
	Style Style
	// Confirm prompts the user with a confirmation dialog before triggering
	// the click.
	Confirm *Confirm
}

func (b Button) element() any {
	button := struct {
		Type     string `json:"type"`
		Text     *text  `json:"text"`
		URL      string `json:"url,omitzero"`
		ActionID string `json:"action_id,omitzero"`
		Value    string `json:"value,omitzero"`
		Style    Style  `json:"style,omitzero"`
		Confirm  any    `json:"confirm,omitzero"`
	}{Type: "button", Text: plain(b.Label), URL: b.URL, Style: b.Style, Confirm: b.Confirm.wire()}
	if b.Action != nil {
		action := encode(b.Action)
		button.ActionID = actionID(action.name, "button", action.json)
		button.Value = action.json
	}

	return button
}

// Select renders a static dropdown menu of up to 100 options, each triggering
// its [Action] when chosen. All options in a menu must share the same action
// type:
//
//	slack.Select{Placeholder: "Set priority", Options: []slack.Option{
//		{Label: "Low", Action: actions.SetPriority{IncidentID: 7, Level: "low"}},
//		{Label: "High", Action: actions.SetPriority{IncidentID: 7, Level: "high"}},
//	}}
type Select struct {
	// Placeholder is the plain text displayed before a user picks an option,
	// up to 150 characters.
	Placeholder string
	// Options lists between 1 and 100 selectable choices.
	Options []Option
}

// Overflow renders a compact "⋯" menu containing up to five options, each
// triggering its [Action] when chosen. All options in an overflow menu must
// share the same action type.
type Overflow struct {
	// Options lists between 1 and 5 selectable choices.
	Options []Option
}

// Option is a single choice inside a [Select] or [Overflow] menu.
type Option struct {
	// Label is the option's plain text, up to 75 characters.
	Label string
	// Action runs when the user selects this option. Its JSON encoding may be
	// up to 150 characters.
	Action Action
}

func (s Select) element() any {
	return choices("static_select", s.Placeholder, s.Options)
}

func (o Overflow) element() any {
	return choices("overflow", "", o.Options)
}

// choices is a menu of options in Slack's JSON. Its action ID differs
// between menus with different options, as Slack requires in one block.
func choices(kind, placeholder string, options []Option) any {
	type option struct {
		Text  *text  `json:"text"`
		Value string `json:"value"`
	}
	menu := struct {
		Type        string   `json:"type"`
		ActionID    string   `json:"action_id"`
		Options     []option `json:"options"`
		Placeholder *text    `json:"placeholder,omitzero"`
	}{Type: kind}
	if placeholder != "" {
		menu.Placeholder = plain(placeholder)
	}
	name := ""
	values := make([]string, len(options))
	for i, o := range options {
		action := encode(o.Action)
		name, values[i] = cmp.Or(name, action.name), action.json
		menu.Options = append(menu.Options, option{Text: plain(o.Label), Value: action.json})
	}
	menu.ActionID = actionID(name, kind, strings.Join(values, "\n"))

	return menu
}

// UsersSelect renders a Slack workspace user picker. Choosing a user runs
// Action with the selected user's ID in [Interaction.SelectedUser].
type UsersSelect struct {
	// Placeholder is the plain text shown before a user is chosen, up to 150
	// characters.
	Placeholder string
	// Action runs when a user is chosen. Its encoded name and JSON may be up
	// to 255 characters total.
	Action Action
}

// ConversationsSelect renders a Slack workspace channel and conversation
// picker. Choosing a conversation runs Action with the selected ID in
// [Interaction.SelectedConversation].
type ConversationsSelect struct {
	// Placeholder is the plain text shown before a conversation is chosen, up
	// to 150 characters.
	Placeholder string
	// Action runs when a conversation is chosen. Its encoded name and JSON may
	// be up to 255 characters total.
	Action Action
}

func (s UsersSelect) element() any {
	return picker("users_select", s.Placeholder, s.Action)
}

func (s ConversationsSelect) element() any {
	return picker("conversations_select", s.Placeholder, s.Action)
}

// picker is a menu of the workspace's users or conversations in Slack's
// JSON.
func picker(kind, placeholder string, action Action) any {
	menu := struct {
		Type        string `json:"type"`
		ActionID    string `json:"action_id"`
		Placeholder *text  `json:"placeholder,omitzero"`
	}{Type: kind, ActionID: encode(action).pickerID()}
	if placeholder != "" {
		menu.Placeholder = plain(placeholder)
	}

	return menu
}

// Confirm defines the confirmation dialog shown before a [Button] triggers its
// action. Empty Title, Confirm, and Deny fields default to "Are you sure?",
// "Confirm", and "Cancel":
//
//	&slack.Confirm{Text: "Refund $1,200 to Taylor?", Confirm: "Refund", Deny: "Keep"}
type Confirm struct {
	// Title is the dialog heading, up to 100 characters.
	Title string
	// Text is the dialog body explaining the action, up to 300 characters.
	Text string
	// Confirm is the confirmation button label, up to 30 characters.
	Confirm string
	// Deny is the cancel button label, up to 30 characters.
	Deny string
}

func (c *Confirm) labels() (title, confirm, deny string) {
	return cmp.Or(c.Title, "Are you sure?"), cmp.Or(c.Confirm, "Confirm"), cmp.Or(c.Deny, "Cancel")
}

func (c *Confirm) wire() any {
	if c == nil {
		return nil
	}
	title, confirm, deny := c.labels()

	return struct {
		Title   *text `json:"title"`
		Text    *text `json:"text"`
		Confirm *text `json:"confirm"`
		Deny    *text `json:"deny"`
	}{plain(title), plain(c.Text), plain(confirm), plain(deny)}
}
