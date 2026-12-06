// Package mail renders and sends transactional email through configured
// transports such as Resend, Amazon SES, failover, or the local
// [LogTransport].
//
// Define each email type by implementing [Mailable] with a Build method that
// returns a [Message] backed by a template in resources/views:
//
//	type OrderShipped struct {
//		Order models.Order
//	}
//
//	func (m OrderShipped) Build() mail.Message {
//		return mail.Message{
//			Subject: "Your order has shipped",
//			View:    "mails.order-shipped",
//			Data:    m.Order,
//		}
//	}
//
// Start with [To] or [Use], then call [Mailer.Send] to deliver immediately or
// [Mailer.Queue] to send from a queue worker:
//
//	err := mail.To(customer).Send(r, OrderShipped{Order: order})
//	err := mail.To(customer).Queue(r, OrderShipped{Order: order})
//
// Laravel renders the HTML view, generates a plain-text alternative when one
// is not provided, validates addresses and headers, and passes the resulting
// [Email] to the selected [Transport].
package mail

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"uuid"

	"go.laravel.com/config"
	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/viewrequest"
)

// Mailable defines a reusable email type whose Build method returns a
// [Message]. [Message] itself implements Mailable for one-off emails.
type Mailable interface {
	Build() Message
}

// Transport delivers a rendered [*Email] to an email provider or local sink.
// Send returns any provider error directly to the caller.
type Transport interface {
	Send(ctx context.Context, email *Email) error
}

// Options configures the [Mailer] returned by [New].
type Options struct {
	// Config supplies the application's mail settings, including the default
	// mailer name, default sender address, and failover order.
	Config *config.Config
	// Transports maps mailer names (such as "resend", "ses", and "log") to
	// their [Transport] implementations.
	Transports map[string]Transport
	// Views renders HTML and text email templates. Nil causes messages with a
	// View or TextView to return an error during render.
	Views Views
	// ViewContext prepares the context passed to email templates so generated
	// URLs use APP_URL even when rendering during an HTTP request. Nil passes
	// ctx unchanged.
	ViewContext func(ctx context.Context) context.Context
	// Disks opens named storage disks for attachments created with
	// [AttachDisk]. Nil causes disk attachments to fail.
	Disks func(name string) (fs.FS, error)
	// Queue enqueues rendered emails from [Mailer.Queue]. Nil causes Queue to
	// return an error.
	Queue QueueFunc
	// Logger receives debug logs for sent emails and warnings when the
	// failover transport falls back to another mailer. Nil uses
	// [slog.Default].
	Logger *slog.Logger
}

// Views renders email templates by view name, such as "mails.order-shipped"
// for resources/views/mails/order-shipped.html.
type Views interface {
	// Render writes the rendered HTML template named name with data to w.
	Render(ctx context.Context, w io.Writer, name string, data any, fragments ...string) error
	// RenderText writes the rendered plain-text template named name with data
	// to w.
	RenderText(ctx context.Context, w io.Writer, name string, data any) error
}

// Mailer renders, validates, and delivers email through a configured
// [Transport]. Start one with [To] or [Use], or construct one directly with
// [New].
//
// Builder methods such as [Mailer.To], [Mailer.CC], [Mailer.BCC],
// [Mailer.Use], [Mailer.OnConnection], [Mailer.OnQueue], and [Mailer.Delay]
// return a modified copy without mutating the receiver, so a mailer can be
// shared safely across goroutines.
type Mailer struct {
	// app is nil in a mailer that [To] or [Use] started, until a ctx gives
	// it the application's.
	app *app
	// name is the mailer to send through, or "" for the default.
	name string

	to, cc, bcc []Address
	placement   placement
}

// app is what every mailer of an application shares.
type app struct {
	transports map[string]Transport
	fake       fake.Slot[Transport]
	from       Address
	config     *config.Config
	views      Views
	viewCtx    func(ctx context.Context) context.Context
	disks      func(name string) (fs.FS, error)
	queue      QueueFunc
	logger     *slog.Logger
}

// Fake installs transport to receive all subsequent emails after rendering and
// validation instead of using the configured transports. If transport
// implements [QueueRecorder], queued emails are recorded instead of enqueued.
// Fake returns false without making changes if a fake is already installed.
func (m *Mailer) Fake(transport Transport) bool {
	return m.app.fake.Set(transport)
}

// New constructs a [Mailer] configured with options. It returns an error if
// options.Config.Mail.Mailer does not match a registered transport or if the
// failover configuration references an unknown mailer.
func New(options Options) (*Mailer, error) {
	cfg := options.Config
	if cfg == nil {
		cfg = config.Default()
	}
	logger := cmp.Or(options.Logger, slog.Default())
	transports := maps.Clone(options.Transports)
	if transports == nil {
		transports = map[string]Transport{}
	}

	var errs []error
	order := cfg.Mail.Failover
	if _, ok := transports["failover"]; !ok && len(order) == 0 && hasAll(transports, defaultFailover) {
		order = defaultFailover
	}
	if len(order) > 0 {
		failover := failover{logger: logger}
		for _, name := range order {
			transport, ok := transports[name]
			if !ok || name == "failover" {
				errs = append(errs, fmt.Errorf("mail: the failover mailer names %q, which isn't a mailer: use one of %s", name, names(transports)))
				continue
			}
			failover.mailers = append(failover.mailers, named{name, transport})
		}
		transports["failover"] = failover
	}
	if _, ok := transports[cfg.Mail.Mailer]; !ok {
		errs = append(errs, fmt.Errorf("laravel: MAIL_MAILER is set to %q, which isn't a mailer: use one of %s", cfg.Mail.Mailer, names(transports)))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &Mailer{
		app: &app{
			transports: transports,
			from:       Address{Name: cfg.Mail.FromName, Email: cfg.Mail.FromAddress},
			config:     cfg,
			views:      options.Views,
			viewCtx:    options.ViewContext,
			disks:      options.Disks,
			queue:      options.Queue,
			logger:     logger,
		},
		name: cfg.Mail.Mailer,
	}, nil
}

// defaultFailover is the order the failover mailer tries when
// config.Mail.Failover is empty: Resend, then Amazon SES.
var defaultFailover = []string{"resend", "ses"}

func hasAll(transports map[string]Transport, names []string) bool {
	for _, name := range names {
		if _, ok := transports[name]; !ok {
			return false
		}
	}

	return true
}

func names(transports map[string]Transport) string {
	return strings.Join(slices.Sorted(maps.Keys(transports)), ", ")
}

// To returns an unbound [Mailer] addressed to recipients using the
// application's default mailer:
//
//	err := mail.To(customer).Send(ctx, mails.OrderShipped{Order: order})
func To(recipients ...Recipient) *Mailer {
	return new(Mailer).To(recipients...)
}

// Use returns an unbound [Mailer] that delivers through the configured mailer
// named name instead of the default mailer:
//
//	err := mail.Use("ses").To(customer).Send(ctx, mails.OrderShipped{Order: order})
func Use(name string) *Mailer {
	return new(Mailer).Use(name)
}

// Send renders and delivers a [Mailable] that defines its own recipients in
// To, CC, or BCC using the application's default mailer:
//
//	err := mail.Send(ctx, mails.InvoicePaid{User: user, Number: 42})
//
// Send panics if ctx does not carry an application scope.
func Send(ctx context.Context, mailable Mailable) error {
	return new(Mailer).bind(ctx, "mail.Send").Send(ctx, mailable)
}

// Queue renders and enqueues a [Mailable] that defines its own recipients
// using the application's default mailer, as [Mailer.Queue] does. Queue panics
// if ctx does not carry an application scope.
func Queue(ctx context.Context, mailable Mailable) error {
	return new(Mailer).bind(ctx, "mail.Queue").Queue(ctx, mailable)
}

// Render builds and renders mailable into an [*Email] without sending it, as
// [Mailer.Render] does, useful for browser previews and tests. Render panics
// if ctx does not carry an application scope.
func Render(ctx context.Context, mailable Mailable) (*Email, error) {
	return new(Mailer).bind(ctx, "mail.Render").Render(ctx, mailable)
}

// Use returns a copy of m that sends through the configured mailer named name
// instead of the default mailer. It panics if m is bound (or once it binds to
// ctx) and no mailer with that name exists.
func (m *Mailer) Use(name string) *Mailer {
	c := m.clone()
	c.name = name
	if c.app != nil {
		c.checkName()
	}

	return c
}

// bind returns m with the mailers of the application that ctx carries,
// when m has none yet. function names the exported function that needed
// them, for the panic when ctx carries no application.
func (m *Mailer) bind(ctx context.Context, function string) *Mailer {
	if m.app != nil {
		return m
	}
	application := scope.Get[interface{ Mailer() *Mailer }](ctx, function).Mailer()
	c := m.clone()
	c.app = application.app
	if c.name == "" {
		c.name = application.name
	}
	c.checkName()

	return c
}

func (m *Mailer) checkName() {
	if _, ok := m.app.transports[m.name]; !ok {
		panic(fmt.Sprintf("mail: there's no mailer named %q: use one of %s", m.name, names(m.app.transports)))
	}
}

// To returns a copy of m with recipients appended to its To list.
func (m *Mailer) To(recipients ...Recipient) *Mailer {
	c := m.clone()
	c.to = appendAddresses(c.to, recipients)

	return c
}

// CC returns a copy of m with recipients appended to its CC list.
func (m *Mailer) CC(recipients ...Recipient) *Mailer {
	c := m.clone()
	c.cc = appendAddresses(c.cc, recipients)

	return c
}

// BCC returns a copy of m with recipients appended to its BCC list.
func (m *Mailer) BCC(recipients ...Recipient) *Mailer {
	c := m.clone()
	c.bcc = appendAddresses(c.bcc, recipients)

	return c
}

func (m *Mailer) clone() *Mailer {
	c := *m
	c.to, c.cc, c.bcc = slices.Clip(c.to), slices.Clip(c.cc), slices.Clip(c.bcc)

	return &c
}

func appendAddresses(addresses []Address, recipients []Recipient) []Address {
	for _, recipient := range recipients {
		addresses = append(addresses, recipient.MailAddress())
	}

	return addresses
}

// Send renders mailable and delivers it synchronously through m's transport,
// returning once the provider accepts it. Template failures, invalid
// addresses, and missing recipients return an error before contacting the
// transport.
//
// To avoid blocking HTTP requests on provider latency, use [Mailer.Queue]
// instead. Send panics if m is unbound and ctx does not carry an application
// scope.
func (m *Mailer) Send(ctx context.Context, mailable Mailable) error {
	m = m.bind(ctx, "mail.Mailer.Send")
	email, err := m.Render(ctx, mailable)
	if err != nil {
		return err
	}

	return m.SendEmail(ctx, email)
}

// Render builds, validates, and renders mailable into an [*Email] without
// sending it, combining recipients from both m and the mailable's [Message].
// Use Render to preview templates in a browser or inspect emails in tests.
//
// Render panics if m is unbound and ctx does not carry an application scope.
func (m *Mailer) Render(ctx context.Context, mailable Mailable) (email *Email, err error) {
	m = m.bind(ctx, "mail.Mailer.Render")
	id, name := uuid.NewV7().String(), fmt.Sprintf("%T", mailable)
	ctx, span := startRender(ctx, id, name)
	defer func() { endSpan(span, err) }()

	message := mailable.Build()
	email = &Email{
		ID:           id,
		Mailable:     mailable,
		MailableName: name,
		From:         message.From,
		ReplyTo:      slices.Clone(message.ReplyTo),
		To:           slices.Concat(message.To, m.to),
		CC:           slices.Concat(message.CC, m.cc),
		BCC:          slices.Concat(message.BCC, m.bcc),
		Subject:      message.Subject,
		Text:         message.Text,
		Attachments:  slices.Clone(message.Attachments),
		Headers:      message.Headers,
		Tags:         message.Tags,
		Options:      message.Options,
	}
	if email.From == (Address{}) {
		email.From = m.app.from
	}
	for _, cid := range slices.Sorted(maps.Keys(message.Inline)) {
		image := message.Inline[cid]
		image.contentID = cid
		email.Attachments = append(email.Attachments, image)
	}
	if err := m.open(email); err != nil {
		return nil, err
	}
	if err := email.check(); err != nil {
		return nil, err
	}
	email.From = email.From.ascii()
	for _, list := range [][]Address{email.ReplyTo, email.To, email.CC, email.BCC} {
		for i := range list {
			list[i] = list[i].ascii()
		}
	}

	if err := m.bodies(ctx, message, email); err != nil {
		return nil, err
	}

	return email, nil
}

// bodies renders the email's HTML body from the message's view, and its
// text body from the message's text view, or else from the HTML view's
// text render or the HTML, unless the message sets the text itself.
func (m *Mailer) bodies(ctx context.Context, message Message, email *Email) (err error) {
	email.HTML = message.HTML
	if message.View != "" {
		if email.HTML, err = m.render(ctx, message, false); err != nil {
			return err
		}
	}
	switch {
	case email.Text != "":
	case message.TextView != "":
		text, err := m.render(ctx, message, true)
		email.Text = strings.TrimSpace(text)
		return err
	case message.View != "":
		marked, err := m.render(ctx, message, true)
		email.Text = textFromHTML(marked)
		return err
	case email.HTML != "":
		email.Text = textFromHTML(email.HTML)
	}

	return nil
}

// render renders the message's views: its HTML view, or for the text body,
// its text view, or else its HTML view's markup for the text version.
func (m *Mailer) render(ctx context.Context, message Message, text bool) (string, error) {
	if m.app.views == nil {
		return "", errors.New("mail: the mailer has no views, so it can't render the email's view: set mail.Options.Views")
	}
	if m.app.viewCtx != nil {
		ctx = m.app.viewCtx(ctx)
	}
	// A mail view renders for no request, even when the caller has one.
	ctx = viewrequest.With(ctx, nil)

	var body bytes.Buffer
	var err error
	switch {
	case text && message.TextView != "":
		err = m.app.views.RenderText(ctx, &body, message.TextView, message.Data)
	case text:
		err = m.app.views.Render(context.WithValue(ctx, textKey{}, true), &body, message.View, message.Data)
	default:
		err = m.app.views.Render(ctx, &body, message.View, message.Data)
	}
	if err != nil {
		return "", fmt.Errorf("mail: the email's view failed to render: %w", err)
	}

	return body.String(), nil
}

// SendEmail delivers a previously rendered [*Email] through m's transport. It
// binds any disk or relative-file attachments before calling the transport and
// returns an error if email has no recipients or if delivery fails.
//
// SendEmail panics if m is unbound and ctx does not carry an application scope.
func (m *Mailer) SendEmail(ctx context.Context, email *Email) error {
	m = m.bind(ctx, "mail.Mailer.SendEmail")
	if email.recipients() == 0 {
		return errNoRecipients
	}
	// An email decoded from JSON, such as a queued one, comes without its
	// open disks and base path.
	bound := *email
	bound.Attachments = slices.Clone(email.Attachments)
	if err := m.open(&bound); err != nil {
		return err
	}
	email = &bound

	transport := m.transport()
	ctx, span := startSend(ctx, m.name, transport, email)
	err := transport.Send(ctx, email)
	if err == nil {
		m.app.logger.DebugContext(ctx, "mail sent", "mailer", m.name, "id", email.ID, "mailable", email.MailableName)
	}
	endSpan(span, err)
	if err != nil {
		return fmt.Errorf("mail: the %s mailer didn't send the email: %w", m.name, err)
	}

	return nil
}

func (m *Mailer) transport() Transport {
	if fake, ok := m.app.fake.Get(); ok {
		return fake
	}

	return m.app.transports[m.name]
}

func (m *Mailer) open(email *Email) error {
	for i, attachment := range email.Attachments {
		bound, err := attachment.bind(m.app.config.App.BasePath, m.app.disks)
		if err != nil {
			return err
		}
		email.Attachments[i] = bound
	}

	return nil
}

type textKey struct{}

// IsText reports whether an email template is currently rendering to generate
// the plain-text body. Templates can omit HTML-only elements such as
// decorative images when IsText returns true:
//
//	{{if not isText}}<img src="{{.HeroURL}}" alt="">{{end}}
func IsText(ctx context.Context) bool {
	text, _ := ctx.Value(textKey{}).(bool)

	return text
}
