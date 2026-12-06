package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"slices"
	"strings"
	"time"
)

// Email is a rendered, validated email message ready for a [Transport] to
// deliver.
type Email struct {
	// ID is a UUIDv7 identifier that transports may pass as an idempotency
	// key.
	ID string
	// Mailable is the source mailable, or nil for emails decoded from JSON
	// (such as queued emails).
	Mailable Mailable
	// MailableName is the Go type name of the source mailable, such as
	// "mails.OrderShipped", preserved across JSON encoding for logging.
	MailableName string

	// From is the sender address.
	From Address
	// ReplyTo lists optional Reply-To addresses.
	ReplyTo []Address
	// To lists primary recipients.
	To []Address
	// CC lists carbon-copy recipients.
	CC []Address
	// BCC lists blind carbon-copy recipients.
	BCC []Address
	// Subject is the email subject line.
	Subject string
	// HTML is the rendered HTML body, or empty when the email is plain text
	// only.
	HTML string
	// Text is the plain-text body, or empty when none was rendered.
	Text string
	// Attachments holds regular file attachments and inline images (which have
	// a non-empty ContentID).
	Attachments []Attachment
	// Headers holds custom RFC 5322 headers such as List-Unsubscribe.
	Headers map[string]string
	// Tags holds key-value metadata passed to supporting providers such as
	// Resend and Amazon SES.
	Tags map[string]string
	// Options holds transport-specific options such as resend.Template. Read
	// them with [Email.Option].
	Options []TransportOption
}

// TransportOption is a provider-specific email option such as resend.Template.
// TransportOption returns a unique identifier (such as "resend.template") used
// to match the option after JSON round-tripping. Implementations must encode
// and decode as JSON.
type TransportOption interface {
	TransportOption() string
}

// Option returns the first transport option of type T on e and reports whether
// one was present. For emails decoded from JSON, Option unmarshals the matching
// payload into T and returns an error if decoding fails.
func (e *Email) Option[T TransportOption]() (T, bool, error) {
	var zero T
	for _, option := range e.Options {
		switch option := option.(type) {
		case T:
			return option, true, nil
		case encodedOption:
			if option.name != zero.TransportOption() {
				continue
			}
			var value T
			if err := json.Unmarshal(option.value, &value); err != nil {
				return zero, false, fmt.Errorf("mail: couldn't read the transport option %s: %w", option.name, err)
			}
			return value, true, nil
		}
	}

	return zero, false, nil
}

// encodedOption is an option of an email decoded from JSON, which
// [Option] decodes as the type a transport asks for.
type encodedOption struct {
	name  string
	value jsontext.Value
}

func (o encodedOption) TransportOption() string { return o.name }

type emailJSON struct {
	ID          string            `json:"id"`
	Mailable    string            `json:"mailable,omitzero"`
	From        Address           `json:"from"`
	ReplyTo     []Address         `json:"reply_to,omitzero"`
	To          []Address         `json:"to,omitzero"`
	CC          []Address         `json:"cc,omitzero"`
	BCC         []Address         `json:"bcc,omitzero"`
	Subject     string            `json:"subject,omitzero"`
	HTML        string            `json:"html,omitzero"`
	Text        string            `json:"text,omitzero"`
	Attachments []Attachment      `json:"attachments,omitzero"`
	Headers     map[string]string `json:"headers,omitzero"`
	Tags        map[string]string `json:"tags,omitzero"`
	Options     []optionJSON      `json:"options,omitzero"`
}

type optionJSON struct {
	Name  string         `json:"name"`
	Value jsontext.Value `json:"value"`
}

// MarshalJSON encodes e for queued storage, serializing attachment sources
// rather than raw file bytes. Mailable is omitted and only MailableName is
// kept. MarshalJSON returns an error if an attachment uses [AttachFS] or if a
// [TransportOption] fails to encode.
func (e *Email) MarshalJSON() ([]byte, error) {
	w := emailJSON{
		ID: e.ID, Mailable: e.MailableName, From: e.From, ReplyTo: e.ReplyTo, To: e.To, CC: e.CC, BCC: e.BCC,
		Subject: e.Subject, HTML: e.HTML, Text: e.Text, Attachments: e.Attachments,
		Headers: e.Headers, Tags: e.Tags,
	}
	for _, option := range e.Options {
		var value jsontext.Value
		if encoded, ok := option.(encodedOption); ok {
			value = encoded.value
		} else {
			data, err := json.Marshal(option)
			if err != nil {
				return nil, fmt.Errorf("mail: couldn't encode the transport option %s: %w", option.TransportOption(), err)
			}
			value = data
		}
		w.Options = append(w.Options, optionJSON{Name: option.TransportOption(), Value: value})
	}

	return json.Marshal(w)
}

// UnmarshalJSON decodes an email produced by [Email.MarshalJSON]. Pass the
// decoded email to [Mailer.SendEmail] so disk attachments are bound before
// delivery.
func (e *Email) UnmarshalJSON(data []byte) error {
	var w emailJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*e = Email{
		ID: w.ID, MailableName: w.Mailable, From: w.From, ReplyTo: w.ReplyTo, To: w.To, CC: w.CC, BCC: w.BCC,
		Subject: w.Subject, HTML: w.HTML, Text: w.Text, Attachments: w.Attachments,
		Headers: w.Headers, Tags: w.Tags,
	}
	for _, option := range w.Options {
		e.Options = append(e.Options, encodedOption{name: option.Name, value: option.Value})
	}

	return nil
}

// HasTo reports whether email appears in e.To, comparing case-insensitively
// and normalizing internationalized domain names.
func (e *Email) HasTo(email string) bool {
	return contains(e.To, email)
}

// HasCC reports whether email appears in e.CC, comparing case-insensitively
// and normalizing internationalized domain names.
func (e *Email) HasCC(email string) bool {
	return contains(e.CC, email)
}

// HasBCC reports whether email appears in e.BCC, comparing case-insensitively
// and normalizing internationalized domain names.
func (e *Email) HasBCC(email string) bool {
	return contains(e.BCC, email)
}

func contains(addresses []Address, email string) bool {
	email = Address{Email: email}.ascii().Email
	return slices.ContainsFunc(addresses, func(a Address) bool { return strings.EqualFold(a.Email, email) })
}

func (e *Email) recipients() int {
	return len(e.To) + len(e.CC) + len(e.BCC)
}

var errNoRecipients = errors.New("mail: the email has no recipients: add them with To, or in the message")

// MIME encodes e as an RFC 5322 message for raw transports such as Amazon
// SES. The generated headers omit Bcc so the transport supplies BCC
// recipients in its envelope.
//
// Inline images are wrapped in a multipart/related container alongside the
// HTML body, or attached normally when HTML is empty. MIME reads or downloads
// every attachment and returns an error if their combined size exceeds
// [AttachmentLimit]. The Message-ID header combines e.ID with the sender's
// domain.
func (e *Email) MIME(ctx context.Context) ([]byte, error) {
	contents := make([][]byte, len(e.Attachments))
	remaining := int64(AttachmentLimit)
	for i, attachment := range e.Attachments {
		data, err := attachment.readWithin(ctx, remaining)
		if err != nil {
			return nil, err
		}
		contents[i] = data
		remaining -= int64(len(data))
	}

	var out bytes.Buffer
	_, domain, _ := strings.Cut(e.From.Email, "@")
	header := func(name, value string) { fmt.Fprintf(&out, "%s: %s\r\n", name, value) }
	header("Message-ID", "<"+e.ID+"@"+domain+">")
	header("Date", time.Now().Format(time.RFC1123Z))
	header("From", e.From.String())
	if len(e.To) > 0 {
		header("To", addressList(e.To))
	}
	if len(e.CC) > 0 {
		header("Cc", addressList(e.CC))
	}
	if len(e.ReplyTo) > 0 {
		header("Reply-To", addressList(e.ReplyTo))
	}
	header("Subject", mime.QEncoding.Encode("utf-8", e.Subject))
	for _, name := range slices.Sorted(maps.Keys(e.Headers)) {
		header(name, mime.QEncoding.Encode("utf-8", e.Headers[name]))
	}
	header("MIME-Version", "1.0")

	var inline, attached []int
	for i, attachment := range e.Attachments {
		if attachment.contentID != "" && e.HTML != "" {
			inline = append(inline, i)
		} else {
			attached = append(attached, i)
		}
	}

	body := e.alternative()
	if len(inline) > 0 {
		parts := []part{body}
		for _, i := range inline {
			parts = append(parts, file(e.Attachments[i], contents[i], "inline"))
		}
		body = multipartOf("related", parts)
	}
	if len(attached) > 0 {
		parts := []part{body}
		for _, i := range attached {
			parts = append(parts, file(e.Attachments[i], contents[i], "attachment"))
		}
		body = multipartOf("mixed", parts)
	}
	for _, name := range slices.Sorted(maps.Keys(body.header)) {
		header(name, body.header.Get(name))
	}
	out.WriteString("\r\n")
	out.Write(body.body)

	return out.Bytes(), nil
}

type part struct {
	header textproto.MIMEHeader
	body   []byte
}

func (e *Email) alternative() part {
	switch {
	case e.HTML == "":
		return textPart("text/plain", e.Text)
	case e.Text == "":
		return textPart("text/html", e.HTML)
	}

	return multipartOf("alternative", []part{textPart("text/plain", e.Text), textPart("text/html", e.HTML)})
}

func textPart(contentType, text string) part {
	var body bytes.Buffer
	w := quotedprintable.NewWriter(&body)
	_, _ = w.Write([]byte(text))
	_ = w.Close()

	return part{
		header: textproto.MIMEHeader{
			"Content-Type":              {contentType + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		},
		body: body.Bytes(),
	}
}

func file(attachment Attachment, data []byte, disposition string) part {
	// check has parsed the content type, which may carry parameters of
	// its own, such as text/csv; charset=utf-8.
	mediaType, params, _ := mime.ParseMediaType(attachment.ContentType())
	params["name"] = attachment.Name()
	header := textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(mediaType, params)},
		"Content-Disposition":       {mime.FormatMediaType(disposition, map[string]string{"filename": attachment.Name()})},
		"Content-Transfer-Encoding": {"base64"},
	}
	if attachment.contentID != "" {
		header.Set("Content-ID", "<"+attachment.contentID+">")
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	var body bytes.Buffer
	body.Grow(len(encoded) + 2*(len(encoded)/76+1))
	for len(encoded) > 76 {
		body.WriteString(encoded[:76])
		body.WriteString("\r\n")
		encoded = encoded[76:]
	}
	body.WriteString(encoded)
	body.WriteString("\r\n")

	return part{header: header, body: body.Bytes()}
}

func multipartOf(subtype string, parts []part) part {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, p := range parts {
		pw, _ := w.CreatePart(p.header)
		_, _ = pw.Write(p.body)
	}
	_ = w.Close()

	return part{
		header: textproto.MIMEHeader{"Content-Type": {"multipart/" + subtype + "; boundary=" + w.Boundary()}},
		body:   body.Bytes(),
	}
}

func addressList(addresses []Address) string {
	formatted := make([]string, len(addresses))
	for i, address := range addresses {
		formatted[i] = address.String()
	}

	return strings.Join(formatted, ", ")
}
