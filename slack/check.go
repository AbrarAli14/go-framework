package slack

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Validate checks the message against Slack's Block Kit limits before sending
// so invalid messages fail early in application code and tests. When
// validation fails, the returned error lists every violation and its block:
//
//	slack: the message can't be sent: block 3 (section): text has 3,214 characters; Slack allows 3,000
func (m Message) Validate() error {
	c := &check{place: "the message"}
	if m.Text == "" {
		c.fail("has no text")
	}
	if len(m.Blocks) > 50 {
		c.fail(fmt.Sprintf("has %d blocks; Slack allows 50", len(m.Blocks)))
	}
	for i, block := range m.Blocks {
		c.block(i+1, block)
	}
	if len(c.problems) == 0 {
		return nil
	}

	return errors.New("slack: the message can't be sent: " + strings.Join(c.problems, "; "))
}

type check struct {
	place    string
	problems []string
}

func (c *check) block(number int, block Block) {
	if block == nil {
		c.place = fmt.Sprintf("block %d", number)
		c.fail("is nil")
		return
	}
	c.place = fmt.Sprintf("block %d (%s)", number, block.kind())
	switch b := block.(type) {
	case Header:
		c.length("text", b.Text, 150)
	case Section:
		c.section(b)
	case Image:
		c.image(b)
	case Context:
		c.count("elements", len(b.Elements), 1, 10)
		for _, element := range b.Elements {
			switch e := element.(type) {
			case Markdown:
				c.length("text", string(e), 3000)
			case Image:
				c.elementImage(e)
			case nil:
				c.fail("has a nil element")
			}
		}
	case Actions:
		c.count("elements", len(b.Elements), 1, 25)
		for _, element := range b.Elements {
			if _, ok := element.(Image); ok {
				c.fail("has an image; images go in sections and context blocks")
				continue
			}
			c.element(element)
		}
	}
}

func (c *check) section(s Section) {
	if s.Text == "" && len(s.Fields) == 0 {
		c.fail("needs text or fields")
	}
	c.length("text", string(s.Text), 3000)
	if len(s.Fields) > 10 {
		c.fail(fmt.Sprintf("has %d fields; Slack allows 10", len(s.Fields)))
	}
	for _, field := range s.Fields {
		c.length("a field", string(field.markdown()), 2000)
	}
	if s.Accessory != nil {
		c.element(s.Accessory)
	}
}

func (c *check) element(element Element) {
	switch e := element.(type) {
	case Button:
		c.button(e)
	case Image:
		c.elementImage(e)
	case Select:
		c.choices("a menu", e.Placeholder, e.Options, 100)
	case Overflow:
		c.choices("an overflow menu", "", e.Options, 5)
	case UsersSelect:
		c.picker(e.Placeholder, e.Action)
	case ConversationsSelect:
		c.picker(e.Placeholder, e.Action)
	case nil:
		c.fail("has a nil element")
	}
}

func (c *check) choices(what, placeholder string, options []Option, most int) {
	c.length("a menu's placeholder", placeholder, 150)
	c.count(what+"'s options", len(options), 1, most)
	name := ""
	for _, option := range options {
		c.length("an option's label", option.Label, 75)
		action := encode(option.Action)
		c.action("an option's action", action, action.json, 150)
		if name != "" && action.name != "" && action.name != name {
			c.fail(fmt.Sprintf("has options with the actions %s and %s; a menu's options run one type of action", name, action.name))
		}
		name = cmp.Or(name, action.name)
	}
}

func (c *check) picker(placeholder string, action Action) {
	c.length("a menu's placeholder", placeholder, 150)
	encoded := encode(action)
	c.action("a menu's action", encoded, encoded.pickerID(), 255)
}

// action checks an action, which serializes into what the element carries.
func (c *check) action(what string, action encoded, carried string, most int) {
	if action.err != nil {
		c.fail(fmt.Sprintf("has an action %s that couldn't be encoded: %v", cmp.Or(action.name, "(nil)"), action.err))
		return
	}
	c.limit(what, carried, most, ", so keep an action's fields to IDs")
}

func (c *check) button(b Button) {
	c.length("a button's label", b.Label, 75)
	c.length("a button's URL", b.URL, 3000)
	switch {
	case b.URL != "" && b.Action != nil:
		c.fail("has a button with a URL and an action; give it one")
	case b.Action != nil:
		action := encode(b.Action)
		c.action("a button's action", action, action.json, 2000)
	}
	if b.Confirm != nil {
		c.confirm(b.Confirm)
	}
}

func (c *check) confirm(confirm *Confirm) {
	title, yes, no := confirm.labels()
	c.length("a confirmation's title", title, 100)
	c.length("a confirmation's text", confirm.Text, 300)
	c.length("a confirmation's button", yes, 30)
	c.length("a confirmation's button", no, 30)
}

func (c *check) image(i Image) {
	c.length("the image URL", i.URL, 3000)
	c.length("the alternative text", i.AltText, 2000)
	c.length("the title", i.Title, 2000)
}

func (c *check) elementImage(i Image) {
	c.image(i)
	if i.Title != "" {
		c.fail("has an image with a title; only image blocks have titles")
	}
}

func (c *check) length(what, text string, most int) {
	c.limit(what, text, most, "")
}

func (c *check) limit(what, text string, most int, advice string) {
	if length := utf8.RuneCountInString(text); length > most {
		c.fail(fmt.Sprintf("%s has %s characters; Slack allows %s%s", what, thousands(length), thousands(most), advice))
	}
}

func (c *check) count(what string, count, least, most int) {
	if count < least || count > most {
		c.fail(fmt.Sprintf("has %d %s; Slack allows %d to %d", count, what, least, most))
	}
}

func (c *check) fail(problem string) {
	c.problems = append(c.problems, c.place+": "+problem)
}

// thousands formats 3214 as 3,214.
func thousands(n int) string {
	digits := strconv.Itoa(n)
	var grouped strings.Builder
	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			grouped.WriteByte(',')
		}
		grouped.WriteRune(digit)
	}

	return grouped.String()
}
