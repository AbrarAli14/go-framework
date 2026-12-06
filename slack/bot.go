// Package slack builds Slack Block Kit messages, delivers them through
// notifications, installs workspaces via OAuth, and handles interactive
// buttons and menus.
//
// Notifications post to Slack through [Channel] by returning a [Message] built
// from blocks such as [Header], [Section], and [Actions]:
//
//	slack.Message{
//		Text: slack.Markdownf("%s was deployed", site.Name),
//		Blocks: []slack.Block{
//			slack.Header{Text: "Deployment finished"},
//			slack.Section{Text: slack.Markdownf("Deployed `%s` to *%s*.", commit, site.Name)},
//			slack.Actions{Elements: []slack.Element{slack.Button{Label: "View deployment", URL: url, Style: slack.Primary}}},
//		},
//	}
//
// Escape untrusted user text with [Escape] or [Markdownf] so it cannot inject
// mentions or links, and build Slack markup with [Mention], [Link], and
// [Date]. Attach an [Action] to any [Button] or menu and mount [Interactions]
// to receive Slack's callback requests.
package slack

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"

	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/scope"
)

// Recorder captures outgoing Slack posts and interaction responses during
// tests instead of sending them to Slack, such as slacktest.Fake.
type Recorder interface {
	// Record stores one outgoing post. Implementations must be safe for
	// concurrent calls.
	Record(post Post)
}

// Post represents a Slack notification message or an action response captured
// by a [Recorder].
type Post struct {
	// Route is the destination for a notification post. For an action
	// response, Route.Channel holds the channel ID of the clicked message.
	Route Route
	// Message is the validated Slack message. It is empty for [Deleted]
	// responses.
	Message Message
	// Response identifies how an action answered an interaction, or is empty
	// for a notification post.
	Response Response
}

// Response identifies how an [Action] responded to an [Interaction], as
// recorded on a [Post].
type Response string

const (
	// Replied records an ephemeral reply sent with [Interaction.Reply].
	Replied Response = "reply"
	// Updated records an in-place replacement sent with [Interaction.Update].
	Updated Response = "update"
	// Deleted records a message deletion sent with [Interaction.Delete].
	Deleted Response = "delete"
)

// Options configures the [Bot] returned by [New].
type Options struct {
	// Actions lists one value of each [Action] type used by interactive
	// buttons and menus, such as actions.Refund{}, so [Interactions] and queue
	// workers can resolve actions by name.
	Actions []Action
	// Queue enqueues actions received by [Interactions].
	Queue QueueFunc
	// Logger receives a debug log entry for each posted message and warnings
	// for unknown actions. Nil uses [slog.Default].
	Logger *slog.Logger
}

// Bot posts Slack messages and dispatches interactive [Action] callbacks for
// an application. [Channel] and [Interactions] resolve the application's bot
// from the request or job context.
type Bot struct {
	recorder fake.Slot[Recorder]
	logger   *slog.Logger
	actions  map[string]reflect.Type
	queue    QueueFunc
}

// New constructs a [Bot] from options. It returns an error if any entry in
// options.Actions is nil or if two action types share the same name.
func New(options Options) (*Bot, error) {
	b := &Bot{
		logger:  cmp.Or(options.Logger, slog.Default()),
		actions: map[string]reflect.Type{},
		queue:   options.Queue,
	}
	var errs []error
	for _, action := range options.Actions {
		if action == nil {
			errs = append(errs, errors.New("slack: an action is nil: list a value of each action type, such as actions.Refund{}"))
			continue
		}
		name, typ := actionName(action), reflect.TypeOf(action)
		if other, ok := b.actions[name]; ok && other != typ {
			errs = append(errs, fmt.Errorf("slack: %s and %s are both named %s: give one an ActionName method", other, typ, name))
			continue
		}
		b.actions[name] = typ
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return b, nil
}

// Fake installs r to capture all subsequent posts and action responses instead
// of sending them to Slack. Messages are still validated before recording.
// Fake returns false without making changes if a fake is already installed.
func (b *Bot) Fake(r Recorder) bool {
	return b.recorder.Set(r)
}

// from returns the bot of the application that ctx carries. function names
// the exported function that needed it, for the panic.
func from(ctx context.Context, function string) *Bot {
	return scope.Get[interface{ Slack() *Bot }](ctx, function).Slack()
}
