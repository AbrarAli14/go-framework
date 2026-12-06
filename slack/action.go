package slack

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/queue"
)

// Action defines the behavior of an interactive [Button] or menu in a Slack
// message. Store the action's identifiers as struct fields and implement Handle
// to perform the work:
//
//	type Refund struct {
//		InvoiceID int64 `json:"invoice_id"`
//	}
//
//	func (a Refund) Handle(ctx context.Context, interaction *slack.Interaction) error {
//		// Check that interaction.UserID may refund, then refund the invoice...
//
//		return interaction.Update(ctx, slack.Message{Text: slack.Markdownf("Invoice #%d refunded", a.InvoiceID)})
//	}
//
// Register a value of each action type in laravel.Options.SlackActions, such as
// actions.Refund{}. Action fields are encoded as JSON inside the Slack message
// and sent back when someone clicks, so keep them to small identifiers (buttons
// allow 2,000 characters and menu options allow 150). Because anyone who can
// view the message can trigger the action, always authorize interaction.UserID
// inside Handle.
//
// Slack identifies the action by its Go package path and type name (such as
// "app/actions.Refund"), or by the string returned from an optional
// ActionName() string method. Renaming an action breaks buttons in messages
// that were already posted.
type Action interface {
	// Handle processes the user's interaction in a queued job. Returning an
	// error fails the job, while returning queue.Release schedules a retry.
	Handle(ctx context.Context, interaction *Interaction) error
}

// Interaction describes the Slack user and message that triggered an [Action]
// and provides methods to respond. Responses post to the temporary response URL
// supplied by Slack, which remains valid for 30 minutes and up to five replies.
type Interaction struct {
	// UserID is the Slack ID of the user who triggered the action, such as
	// "U0123ABC".
	UserID string `json:"user_id"`
	// TeamID is the Slack ID of the user's workspace, such as "T0123ABC".
	TeamID string `json:"team_id,omitzero"`
	// ChannelID is the Slack ID of the channel containing the interactive
	// message.
	ChannelID string `json:"channel_id"`
	// MessageTS is the timestamp identifier ("ts") of the message containing
	// the interactive element.
	MessageTS string `json:"message_ts"`
	// SelectedUser is the Slack user ID chosen from a [UsersSelect] menu.
	SelectedUser string `json:"selected_user,omitzero"`
	// SelectedConversation is the Slack channel or conversation ID chosen from
	// a [ConversationsSelect] menu.
	SelectedConversation string `json:"selected_conversation,omitzero"`

	responseURL string
}

// Reply posts an ephemeral message visible only to the user who triggered the
// interaction. It returns an error if message fails [Message.Validate], if the
// interaction has no response URL, or a [*RejectedError] if Slack rejects the
// reply (for example, after the 30-minute window expires).
func (i *Interaction) Reply(ctx context.Context, message Message) error {
	return i.respond(ctx, Replied, message, "ephemeral", false)
}

// Update replaces the original message that contains the interactive element.
// It returns an error if message fails [Message.Validate], if the interaction
// has no response URL, or if Slack rejects the update.
func (i *Interaction) Update(ctx context.Context, message Message) error {
	return i.respond(ctx, Updated, message, "", true)
}

// Delete removes the original message that contains the interactive element.
// It returns an error if the interaction has no response URL or if Slack
// rejects the deletion.
func (i *Interaction) Delete(ctx context.Context) error {
	if i.record(ctx, Deleted, Message{}) {
		return nil
	}

	return i.post(ctx, []byte(`{"delete_original":true}`))
}

func (i *Interaction) respond(ctx context.Context, kind Response, message Message, responseType string, replaceOriginal bool) error {
	if err := message.Validate(); err != nil {
		return err
	}
	if i.record(ctx, kind, message) {
		return nil
	}
	w, err := message.wire()
	if err != nil {
		return err
	}
	w.ResponseType = responseType
	w.ReplaceOriginal = &replaceOriginal
	body, err := json.Marshal(w)
	if err != nil {
		return err
	}

	return i.post(ctx, body)
}

// record gives the response to the application's recorder, such as a
// test's fake, and reports whether there was one. A test may then call an
// action's Handle with an Interaction of its own, which has no response
// URL.
func (i *Interaction) record(ctx context.Context, kind Response, message Message) bool {
	recorder, ok := from(ctx, "slack.Interaction").recorder.Get()
	if !ok {
		return false
	}
	recorder.Record(Post{Route: Route{Channel: i.ChannelID}, Message: message, Response: kind})

	return true
}

// post posts to the response URL, which is a secret, so no error holds the
// HTTP client's error, which names it.
func (i *Interaction) post(ctx context.Context, body []byte) error {
	if i.responseURL == "" {
		return errors.New("slack: the interaction has no response URL to reply to")
	}
	res, err := client(config.From(ctx).Slack).RedactURL().Body(body, "application/json; charset=utf-8").Post(ctx, i.responseURL)
	if err != nil {
		return errors.New("slack: couldn't send the reply to Slack: no response arrived")
	}
	if !res.Successful() {
		return &RejectedError{Status: res.Status, Err: fmt.Errorf("slack: Slack refused the reply with HTTP %d: %s", res.Status, res.Text())}
	}

	return nil
}

// QueuedAction carries a serialized Slack [Action] and its queue options to
// the queue worker.
type QueuedAction struct {
	// Action is the registered action name.
	Action string
	// Data holds the JSON-encoded action and [Interaction] passed back to
	// [Bot.Run].
	Data []byte
	// Options holds any queue options returned by the action's optional
	// JobOptions() queue.Options method.
	Options queue.Options
}

// QueueFunc pushes a queued Slack action onto the queue. Pass one in
// [Options.Queue].
type QueueFunc func(ctx context.Context, action QueuedAction) error

type stored struct {
	Action      jsontext.Value `json:"action"`
	Interaction Interaction    `json:"interaction"`
	ResponseURL string         `json:"response_url,omitzero"`
}

// Run decodes data and executes a queued Slack [Action] by name. Queue workers
// call Run when processing jobs enqueued by [Interactions]. If the action is
// no longer registered or its fields no longer decode, Run wraps the error
// with [queue.Fail] so the job does not retry.
func (b *Bot) Run(ctx context.Context, name string, data []byte) error {
	var s stored
	if err := json.Unmarshal(data, &s); err != nil {
		return queue.Fail(fmt.Errorf("slack: the queued action %s doesn't decode: %w", name, err))
	}
	action, err := b.decode(name, s.Action)
	if err != nil {
		return queue.Fail(err)
	}
	interaction := s.Interaction
	interaction.responseURL = s.ResponseURL

	return action.Handle(ctx, &interaction)
}

func (b *Bot) decode(name string, data []byte) (Action, error) {
	typ, ok := b.actions[name]
	if !ok {
		return nil, fmt.Errorf("slack: there's no action named %s: add a value of its type to laravel.Options.SlackActions", name)
	}
	elem := typ
	if typ.Kind() == reflect.Pointer {
		elem = typ.Elem()
	}
	ptr := reflect.New(elem)
	if err := json.Unmarshal(data, ptr.Interface()); err != nil {
		return nil, fmt.Errorf("slack: the action %s doesn't decode; did its fields change after the message was sent? %w", name, err)
	}
	if typ.Kind() == reflect.Pointer {
		return ptr.Interface().(Action), nil
	}

	return ptr.Elem().Interface().(Action), nil
}

// Interactions is an [http.Handler] that receives Slack interactive component
// callbacks. Mount it on an API route and configure that URL as your Slack
// app's Interactivity Request URL:
//
//	route.Handle("POST /slack/interactions", slack.Interactions{})
//
// Interactions verifies each request signature using SLACK_SIGNING_SECRET,
// rejecting invalid signatures and timestamps older than five minutes with 401.
// It enqueues the matching [Action] and responds immediately with 200 so Slack
// does not time out after three seconds. Clicks with no action (such as link
// buttons) and unregistered or undecodable actions return 200 and log a
// warning. Malformed payloads return 400, and a missing signing secret or
// queue failure returns 500.
type Interactions struct{}

// ServeHTTP verifies and dispatches a single Slack interaction callback.
func (Interactions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	bot := from(ctx, "slack.Interactions")
	secret := config.From(ctx).Slack.SigningSecret
	if secret == "" {
		bot.logger.ErrorContext(ctx, "Slack interactions need a signing secret: set SLACK_SIGNING_SECRET")
		http.Error(w, "Server Error", http.StatusInternalServerError)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "The request body could not be read.", http.StatusBadRequest)
		return
	}
	if !verify(ctx, secret, r.Header, body) {
		http.Error(w, "The request isn't signed by Slack.", http.StatusUnauthorized)
		return
	}

	queued, err := bot.interaction(ctx, body)
	if err != nil {
		http.Error(w, "The Slack interaction payload is malformed.", http.StatusBadRequest)
		return
	}
	if queued != nil {
		if err := bot.queue(ctx, *queued); err != nil {
			bot.logger.ErrorContext(ctx, "the Slack action can't be queued", "action", queued.Action, "error", err)
			http.Error(w, "Server Error", http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// verify checks Slack's v0 signature over the timestamp and the body.
func verify(ctx context.Context, secret string, header http.Header, body []byte) bool {
	timestamp := header.Get("X-Slack-Request-Timestamp")
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || scope.Now(ctx).Sub(time.Unix(seconds, 0)).Abs() > 5*time.Minute {
		return false
	}
	signature, ok := strings.CutPrefix(header.Get("X-Slack-Signature"), "v0=")
	sent, err := hex.DecodeString(signature)
	if !ok || err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)

	return hmac.Equal(sent, mac.Sum(nil))
}

// payload is the part of a block_actions payload that actions use.
type payload struct {
	Type string `json:"type"`
	User struct {
		ID     string `json:"id"`
		TeamID string `json:"team_id"`
	} `json:"user"`
	Team *struct {
		ID string `json:"id"`
	} `json:"team"`
	Container *struct {
		ChannelID string `json:"channel_id"`
		MessageTS string `json:"message_ts"`
	} `json:"container"`
	ResponseURL string `json:"response_url"`
	Actions     []struct {
		Type           string `json:"type"`
		ActionID       string `json:"action_id"`
		Value          string `json:"value"`
		SelectedOption *struct {
			Value string `json:"value"`
		} `json:"selected_option"`
		SelectedUser         string `json:"selected_user"`
		SelectedConversation string `json:"selected_conversation"`
	} `json:"actions"`
}

// interaction returns the action that the request's payload names, ready
// to queue, or nil when it names none. It fails for a malformed payload.
func (b *Bot) interaction(ctx context.Context, body []byte) (*QueuedAction, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	var p payload
	if err := json.Unmarshal([]byte(form.Get("payload")), &p); err != nil {
		return nil, err
	}
	if p.Type != "block_actions" || len(p.Actions) == 0 {
		return nil, nil
	}
	used := p.Actions[0]
	name, rest, ok := strings.Cut(used.ActionID, "#")
	if !ok {
		return nil, nil
	}
	if _, ok := b.actions[name]; !ok {
		b.logger.WarnContext(ctx, "a Slack interaction names an action that isn't registered", "action", name)
		return nil, nil
	}
	value := used.Value
	switch used.Type {
	case "users_select", "conversations_select":
		value = rest
	case "static_select", "overflow":
		value = ""
		if used.SelectedOption != nil {
			value = used.SelectedOption.Value
		}
	}
	if value == "" {
		return nil, nil
	}
	if p.Container == nil || p.Container.ChannelID == "" || p.Container.MessageTS == "" {
		return nil, errors.New("slack: the interaction doesn't name the message that holds the element")
	}
	action, err := b.decode(name, []byte(value))
	if err != nil {
		b.logger.WarnContext(ctx, "a Slack interaction's action couldn't be decoded", "action", name, "error", err)
		return nil, nil
	}
	var options queue.Options
	if with, ok := action.(interface{ JobOptions() queue.Options }); ok {
		options = with.JobOptions()
	}
	team := p.User.TeamID
	if p.Team != nil {
		team = cmp.Or(p.Team.ID, team)
	}
	data, err := json.Marshal(stored{
		Action: jsontext.Value(value),
		Interaction: Interaction{
			UserID:               p.User.ID,
			TeamID:               team,
			ChannelID:            p.Container.ChannelID,
			MessageTS:            p.Container.MessageTS,
			SelectedUser:         used.SelectedUser,
			SelectedConversation: used.SelectedConversation,
		},
		ResponseURL: p.ResponseURL,
	})
	if err != nil {
		return nil, err
	}

	return &QueuedAction{Action: name, Data: data, Options: options}, nil
}

// encoded is an action's name and JSON, as a button or menu carries it.
type encoded struct {
	name string
	json string
	err  error
}

// pickerID is the action ID of a users or conversations menu, which
// carries the action itself, since a picker has no value of its own.
func (e encoded) pickerID() string {
	return e.name + "#" + e.json
}

func encode(action Action) encoded {
	if action == nil {
		return encoded{err: errors.New("is nil")}
	}
	data, err := json.Marshal(action, json.Deterministic(true))

	return encoded{name: actionName(action), json: string(data), err: err}
}

// actionName is the name Slack sends back for the action: its ActionName,
// or its type's package path and name.
func actionName(action Action) string {
	if named, ok := action.(interface{ ActionName() string }); ok {
		return named.ActionName()
	}
	typ := reflect.TypeOf(action)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.PkgPath() == "" {
		return typ.String()
	}

	return typ.PkgPath() + "." + typ.Name()
}

// actionID names the action and differs between elements in one block,
// which Slack requires, as an FNV-1a hash of the element's kind and what
// it carries.
func actionID(name, kind, carried string) string {
	h := fnv.New32a()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(carried))

	return fmt.Sprintf("%s#%08x", name, h.Sum32())
}
