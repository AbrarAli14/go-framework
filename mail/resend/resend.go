// Package resend provides a [mail.Transport] that delivers email through the
// Resend HTTP API, along with Resend-specific options for hosted [Template]
// rendering and [Topic] subscriptions.
//
// Pass [Template] or [Topic] in [mail.Message.Options] when sending through
// [Transport]:
//
//	mail.Message{
//		Subject: "Welcome to Acme",
//		Options: []mail.TransportOption{resend.Template{ID: "welcome", Variables: map[string]any{"CTA_LINK": link}}},
//	}
package resend

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.laravel.com/httpclient"
	"go.laravel.com/internal/refusal"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/mail"
)

// Template renders an email using a Resend-hosted template instead of a local
// View or Text body. Setting Template alongside View, HTML, or Text returns an
// error during send.
type Template struct {
	// ID is the template identifier in Resend.
	ID string `json:"id"`
	// Variables supplies placeholder values for the hosted template.
	Variables map[string]any `json:"variables,omitempty"`
}

// TransportOption returns "resend.template" so [Template] implements
// [mail.TransportOption].
func (Template) TransportOption() string { return "resend.template" }

// Topic associates an email with a Resend subscription topic so recipients can
// unsubscribe from specific categories such as product updates.
type Topic struct {
	// ID is the topic identifier in Resend.
	ID string `json:"id"`
}

// TransportOption returns "resend.topic" so [Topic] implements
// [mail.TransportOption].
func (Topic) TransportOption() string { return "resend.topic" }

// Transport implements [mail.Transport] using the Resend POST /emails API.
type Transport struct {
	// Key is the Resend API key (RESEND_API_KEY).
	Key string
	// Endpoint overrides the Resend API base URL. Empty defaults to
	// "https://api.resend.com".
	Endpoint string
}

// Send delivers email through Resend using email.ID as the Idempotency-Key
// header. It sends with the application's HTTP client from ctx, so the
// request appears in traces and httpclienttest fakes answer it. It returns an
// error if Key is empty, if attachments exceed [mail.AttachmentLimit], or if
// the HTTP request fails, and returns a [*mail.RejectedError] on non-2xx
// responses. Send panics if ctx does not carry an application scope.
func (t *Transport) Send(ctx context.Context, email *mail.Email) error {
	if t.Key == "" {
		return errors.New("resend: the mailer has no API key: set RESEND_API_KEY")
	}
	payload, err := body(ctx, email)
	if err != nil {
		return err
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	endpoint := strings.TrimRight(cmp.Or(t.Endpoint, "https://api.resend.com"), "/")
	res, err := httpclient.Token(t.Key).
		Header("Idempotency-Key", email.ID).
		Timeout(30*time.Second).
		Body(data, "application/json").
		Post(ctx, endpoint+"/emails")
	if err != nil {
		return fmt.Errorf("resend: couldn't send the email: %w", err)
	}
	if !res.Successful() {
		return &mail.RejectedError{Provider: "Resend", Status: res.Status, Err: fmt.Errorf("resend: Resend rejected the email with HTTP %d: %s", res.Status, refusal.Message(res))}
	}

	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(res.Body, &created) == nil {
		telemetry.SetProviderMessageID(ctx, "mail.provider.message_id", created.ID)
	}

	return nil
}

type tag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Content     string `json:"content,omitempty"`
	Path        string `json:"path,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
}

type payload struct {
	From        string            `json:"from"`
	To          []string          `json:"to"`
	CC          []string          `json:"cc,omitempty"`
	BCC         []string          `json:"bcc,omitempty"`
	ReplyTo     []string          `json:"reply_to,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	HTML        string            `json:"html,omitempty"`
	Text        string            `json:"text,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Tags        []tag             `json:"tags,omitempty"`
	Attachments []attachment      `json:"attachments,omitempty"`
	Template    *Template         `json:"template,omitempty"`
	TopicID     string            `json:"topic_id,omitempty"`
}

func body(ctx context.Context, email *mail.Email) (*payload, error) {
	p := &payload{
		From:    email.From.String(),
		To:      addresses(email.To),
		CC:      addresses(email.CC),
		BCC:     addresses(email.BCC),
		ReplyTo: addresses(email.ReplyTo),
		Subject: email.Subject,
		HTML:    email.HTML,
		Text:    email.Text,
		Headers: email.Headers,
	}
	for _, name := range slices.Sorted(maps.Keys(email.Tags)) {
		p.Tags = append(p.Tags, tag{Name: name, Value: email.Tags[name]})
	}

	remaining := int64(mail.AttachmentLimit)
	for _, file := range email.Attachments {
		entry := attachment{Filename: file.Name(), ContentType: file.ContentType(), ContentID: file.ContentID(), Path: file.URL()}
		if entry.Path == "" {
			data, err := file.Read(ctx)
			if err != nil {
				return nil, err
			}
			if remaining -= int64(len(data)); remaining < 0 {
				return nil, fmt.Errorf("resend: the attachment %s takes the email's attachments over %d MiB", file.Name(), mail.AttachmentLimit>>20)
			}
			entry.Content = base64.StdEncoding.EncodeToString(data)
		}
		p.Attachments = append(p.Attachments, entry)
	}

	template, ok, err := email.Option[Template]()
	if err != nil {
		return nil, err
	}
	if ok {
		if email.HTML != "" || email.Text != "" {
			return nil, errors.New("resend: a Resend template supplies the email's body, so the message can't set View or Text")
		}
		p.Template = &template
	}
	topic, _, err := email.Option[Topic]()
	if err != nil {
		return nil, err
	}
	p.TopicID = topic.ID

	return p, nil
}

func addresses(list []mail.Address) []string {
	formatted := make([]string, len(list))
	for i, address := range list {
		formatted[i] = address.String()
	}

	return formatted
}
