package slack_test

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/notification"
	"go.laravel.com/notificationtest"
	"go.laravel.com/routing"
	"go.laravel.com/slack"
	"go.laravel.com/slacktest"
	"go.laravel.com/web"
)

func TestTextFromUsersIsEscapedAndMarkdownIsNot(t *testing.T) {
	for got, want := range map[slack.Markdown]string{
		slack.Escape("<!channel> & co"):                                             "&lt;!channel&gt; &amp; co",
		slack.Markdownf("*%s* replied to %s", "<!channel>", slack.Mention("U1")):    "*&lt;!channel&gt;* replied to <@U1>",
		slack.Markdownf("%.2f [%8s] [%9s]", 12.5, "<b>", slack.Markdown("<!here>")): "12.50 [     &lt;b&gt;] [  <!here>]",
		slack.Link("https://x.test/a|b>c", "<b>"):                                   "<https://x.test/a%7Cb%3Ec|&lt;b&gt;>",
		slack.Mention("U1>"): "<@U1%3E>",
		slack.Date(time.Date(2026, 10, 30, 11, 5, 0, 0, time.FixedZone("CDT", -5*3600))): "<!date^1793376300^{date_short_pretty} at {time}|2026-10-30 16:05 UTC>",
	} {
		if string(got) != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

type team struct {
	Route slack.Route
}

func (t team) SlackRoute() slack.Route { return t.Route }

type deployed struct {
	Message slack.Message
}

func (d deployed) Messages(team) (notification.Messages, error) {
	return notification.Messages{Channels: []any{d.Message}}, nil
}

func app(t testing.TB) *laraveltest.Client {
	cfg := laraveltest.Config()
	cfg.Slack.BotToken = "xoxb-app"

	return laraveltest.New(t, laravel.Options{Config: cfg})
}

var slackAccepts = httpclienttest.JSON(map[string]any{"ok": true})

func plain(text string) map[string]any { return map[string]any{"type": "plain_text", "text": text} }

func mrkdwn(text string) map[string]any { return map[string]any{"type": "mrkdwn", "text": text} }

func TestNotificationsPostBlockKitMessagesWithTheRoutesToken(t *testing.T) {
	client := app(t)
	api := httpclienttest.New(client).Respond("slack.com/api/*", slackAccepts)
	message := slack.Message{
		Text: slack.Markdownf("Invoice #42 was paid by %s", "<Taylor>"),
		Blocks: []slack.Block{
			slack.Header{Text: "Invoice paid"},
			slack.Section{
				Text:      "Taylor paid invoice *#42*.",
				Fields:    []slack.Field{{Label: "Amount", Value: "$1,200"}},
				Accessory: slack.Image{URL: "https://example.com/taylor.png", AltText: "Taylor"},
			},
			slack.Divider{},
			slack.Image{URL: "https://example.com/chart.png", AltText: "Revenue", Title: "This month"},
			slack.Context{Elements: []slack.ContextElement{slack.Image{URL: "https://example.com/logo.png", AltText: "Example"}, slack.Markdown("Sent by Example")}},
			slack.Actions{Elements: []slack.Element{
				slack.Button{Label: "View invoice", URL: "https://example.com/invoices/42", Style: slack.Primary, Confirm: &slack.Confirm{Text: "Leave Slack?"}},
			}},
			slack.JSONBlock{"type": "rich_text", "elements": []any{}},
		},
		Thread:           "1700000000.000100",
		HideLinkPreviews: true,
	}

	err := notification.Send(client.Context(), deployed{message}, team{slack.Route{Channel: "C0123", Token: "xoxb-installed"}})
	if err != nil {
		t.Fatal(err)
	}

	sent := api.Sent()
	if len(sent) != 1 || sent[0].URL != "https://slack.com/api/chat.postMessage" || !sent[0].HasHeader("Authorization", "Bearer xoxb-installed") {
		t.Fatalf("Slack got %+v, want one chat.postMessage with the route's token", sent)
	}
	body, err := sent[0].JSON[map[string]any]()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"channel":      "C0123",
		"text":         "Invoice #42 was paid by &lt;Taylor&gt;",
		"thread_ts":    "1700000000.000100",
		"unfurl_links": false,
		"blocks": []any{
			map[string]any{"type": "header", "text": plain("Invoice paid")},
			map[string]any{
				"type":      "section",
				"text":      mrkdwn("Taylor paid invoice *#42*."),
				"fields":    []any{mrkdwn("*Amount*\n$1,200")},
				"accessory": map[string]any{"type": "image", "image_url": "https://example.com/taylor.png", "alt_text": "Taylor"},
			},
			map[string]any{"type": "divider"},
			map[string]any{"type": "image", "image_url": "https://example.com/chart.png", "alt_text": "Revenue", "title": plain("This month")},
			map[string]any{"type": "context", "elements": []any{
				map[string]any{"type": "image", "image_url": "https://example.com/logo.png", "alt_text": "Example"},
				mrkdwn("Sent by Example"),
			}},
			map[string]any{"type": "actions", "elements": []any{map[string]any{
				"type": "button", "text": plain("View invoice"), "url": "https://example.com/invoices/42", "style": "primary",
				"confirm": map[string]any{"title": plain("Are you sure?"), "text": plain("Leave Slack?"), "confirm": plain("Confirm"), "deny": plain("Cancel")},
			}}},
			map[string]any{"type": "rich_text", "elements": []any{}},
		},
	}
	if diff := cmp.Diff(want, body); diff != "" {
		t.Errorf("chat.postMessage body mismatch (-want +got):\n%s", diff)
	}
}

func TestRoutesWithoutATokenUseTheBotTokenAndWebhooksUseNone(t *testing.T) {
	client := app(t)
	api := httpclienttest.New(client).Respond("slack.com/api/*", slackAccepts)

	for _, route := range []slack.Route{{Channel: "#ops"}, {Webhook: "https://hooks.slack.com/services/T0/B0/X"}} {
		if err := notification.Send(client.Context(), deployed{slack.Message{Text: "Hi"}}, team{route}); err != nil {
			t.Fatal(err)
		}
	}

	sent := api.Sent()
	if len(sent) != 2 {
		t.Fatalf("Slack got %d requests, want 2", len(sent))
	}
	if !sent[0].HasHeader("Authorization", "Bearer xoxb-app") {
		t.Errorf("the channel route sent %q, want SLACK_BOT_TOKEN", sent[0].Header.Get("Authorization"))
	}
	if sent[1].URL != "https://hooks.slack.com/services/T0/B0/X" || sent[1].Header.Get("Authorization") != "" || string(sent[1].Body) != `{"text":"Hi"}` {
		t.Errorf("the webhook got %s with %q and %s, want the message without a token", sent[1].URL, sent[1].Header.Get("Authorization"), sent[1].Body)
	}
}

func TestMessagesOverSlacksLimitsFailBeforeAnyIsSent(t *testing.T) {
	client := app(t)
	api := httpclienttest.New(client)
	blocks := []slack.Block{slack.Header{Text: strings.Repeat("x", 151)}, slack.Section{Text: slack.Markdown(strings.Repeat("x", 3214))}}

	err := notification.Send(client.Context(), deployed{slack.Message{Text: "Hi", Blocks: blocks}}, team{slack.Route{Channel: "C1"}})

	want := "block 1 (header): text has 151 characters; Slack allows 150; block 2 (section): text has 3,214 characters; Slack allows 3,000"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Send returned %v, want an error that says %s", err, want)
	}
	api.AssertNothingSent()

	tooMany := make([]slack.Block, 51)
	for i := range tooMany {
		tooMany[i] = slack.Divider{}
	}
	checks := map[string]slack.Message{
		"the message: has no text":                                {},
		"the message: has 51 blocks; Slack allows 50":             {Text: "Hi", Blocks: tooMany},
		"block 1 (section): needs text or fields":                 {Text: "Hi", Blocks: []slack.Block{slack.Section{}}},
		"block 1 (actions): has 0 elements; Slack allows 1 to 25": {Text: "Hi", Blocks: []slack.Block{slack.Actions{}}},
		"block 1 (actions): has an image":                         {Text: "Hi", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{slack.Image{URL: "u"}}}}},
		"block 1 (context): has an image with a title":            {Text: "Hi", Blocks: []slack.Block{slack.Context{Elements: []slack.ContextElement{slack.Image{URL: "u", Title: "T"}}}}},
		"block 1 (context): has a nil element":                    {Text: "Hi", Blocks: []slack.Block{slack.Context{Elements: []slack.ContextElement{nil}}}},
		"block 1 (actions): a button's label has 76 characters":   {Text: "Hi", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{slack.Button{Label: strings.Repeat("x", 76), URL: "u"}}}}},
	}
	for want, message := range checks {
		if err := message.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate returned %v, want an error that says %s", err, want)
		}
	}
}

func TestOnlyLastingRefusalsArePermanent(t *testing.T) {
	refusal := func(code string) httpclienttest.Answer {
		return httpclienttest.JSON(map[string]any{"ok": false, "error": code})
	}
	for _, c := range []struct {
		route     slack.Route
		answer    httpclienttest.Answer
		permanent bool
	}{
		{slack.Route{Channel: "C1"}, refusal("channel_not_found"), true},
		{slack.Route{Channel: "C1"}, refusal("invalid_auth"), true},
		{slack.Route{Channel: "C1"}, refusal("ratelimited"), false},
		{slack.Route{Channel: "C1"}, refusal("internal_error"), false},
		{slack.Route{Channel: "C1"}, httpclienttest.Status(429), false},
		{slack.Route{Channel: "C1"}, httpclienttest.Status(503), false},
		{slack.Route{Webhook: "https://hooks.slack.com/services/T0/B0/X"}, httpclienttest.Status(404), true},
		{slack.Route{Webhook: "https://hooks.slack.com/services/T0/B0/X"}, httpclienttest.Status(500), false},
	} {
		client := app(t)
		httpclienttest.New(client).Respond("slack.com/*", c.answer)

		err := notification.Send(client.Context(), deployed{slack.Message{Text: "Hi"}}, team{c.route})

		refused, ok := errors.AsType[*slack.RejectedError](err)
		if !ok || refused.Permanent() != c.permanent {
			t.Errorf("%v: Send returned %v, want a refusal whose Permanent is %v", c.route, err, c.permanent)
		}
	}
}

func TestFailuresNeverShowTheWebhooksURL(t *testing.T) {
	secret := "https://hooks.slack.com/services/T0/B0/SECRET"
	for _, answer := range []httpclienttest.Answer{httpclienttest.FailedConnection(), httpclienttest.Status(500)} {
		client := app(t)
		httpclienttest.New(client).Respond("hooks.slack.com/*", answer)

		err := notification.Send(client.Context(), deployed{slack.Message{Text: "Hi"}}, team{slack.Route{Webhook: secret}})

		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("Send returned %v, want an error without the webhook's URL", err)
		}
	}
	if got := fmt.Sprint(slack.Route{Webhook: secret}, slack.Route{Channel: "C1", Token: "xoxb-secret"}); strings.Contains(got, "SECRET") || strings.Contains(got, "xoxb") {
		t.Errorf("routes print as %q, want their secrets left out", got)
	}
}

func TestAQueuedMessagePostsTheSameJSONAsASentOne(t *testing.T) {
	client := app(t)
	api := httpclienttest.New(client).Respond("slack.com/api/*", slackAccepts)
	message := slack.Message{
		Text:              "Deployed",
		Blocks:            []slack.Block{slack.Section{Text: "Deployed *forge*.", Fields: []slack.Field{{Label: "Commit", Value: "`abc`"}}}},
		ReplyBroadcast:    true,
		HideMediaPreviews: true,
	}
	to := team{slack.Route{Channel: "C1"}}

	if err := notification.Send(client.Context(), deployed{message}, to); err != nil {
		t.Fatal(err)
	}
	if err := notification.Queue(client.Context(), deployed{message}, to); err != nil {
		t.Fatal(err)
	}

	sent := api.Sent()
	if len(sent) != 2 || string(sent[0].Body) != string(sent[1].Body) {
		t.Fatalf("the sent and queued messages posted:\n%s\n%s\nwant the same JSON", sent[0].Body, sent[1].Body)
	}
	var decoded slack.Message
	if err := json.Unmarshal(sent[0].Body, &decoded); err != nil || !decoded.ReplyBroadcast || !decoded.HideMediaPreviews || decoded.HideLinkPreviews {
		t.Errorf("the message decoded as %+v, %v", decoded, err)
	}
}

func TestTheFakesRecordSlackMessages(t *testing.T) {
	ops := team{slack.Route{Channel: "C0123"}}

	client := app(t)
	posts := slacktest.New(client)
	if err := notification.Send(client.Context(), deployed{slack.Message{Text: "forge was deployed"}}, ops, team{}); err != nil {
		t.Fatal(err)
	}
	posts.AssertSentTimes(1)
	posts.AssertSent(func(post slack.Post) bool {
		return post.Route.Channel == "C0123" && post.Message.Text == "forge was deployed"
	})
	if err := notification.Send(client.Context(), deployed{slack.Message{}}, ops); err == nil {
		t.Error("the fake posted a message without text, want the send to fail as a real one would")
	}
	both := team{slack.Route{Channel: "C0123", Webhook: "https://hooks.slack.com/services/T0/B0/XXXX"}}
	if err := notification.Send(client.Context(), deployed{slack.Message{Text: "forge was deployed"}}, both); err == nil || !strings.Contains(err.Error(), "a channel and a webhook") {
		t.Errorf("the fake posted to a route with a channel and a webhook: %v, want the send to fail as a real one would", err)
	}
	tokenOnly := team{slack.Route{Token: "xoxb-installed"}}
	if err := notification.Send(client.Context(), deployed{slack.Message{Text: "forge was deployed"}}, tokenOnly); err == nil || !strings.Contains(err.Error(), "no channel or webhook") {
		t.Errorf("the fake posted to a route with only a token: %v, want the send to fail as a real one would", err)
	}
	posts.AssertSentTimes(1)

	client = app(t)
	notifications := notificationtest.New(client)
	if err := notification.Send(client.Context(), deployed{slack.Message{Text: "forge was deployed"}}, ops); err != nil {
		t.Fatal(err)
	}
	notifications.AssertSentTo(ops, func(sent notificationtest.Sent[deployed]) bool {
		message, ok := sent.Message[slack.Message]()
		return ok && strings.Contains(string(message.Text), "was deployed")
	})
}

func TestPostMessageEncodesChannelAsValidJSON(t *testing.T) {
	client := app(t)
	api := httpclienttest.New(client).Respond("slack.com/api/*", slackAccepts)

	if err := notification.Send(client.Context(), deployed{slack.Message{Text: "Hi"}}, team{slack.Route{Channel: "C\x01"}}); err != nil {
		t.Fatal(err)
	}

	body, err := api.Sent()[0].JSON[map[string]any]()
	if err != nil {
		t.Fatalf("chat.postMessage sent invalid JSON %s: %v", api.Sent()[0].Body, err)
	}
	if body["channel"] != "C\x01" {
		t.Errorf("channel = %q, want %q", body["channel"], "C\x01")
	}
}

func TestTheBuilderURLPreviewsTheBlocks(t *testing.T) {
	link, err := slack.Message{Text: "Hi", Blocks: []slack.Block{slack.Divider{}}}.BuilderURL()
	if err != nil {
		t.Fatal(err)
	}

	want := "https://app.slack.com/block-kit-builder#%7B%22blocks%22%3A%5B%7B%22type%22%3A%22divider%22%7D%5D%7D"
	if link != want {
		t.Errorf("BuilderURL() = %s, want %s", link, want)
	}
}

func TestWebhooksAndInteractionRepliesKeepTheirURLsOutOfTracesAndDebugLogs(t *testing.T) {
	const (
		webhookSecret  = "WEBHOOK_SECRET_7311"
		responseSecret = "RESPONSE_SECRET_7311"
		webhookURL     = "https://hooks.slack.com/services/T0/B0/" + webhookSecret
		responseURL    = "https://hooks.slack.com/actions/T1/1/" + responseSecret
	)

	for _, tc := range []struct {
		name   string
		answer httpclienttest.Answer
		wantOK bool
	}{
		{"ok", httpclienttest.Text("ok"), true},
		{"connection error", httpclienttest.FailedConnection(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			exporter := tracetest.NewInMemoryExporter()
			cfg := laraveltest.Config()
			cfg.Slack.SigningSecret = secret
			client := laraveltest.New(t, laravel.Options{
				Config:         cfg,
				Logger:         slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter)),
				SlackActions:   []slack.Action{refund{}},
				Routes: laravel.Routes{
					Web: func(route *routing.Router, _ *config.Config) {
						route.Get("/notify", func(r *web.Request) *web.Response {
							err := notification.Send(r, deployed{slack.Message{Text: "Hi"}}, team{slack.Route{Webhook: webhookURL}})
							if tc.wantOK && err != nil {
								return web.Fail(err)
							}
							return web.NoContent()
						})
					},
					API: func(route *routing.Router, _ *config.Config) {
						route.Handle("POST /slack/interactions", slack.Interactions{})
					},
				},
			})
			httpclienttest.New(client).Respond("hooks.slack.com/*", tc.answer)

			client.Get("/notify").AssertNoContent()

			button := map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}
			payload := clicked(button, map[string]any{"value": `{"invoice":42}`})
			payload["response_url"] = responseURL
			res := client.Do(signed(payload, 10*time.Second, secret))
			if tc.wantOK {
				res.AssertOK()
			} else {
				res.AssertStatus(500)
			}

			if got := logs.String(); strings.Contains(got, webhookSecret) || strings.Contains(got, responseSecret) {
				t.Errorf("debug logs leaked a secret Slack URL:\n%s", got)
			}

			var postSpans int
			for _, span := range exporter.GetSpans() {
				if span.Name == "POST" && span.SpanKind == trace.SpanKindClient {
					postSpans++
					var urlFull string
					for _, kv := range span.Attributes {
						if kv.Key == "url.full" {
							urlFull = kv.Value.AsString()
						}
					}
					if urlFull != "https://hooks.slack.com" {
						t.Errorf("POST span url.full = %q, want %q", urlFull, "https://hooks.slack.com")
					}
				}
				for _, kv := range span.Attributes {
					if strings.Contains(kv.Value.String(), webhookSecret) || strings.Contains(kv.Value.String(), responseSecret) {
						t.Errorf("span %q attribute %s leaked a secret Slack URL: %s", span.Name, kv.Key, kv.Value.String())
					}
				}
				for _, event := range span.Events {
					if strings.Contains(event.Name, webhookSecret) || strings.Contains(event.Name, responseSecret) {
						t.Errorf("span %q event %q leaked a secret Slack URL", span.Name, event.Name)
					}
					for _, kv := range event.Attributes {
						if strings.Contains(kv.Value.String(), webhookSecret) || strings.Contains(kv.Value.String(), responseSecret) {
							t.Errorf("span %q event %q attribute %s leaked a secret Slack URL: %s", span.Name, event.Name, kv.Key, kv.Value.String())
						}
					}
				}
			}
			if postSpans < 2 {
				t.Errorf("recorded %d POST client spans, want at least 2 (webhook and interaction reply)", postSpans)
			}
		})
	}
}
