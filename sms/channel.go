package sms

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"uuid"

	"go.laravel.com/notification"
)

// Notifiable receives SMS notifications at a phone number in E.164 form.
// Returning an empty string skips the SMS channel for that recipient.
type Notifiable interface {
	SMSNumber() string
}

// Text represents an SMS message sent by a notification through [Channel] to
// the recipient's [Notifiable.SMSNumber]:
//
//	return notification.Messages{
//		Channels: []any{sms.Text{Body: fmt.Sprintf("Invoice #%d is paid.", n.Invoice.ID)}},
//	}, nil
type Text struct {
	// Body is the text content of the message.
	Body string `json:"body"`
	// From overrides the sender number, short code, or alphanumeric sender ID
	// configured on the sender or SMS_FROM.
	From string `json:"from,omitzero"`
	// Sender selects a configured sender by name, such as "alerts", overriding
	// SMS_SENDER as [Use] does. Sending panics if no sender has that name.
	Sender string `json:"sender,omitzero"`
	// ID is the provider idempotency key. When empty, each send generates a
	// new key. Queued notifications preserve their ID across retries so the
	// recipient does not receive duplicate messages.
	ID string `json:"id,omitzero"`
}

// Validate checks that Body is non-empty and From contains no control
// characters. Notifications call Validate while building messages so invalid
// text fails before anything is sent.
func (t Text) Validate() error {
	if t.Body == "" {
		return errors.New("sms: the message has no text")
	}
	if strings.ContainsFunc(t.From, unicode.IsControl) {
		return fmt.Errorf("sms: the sender %q must be a number or a sender ID", t.From)
	}

	return nil
}

// MarshalJSON encodes the text message for a queued notification, assigning a
// generated ID when empty so retries share the same idempotency key.
func (t Text) MarshalJSON() ([]byte, error) {
	type plain Text
	if t.ID == "" {
		t.ID = uuid.NewV7().String()
	}

	return json.Marshal(plain(t))
}

// Channel delivers notification [Text] messages through the application's
// default sender or the sender named by [Text.Sender]. Laravel registers
// Channel automatically, so notifications can include a [Text] value in their
// Channels slice.
var Channel = notification.NewChannel("sms", Notifiable.SMSNumber, func(ctx context.Context, number string, text Text) error {
	return To(number).Use(text.Sender).From(text.From).bind(ctx, "sms.Channel").send(ctx, text.ID, text.Body)
})
