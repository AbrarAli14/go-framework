package slack

import (
	"fmt"
	"strings"
	"time"
)

// Markdown is text formatted in Slack's mrkdwn syntax (*bold*, _italic_,
// `code`, mentions, and links) that Laravel sends without further escaping.
// String literals assigned to [Markdown] fields are treated as trusted markup.
//
// Pass untrusted text such as user input through [Escape] or [Markdownf],
// which escape &, <, and > so user text cannot inject <!channel> mentions or
// forged links. Never convert untrusted strings directly with Markdown(s).
type Markdown string

// Escape converts plain text into safe [Markdown] by escaping &, <, and >.
func Escape(text string) Markdown {
	return Markdown(escaper.Replace(text))
}

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// Markdownf formats [Markdown] like [fmt.Sprintf], escaping every argument
// except values that are already [Markdown]:
//
//	text := slack.Markdownf("*%s* replied to %s", name, slack.Mention("U0123ABC"))
//
// The format string itself is treated as trusted mrkdwn and is not escaped.
// Each non-Markdown argument is formatted with its verb before escaping, so
// %8s pads before escaping.
func Markdownf(format string, args ...any) Markdown {
	escaped := make([]any, len(args))
	for i, arg := range args {
		escaped[i] = escaping{arg}
	}

	return Markdown(fmt.Sprintf(format, escaped...))
}

// escaping formats a Markdownf argument with its verb, then escapes it
// unless it's Markdown.
type escaping struct {
	value any
}

func (e escaping) Format(f fmt.State, verb rune) {
	formatted := fmt.Sprintf(fmt.FormatString(f, verb), e.value)
	if _, ok := e.value.(Markdown); !ok {
		formatted = escaper.Replace(formatted)
	}
	_, _ = f.Write([]byte(formatted))
}

// Mention formats a Slack user mention for userID, such as "U0123ABCDEF",
// which notifies that user.
func Mention(userID string) Markdown {
	return Markdown("<@" + linkPart(userID) + ">")
}

// Link formats a Slack mrkdwn link to url with an escaped label.
func Link(url, label string) Markdown {
	return Markdown("<" + linkPart(url) + "|" + escaper.Replace(label) + ">")
}

// Date formats t as a Slack date token that renders in each viewer's local
// time zone, such as "Oct 30th at 4:05 PM", falling back to UTC on clients
// that do not support date tokens.
func Date(t time.Time) Markdown {
	return Markdown(fmt.Sprintf("<!date^%d^{date_short_pretty} at {time}|%s>", t.Unix(), t.UTC().Format("2006-01-02 15:04 UTC")))
}

// linkPart keeps a value from closing the <...> it sits in or starting a
// label.
func linkPart(value string) string {
	return linkEscaper.Replace(value)
}

var linkEscaper = strings.NewReplacer("|", "%7C", "<", "%3C", ">", "%3E")
