package slack_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/notification"
	"go.laravel.com/queue"
	"go.laravel.com/queuetest"
	"go.laravel.com/routing"
	"go.laravel.com/slack"
	"go.laravel.com/slacktest"
)

const secret = "shh-secret"

type refund struct {
	Invoice int `json:"invoice"`
}

func (a refund) Handle(ctx context.Context, interaction *slack.Interaction) error {
	return interaction.Update(ctx, slack.Message{Text: slack.Markdownf("Invoice #%d refunded by %s", a.Invoice, slack.Mention(interaction.UserID))})
}

type setPriority struct {
	Level int `json:"level"`
}

func (setPriority) ActionName() string { return "tests.priority" }

func (a setPriority) Handle(ctx context.Context, interaction *slack.Interaction) error {
	return interaction.Reply(ctx, slack.Message{Text: slack.Markdownf("Priority %d for %s in %s", a.Level, interaction.MessageTS, interaction.ChannelID)})
}

type assign struct {
	Incident int `json:"incident"`
}

func (a assign) Handle(ctx context.Context, interaction *slack.Interaction) error {
	return interaction.Reply(ctx, slack.Message{Text: slack.Markdownf("#%d assigned to %s", a.Incident, slack.Mention(interaction.SelectedUser))})
}

type escalate struct {
	Incident int `json:"incident"`
}

func (escalate) JobOptions() queue.Options {
	return queue.Options{Queue: "pager", Tries: 5, Backoff: []time.Duration{time.Minute}}
}

func (a escalate) Handle(ctx context.Context, interaction *slack.Interaction) error {
	return nil
}

func interactive(t *testing.T, with ...laraveltest.Option) *laraveltest.Client {
	cfg := laraveltest.Config()
	cfg.Slack.BotToken = "xoxb-app"
	cfg.Slack.SigningSecret = secret

	return laraveltest.New(t, laravel.Options{
		Config:       cfg,
		SlackActions: []slack.Action{refund{}, setPriority{}, assign{}, escalate{}},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Handle("POST /slack/interactions", slack.Interactions{})
		}},
	}, with...)
}

// signed returns an interaction request with payload, signed with key age
// ago.
func signed(payload any, age time.Duration, key string) *http.Request {
	data, _ := json.Marshal(payload)
	body := url.Values{"payload": {string(data)}}.Encode()
	timestamp := strconv.FormatInt(time.Now().Add(-age).Unix(), 10)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte("v0:" + timestamp + ":" + body))

	req := httptest.NewRequest(http.MethodPost, "/api/slack/interactions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Request-Timestamp", timestamp)
	req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))

	return req
}

// clicked is a block_actions payload for one element of a message, as
// Slack sends it.
func clicked(element map[string]any, used map[string]any) map[string]any {
	id, ok := element["action_id"]
	if !ok {
		id = "WaXA"
	}
	action := map[string]any{"type": element["type"], "action_id": id, "block_id": "b1"}
	for key, value := range used {
		action[key] = value
	}

	return map[string]any{
		"type":         "block_actions",
		"user":         map[string]any{"id": "U777", "team_id": "T1"},
		"team":         map[string]any{"id": "T1"},
		"container":    map[string]any{"type": "message", "channel_id": "C0123", "message_ts": "1.2"},
		"response_url": "https://hooks.slack.com/actions/T1/1/xyz",
		"actions":      []any{action},
	}
}

func TestButtonsAndMenusRunTheirActionsWithTheInteraction(t *testing.T) {
	client := interactive(t)
	api := httpclienttest.New(client).Respond("slack.com/api/*", slackAccepts).Respond("hooks.slack.com/actions/*", slackAccepts)
	message := slack.Message{Text: "Taylor paid invoice #42", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{
		slack.Button{Label: "View", URL: "https://forge.test/invoices/42", Style: slack.Primary},
		slack.Button{Label: "Refund", Action: refund{Invoice: 42}, Style: slack.Danger, Confirm: &slack.Confirm{Text: "Refund $1,200?"}},
		slack.Select{Placeholder: "Priority", Options: []slack.Option{{Label: "Low", Action: setPriority{1}}, {Label: "High", Action: setPriority{2}}}},
		slack.UsersSelect{Placeholder: "Assign", Action: assign{Incident: 42}},
	}}}}
	if err := notification.Send(client.Context(), deployed{message}, team{slack.Route{Channel: "C0123"}}); err != nil {
		t.Fatal(err)
	}
	type postedPayload struct {
		Blocks []struct {
			Elements []map[string]any `json:"elements"`
		} `json:"blocks"`
	}
	posted, err := api.Sent()[0].JSON[postedPayload]()
	if err != nil {
		t.Fatal(err)
	}
	elements := posted.Blocks[0].Elements
	if got := elements[3]["action_id"]; got != `go.laravel.com/slack_test.assign#{"incident":42}` {
		t.Errorf("the users menu's action ID is %v, want the action's name and fields", got)
	}
	options := elements[2]["options"].([]any)

	for _, used := range []struct {
		element map[string]any
		used    map[string]any
	}{
		{elements[0], nil},
		{elements[1], map[string]any{"value": elements[1]["value"]}},
		{elements[2], map[string]any{"selected_option": map[string]any{"value": options[1].(map[string]any)["value"]}}},
		{elements[3], map[string]any{"selected_user": "U999"}},
	} {
		client.Do(signed(clicked(used.element, used.used), 10*time.Second, secret)).AssertOK()
	}
	outside := clicked(elements[1], map[string]any{"value": elements[1]["value"]})
	delete(outside, "container")
	client.Do(signed(outside, 10*time.Second, secret)).AssertStatus(http.StatusBadRequest)

	var replies []map[string]any
	for _, req := range api.Sent()[1:] {
		if req.URL != "https://hooks.slack.com/actions/T1/1/xyz" {
			t.Errorf("a reply went to %s, want the response URL", req.URL)
		}
		reply, err := req.JSON[map[string]any]()
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply)
	}
	want := []map[string]any{
		{"text": "Invoice #42 refunded by <@U777>", "replace_original": true},
		{"text": "Priority 2 for 1.2 in C0123", "response_type": "ephemeral", "replace_original": false},
		{"text": "#42 assigned to <@U999>", "response_type": "ephemeral", "replace_original": false},
	}
	if diff := cmp.Diff(want, replies); diff != "" {
		t.Errorf("replies mismatch (-want +got):\n%s", diff)
	}
}

func TestTheFakeRecordsAnActionsResponsesInPlaceOfPostingThem(t *testing.T) {
	client := interactive(t)
	api := httpclienttest.New(client)
	posts := slacktest.New(client)
	interaction := &slack.Interaction{UserID: "U777", ChannelID: "C0123", MessageTS: "1.2"}

	if err := (refund{Invoice: 42}).Handle(client.Context(), interaction); err != nil {
		t.Fatal(err)
	}
	if err := (setPriority{Level: 2}).Handle(client.Context(), interaction); err != nil {
		t.Fatal(err)
	}
	if err := interaction.Delete(client.Context()); err != nil {
		t.Fatal(err)
	}
	if err := interaction.Reply(client.Context(), slack.Message{}); err == nil {
		t.Error("the fake recorded a reply without text, want it to fail as a real reply would")
	}

	var got []string
	for _, post := range posts.Sent() {
		got = append(got, fmt.Sprintf("%s %s %s", post.Response, post.Route.Channel, post.Message.Text))
	}
	want := []string{
		"update C0123 Invoice #42 refunded by <@U777>",
		"reply C0123 Priority 2 for 1.2 in C0123",
		"delete C0123 ",
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("recorded responses mismatch (-want +got):\n%s", diff)
	}
	posts.AssertSent(func(post slack.Post) bool { return post.Response == slack.Updated })
	api.AssertNothingSent()
}

// refunds is a package whose messages have a Refund button.
type refunds struct{}

func (refunds) Register(app *laravel.Registrar) error {
	app.SlackActions(refund{})

	return nil
}

func TestAPackagesActionsRunWhenClicked(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Slack.SigningSecret = secret
	client := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Packages: []laravel.Package{refunds{}},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Handle("POST /slack/interactions", slack.Interactions{})
		}},
	})
	api := httpclienttest.New(client).Respond("hooks.slack.com/actions/*", slackAccepts)
	button := map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}

	client.Do(signed(clicked(button, map[string]any{"value": `{"invoice":7}`}), 0, secret)).AssertOK()

	api.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Data()["text"] == "Invoice #7 refunded by <@U777>"
	})
}

func TestInteractionsSlackDidntSignJustNowAreRefused(t *testing.T) {
	client := interactive(t)
	api := httpclienttest.New(client).PreventStrayRequests()
	payload := clicked(map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}, map[string]any{"value": `{"invoice":1}`})

	forged := signed(payload, 0, secret)
	forged.Header.Set("X-Slack-Signature", "v0=00")
	tampered := signed(payload, 0, secret)
	tampered.Body = http.NoBody
	unsigned := signed(payload, 0, secret)
	unsigned.Header.Del("X-Slack-Signature")
	for _, req := range []*http.Request{forged, tampered, unsigned, signed(payload, 6*time.Minute, secret), signed(payload, 0, "other")} {
		client.Do(req).AssertStatus(http.StatusUnauthorized)
	}
	api.AssertNothingSent()
}

func TestAnEmptySigningSecretLetsNoRequestThrough(t *testing.T) {
	cfg := laraveltest.Config()
	client := laraveltest.New(t, laravel.Options{Config: cfg, SlackActions: []slack.Action{refund{}}, Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Handle("POST /slack/interactions", slack.Interactions{})
	}}})
	payload := clicked(map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}, map[string]any{"value": `{"invoice":1}`})

	client.Do(signed(payload, 0, "")).AssertStatus(http.StatusInternalServerError)
}

func TestUnknownOrUndecodableActionsAreAnsweredAndSkipped(t *testing.T) {
	client := interactive(t)
	api := httpclienttest.New(client).PreventStrayRequests()

	for _, payload := range []map[string]any{
		clicked(map[string]any{"type": "button", "action_id": "app/actions.Gone#0"}, map[string]any{"value": `{}`}),
		clicked(map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}, map[string]any{"value": `{"invoice":"forty-two"}`}),
	} {
		client.Do(signed(payload, 0, secret)).AssertOK()
	}
	api.AssertNothingSent()
}

func TestActionsOverSlacksLimitsAreToldToCarryIDs(t *testing.T) {
	message := slack.Message{Text: "Notes", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{
		slack.Button{Label: strings.Repeat("x", 76), Action: refund{}},
		slack.Button{Label: "Save", Action: note{Text: strings.Repeat("x", 2000)}},
		slack.Select{Placeholder: "Mixed", Options: []slack.Option{{Label: "A", Action: refund{}}, {Label: "B", Action: assign{}}}},
		slack.Overflow{},
	}}}}

	err := message.Validate()

	for _, want := range []string{
		"a button's label has 76 characters; Slack allows 75; ",
		"a button's action has 2,011 characters; Slack allows 2,000, so keep an action's fields to IDs",
		"a menu's options run one type of action",
		"has 0 an overflow menu's options; Slack allows 1 to 5",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate returned %v, want an error that says %s", err, want)
		}
	}
}

type note struct {
	Text string `json:"text"`
}

func (note) Handle(context.Context, *slack.Interaction) error { return nil }

func TestPickersOmitEmptyPlaceholder(t *testing.T) {
	data, err := json.Marshal(slack.Message{Text: "Assign", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{
		slack.UsersSelect{Action: assign{Incident: 7}},
		slack.ConversationsSelect{Action: escalate{Incident: 7}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	var posted struct {
		Blocks []struct {
			Elements []map[string]any `json:"elements"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(data, &posted); err != nil {
		t.Fatal(err)
	}
	for _, element := range posted.Blocks[0].Elements {
		if _, ok := element["placeholder"]; ok {
			t.Errorf("%s included placeholder %v, want it omitted when empty", element["type"], element["placeholder"])
		}
	}
}

func TestElementsInOneBlockGetDifferentActionIDs(t *testing.T) {
	data, err := json.Marshal(slack.Message{Text: "Refund", Blocks: []slack.Block{slack.Actions{Elements: []slack.Element{
		slack.Button{Label: "Refund", Action: refund{1}},
		slack.Button{Label: "Refund twice", Action: refund{2}},
		slack.Overflow{Options: []slack.Option{{Label: "Refund", Action: refund{1}}}},
		slack.Select{Placeholder: "Refund", Options: []slack.Option{{Label: "Refund", Action: refund{1}}}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	var posted struct {
		Blocks []struct {
			Elements []struct {
				ActionID string `json:"action_id"`
			} `json:"elements"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(data, &posted); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, element := range posted.Blocks[0].Elements {
		seen[element.ActionID] = true
	}
	if len(seen) != 4 {
		t.Errorf("the elements' action IDs are %+v, want four different IDs", posted.Blocks[0].Elements)
	}
}

func TestTwoActionTypesWithOneNameStopTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{Config: laraveltest.Config(), SlackActions: []slack.Action{setPriority{}, renamed{}}})

	if err == nil || !strings.Contains(err.Error(), "are both named tests.priority") {
		t.Errorf("New returned %v, want an error that names the shared name", err)
	}
}

type renamed struct{}

func (renamed) ActionName() string { return "tests.priority" }

func (renamed) Handle(context.Context, *slack.Interaction) error { return nil }

func TestAQueuedActionKeepsItsResponseURLEncryptedAndAWorkerRunsIt(t *testing.T) {
	client := interactive(t)
	api := httpclienttest.New(client).Respond("hooks.slack.com/actions/*", slackAccepts)
	jobs := queuetest.New(client)
	button := map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}

	client.Do(signed(clicked(button, map[string]any{"value": `{"invoice":42}`}), 0, secret)).AssertOK()

	pushed := jobs.Pushed[any]()
	if len(pushed) != 1 {
		t.Fatalf("pushed %d jobs, want 1", len(pushed))
	}
	stored, err := json.Marshal(pushed[0].Job)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "hooks.slack.com") || !strings.Contains(string(stored), "slack_test.refund") {
		t.Errorf("the job stores %s, want the action's name without the response URL", stored)
	}
	api.AssertNothingSent()

	queuetest.Attempt(t, client.Context(), pushed[0].Job).AssertSucceeded()
	api.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Data()["text"] == "Invoice #42 refunded by <@U777>"
	})
}

func TestAQueuedActionStopsRetryingOnceSlackRefusesTheReplyForGood(t *testing.T) {
	for _, c := range []struct {
		status    int
		retryable bool
	}{
		{http.StatusNotFound, false},
		{http.StatusServiceUnavailable, true},
	} {
		client := interactive(t)
		httpclienttest.New(client).Respond("hooks.slack.com/actions/*", httpclienttest.Status(c.status))
		jobs := queuetest.New(client)
		button := map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.refund#0"}
		client.Do(signed(clicked(button, map[string]any{"value": `{"invoice":42}`}), 0, secret)).AssertOK()

		attempt := queuetest.Attempt(t, client.Context(), jobs.Pushed[any]()[0].Job).AssertFailed()

		if attempt.Retryable != c.retryable {
			t.Errorf("HTTP %d: the attempt is Retryable %v, want %v", c.status, attempt.Retryable, c.retryable)
		}
		if _, ok := errors.AsType[*slack.RejectedError](attempt.Err); !ok {
			t.Errorf("HTTP %d: the attempt ended with %v, want a *slack.RejectedError", c.status, attempt.Err)
		}
	}
}

func TestAQueuedActionRunsWithItsOwnJobOptions(t *testing.T) {
	client := interactive(t)
	jobs := queuetest.New(client)
	button := map[string]any{"type": "button", "action_id": "go.laravel.com/slack_test.escalate#0"}

	client.Do(signed(clicked(button, map[string]any{"value": `{"incident":7}`}), 0, secret)).AssertOK()

	pushed := jobs.Pushed[any]()
	if len(pushed) != 1 {
		t.Fatalf("pushed %d jobs, want 1", len(pushed))
	}
	if pushed[0].Queue != "pager" {
		t.Errorf("the action joined the %q queue, want pager", pushed[0].Queue)
	}
	options, ok := pushed[0].Job.(interface{ JobOptions() queue.Options })
	if !ok {
		t.Fatalf("the job %T has no JobOptions", pushed[0].Job)
	}
	want := queue.Options{Queue: "pager", Tries: 5, Backoff: []time.Duration{time.Minute}}
	if diff := cmp.Diff(want, options.JobOptions()); diff != "" {
		t.Errorf("the job's options differ from the action's (-want +got):\n%s", diff)
	}
}
