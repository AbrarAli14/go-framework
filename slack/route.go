package slack

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/notification"
)

// Route identifies where a recipient receives Slack messages, either as a
// channel posted via a bot token or as an incoming webhook URL:
//
//	slack.Route{Channel: "C0123ABCDEF"}
//	slack.Route{Channel: "C0123ABCDEF", Token: installation.BotToken}
//	slack.Route{Webhook: "https://hooks.slack.com/services/T0/B0/XXXX"}
//
// The zero Route skips the Slack channel for that recipient. [Route.String]
// redacts both Token and Webhook.
type Route struct {
	// Channel is a Slack channel ID (such as "C0123ABCDEF"), a user ID for a
	// direct message, or a channel name (such as "#ops"). Prefer IDs because
	// they survive channel renames.
	Channel string `json:"channel,omitzero"`
	// Token is the bot token used to post to Channel, such as the token from a
	// workspace [Installation]. An empty string uses SLACK_BOT_TOKEN.
	Token string `json:"token,omitzero"`
	// Webhook is an incoming webhook URL that posts to its configured channel
	// without a bot token. Set either Channel or Webhook, not both.
	Webhook string `json:"webhook,omitzero"`
}

// String returns a log-safe description of r with Token and Webhook redacted.
func (r Route) String() string {
	switch {
	case r.Webhook != "":
		return "webhook [redacted]"
	case r.Token != "":
		return r.Channel + " with token [redacted]"
	}

	return r.Channel
}

// Notifiable receives Slack notifications at a [Route]. Returning the zero
// [Route] skips the Slack channel for that recipient.
type Notifiable interface {
	SlackRoute() Route
}

// Channel delivers notification [Message] values to each recipient's
// [Notifiable.SlackRoute]. Laravel registers Channel automatically, so
// notifications can include a [Message] in their Channels slice.
var Channel = notification.NewChannel("slack", Notifiable.SlackRoute, func(ctx context.Context, route Route, message Message) error {
	return from(ctx, "slack.Channel").post(ctx, route, message)
})

func (b *Bot) post(ctx context.Context, route Route, message Message) error {
	if err := message.Validate(); err != nil {
		return err
	}
	if route.Webhook != "" && route.Channel != "" {
		return errors.New("slack: the route has a channel and a webhook: give it one")
	}
	if route.Webhook == "" && route.Channel == "" {
		return errors.New("slack: the route has no channel or webhook: set Channel or Webhook")
	}
	if recorder, ok := b.recorder.Get(); ok {
		recorder.Record(Post{Route: route, Message: message})
		return nil
	}
	w, err := message.wire()
	if err != nil {
		return err
	}

	switch {
	case route.Webhook != "":
		err = postWebhook(ctx, route.Webhook, w)
	default:
		err = postMessage(ctx, route, w)
	}
	if err == nil {
		b.logger.DebugContext(ctx, "Slack message posted", "route", route.String())
	}

	return err
}

func postMessage(ctx context.Context, route Route, message wireMessage) error {
	cfg := config.From(ctx).Slack
	token := cmp.Or(route.Token, cfg.BotToken)
	if token == "" {
		return errors.New("slack: the route has no bot token: set SLACK_BOT_TOKEN or give the route a Token")
	}
	message.Channel = route.Channel
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}

	res, err := client(cfg).Token(token).Body(body, "application/json; charset=utf-8").Post(ctx, "https://slack.com/api/chat.postMessage")
	if err != nil {
		return fmt.Errorf("slack: couldn't send the message to Slack: %w", err)
	}
	if !res.Successful() {
		return &RejectedError{Status: res.Status, Err: fmt.Errorf("slack: Slack refused the message with HTTP %d", res.Status)}
	}
	type postReply struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	reply, err := res.JSON[postReply]()
	if err != nil {
		return fmt.Errorf("slack: Slack's answer doesn't decode: %w", err)
	}
	if !reply.OK {
		return &RejectedError{Status: res.Status, Code: reply.Error, Err: fmt.Errorf("slack: Slack refused the message: %s", reply.Error)}
	}

	return nil
}

// postWebhook posts to a webhook, whose URL is its secret, so no error
// holds the HTTP client's error, which names the URL.
func postWebhook(ctx context.Context, url string, message wireMessage) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	res, err := client(config.From(ctx).Slack).RedactURL().Body(body, "application/json; charset=utf-8").Post(ctx, url)
	if err != nil {
		return errors.New("slack: couldn't send the message to Slack's webhook: no response arrived")
	}
	if !res.Successful() {
		return &RejectedError{Status: res.Status, Err: fmt.Errorf("slack: Slack's webhook refused the message with HTTP %d: %s", res.Status, res.Text())}
	}

	return nil
}

func client(cfg config.Slack) *httpclient.Client {
	return httpclient.Timeout(cmp.Or(cfg.Timeout, 10*time.Second))
}

// RejectedError reports that Slack rejected an API or webhook request, such as
// posting a message or completing an OAuth installation.
type RejectedError struct {
	// Status is the HTTP status code returned by Slack.
	Status int
	// Code is the Slack API error code from an {"ok": false} response, such as
	// "channel_not_found", or empty for an HTTP-level rejection.
	Code string
	// Err describes the rejection.
	Err error
}

// Error returns the rejection message.
func (e *RejectedError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the underlying rejection error.
func (e *RejectedError) Unwrap() error {
	return e.Err
}

// Permanent reports whether retrying cannot succeed. It returns true for Slack
// error codes other than rate limits and transient outages, and for 4xx HTTP
// statuses other than 408, 409, and 429. Queued notifications stop retrying
// when Permanent returns true.
func (e *RejectedError) Permanent() bool {
	if e.Code != "" {
		switch e.Code {
		case "ratelimited", "rate_limited", "internal_error", "fatal_error", "service_unavailable", "request_timeout":
			return false
		}

		return true
	}

	return httpclient.PermanentStatus(e.Status)
}
