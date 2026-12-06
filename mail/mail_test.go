package mail_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type orderShipped struct {
	order int
}

func (m orderShipped) Build() mail.Message {
	return mail.Message{
		Subject: "Your order has shipped",
		View:    "mails.order-shipped",
		Data:    testviews.Order{ID: m.order, ETA: "Friday"},
	}
}

type user struct {
	name, email string
}

func (u user) MailAddress() mail.Address {
	return mail.Address{Name: u.name, Email: u.email}
}

func options(t *testing.T) laravel.Options {
	t.Helper()
	cfg := laraveltest.Config()
	cfg.App.Name = "Acme"
	cfg.App.URL = "https://acme.test"
	cfg.Mail.FromName = "Acme"

	return laravel.Options{
		Config:    cfg,
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Routes: laravel.Routes{Web: func(route *routing.Router, cfg *config.Config) {
			route.Post("/orders/{order}/ship", func(r *web.Request) *web.Response {
				customer := user{"Taylor Otwell", "taylor@laravel.com"}
				if err := mail.To(customer).Send(r, orderShipped{order: 42}); err != nil {
					return web.Fail(err)
				}

				return web.Redirect("/orders/42")
			}).Name("orders.ship")
			route.Get("/orders/{order}", func(r *web.Request) *web.Response { return web.HTML("") }).Name("orders.show")
		}},
	}
}

// outbox is a mailer's transport that keeps what it sends, for a test that
// gives the application mailers of its own.
type outbox struct {
	mu     sync.Mutex
	emails []*mail.Email
}

func (o *outbox) Send(_ context.Context, email *mail.Email) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.emails = append(o.emails, email)

	return nil
}

func (o *outbox) sent() []*mail.Email {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.emails
}

// app returns a client of the test application. A non-nil change edits the
// application's options first.
func app(t *testing.T, change func(*laravel.Options)) *laraveltest.Client {
	t.Helper()
	o := options(t)
	if change != nil {
		change(&o)
	}

	return laraveltest.New(t, o)
}

func appContext(t *testing.T, change func(*laravel.Options)) context.Context {
	t.Helper()

	return app(t, change).Context()
}

func TestAMailableRendersItsViewAndATextVersion(t *testing.T) {
	client := laraveltest.New(t, options(t))
	fake := mailtest.New(client)

	client.Post("/orders/42/ship", nil).AssertRedirect("/orders/42")

	sent := fake.Sent[orderShipped]()
	if len(sent) != 1 {
		t.Fatalf("sent %d emails, want 1", len(sent))
	}
	email := sent[0]
	if email.Subject != "Your order has shipped" || !email.HasTo("TAYLOR@laravel.com") {
		t.Errorf("subject %q to %v", email.Subject, email.To)
	}
	if email.From != (mail.Address{Name: "Acme", Email: "hello@example.com"}) {
		t.Errorf("from %v, want MAIL_FROM_ADDRESS and MAIL_FROM_NAME", email.From)
	}
	for _, want := range []string{`<h1>Your order shipped</h1>`, `href="https://acme.test/orders/42/track"`, `class="panel"`, `<title>Acme</title>`} {
		if !strings.Contains(email.HTML, want) {
			t.Errorf("the HTML body lacks %s:\n%s", want, email.HTML)
		}
	}

	want := `Acme: https://acme.test

Your order shipped
==================

Order #42 is on its way.

    Arriving Friday

Track your order: https://acme.test/orders/42/track

© Acme. All rights reserved.`
	if diff := cmp.Diff(want, email.Text); diff != "" {
		t.Errorf("text body (-want +got):\n%s", diff)
	}
}

func TestAnEmailFillsTheLayoutsBlocks(t *testing.T) {
	email, err := mail.Render(appContext(t, nil), mail.Message{View: "mails.receipt", Data: "https://acme.test/receipts/9"})
	if err != nil {
		t.Fatal(err)
	}

	want := "Acme: https://acme.test\n\nThanks for your order.\n\nView receipt: https://acme.test/receipts/9\n\nOnly in Outlook's table\n\nOr open https://acme.test/receipts/9\n\nAcme Inc."
	if diff := cmp.Diff(want, email.Text); diff != "" {
		t.Errorf("text body (-want +got):\n%s", diff)
	}
	for _, want := range []string{`hero.png`, `align="center"`, `button-secondary`, `Acme Inc.`} {
		if !strings.Contains(email.HTML, want) {
			t.Errorf("the HTML body lacks %s", want)
		}
	}
	if strings.Contains(email.HTML, "All rights reserved") {
		t.Error("the default footer still shows")
	}
}

func TestMailViewsReadTheApplicationWithoutARequest(t *testing.T) {
	ctx := appContext(t, nil)

	email, err := mail.Render(ctx, mail.Message{View: "mails.routed"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(email.HTML, `href="https://acme.test/orders/7"`) {
		t.Errorf("urls.Route in a mail view gave %s", email.HTML)
	}

	_, err = mail.Render(ctx, mail.Message{View: "mails.csrf"})
	if err == nil || !strings.Contains(err.Error(), "error calling csrfField: view: the function needs the request") || !strings.Contains(err.Error(), "leave it out of mail views") {
		t.Errorf("csrfField in a mail view returned %v, want an error that says to leave it out", err)
	}
}

func TestInternationalDomainsSendInTheirASCIIForm(t *testing.T) {
	email, err := mail.To(mail.Address{Email: "jürgen@bücher.de"}).Render(appContext(t, nil), mail.Message{Text: "Hallo"})
	if err != nil {
		t.Fatal(err)
	}

	if email.To[0].Email != "jürgen@xn--bcher-kva.de" || !email.HasTo("JÜRGEN@bücher.de") || !email.HasTo("jürgen@xn--bcher-kva.de") {
		t.Errorf("to %v", email.To)
	}
}

func TestAnInvalidEmailFailsBeforeReachingTheTransport(t *testing.T) {
	client := app(t, nil)
	fake := mailtest.New(client)
	ctx := client.Context()
	to := mail.Address{Email: "taylor@laravel.com"}

	cases := map[string]struct {
		mailer  *mail.Mailer
		message mail.Message
		want    string
	}{
		"no recipients":          {mail.To(), mail.Message{Text: "Hi"}, "has no recipients"},
		"an invalid recipient":   {mail.To(mail.Address{Email: "taylor"}), mail.Message{Text: "Hi"}, `recipient address "taylor"`},
		"a subject on two lines": {mail.To(to), mail.Message{Subject: "Hi\r\nBcc: victim@example.com"}, "the subject"},
		"a reserved header":      {mail.To(to), mail.Message{Headers: map[string]string{"Bcc": "victim@example.com"}}, "the Bcc header comes from"},
		"a header on two lines":  {mail.To(to), mail.Message{Headers: map[string]string{"X-Campaign": "a\nb"}}, "X-Campaign header"},
		"a tag with spaces":      {mail.To(to), mail.Message{Tags: map[string]string{"category": "order shipped"}}, "category tag's value"},
		"an HTTP attachment":     {mail.To(to), mail.Message{Attachments: []mail.Attachment{mail.AttachURL("http://acme.test/a.pdf")}}, "must use HTTPS"},
		"a bad content type":     {mail.To(to), mail.Message{Attachments: []mail.Attachment{mail.AttachData(nil, "a.pdf").WithMime("application/pdf\r\nBcc: x")}}, "isn't valid"},
		"too much attached": {mail.To(to), mail.Message{Attachments: []mail.Attachment{
			mail.AttachData(make([]byte, mail.AttachmentLimit), "a.bin"),
			mail.AttachData([]byte("x"), "b.bin"),
		}}, "b.bin takes the email's attachments over 25 MiB"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.mailer.Send(ctx, tc.message)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
	fake.AssertNothingSent()
}

func TestUseSendsThroughAnotherMailer(t *testing.T) {
	postmark, ses := &outbox{}, &outbox{}
	ctx := appContext(t, func(o *laravel.Options) {
		o.Config.Mail.Mailer = "postmark"
		o.Mailers = map[string]mail.Transport{"postmark": postmark, "ses": ses}
	})

	if err := mail.Use("ses").To(mail.Address{Email: "taylor@laravel.com"}).Send(ctx, mail.Message{Text: "Hi"}); err != nil {
		t.Fatal(err)
	}
	if len(ses.sent()) != 1 || len(postmark.sent()) != 0 {
		t.Errorf("ses sent %d and postmark %d, want ses alone to send one", len(ses.sent()), len(postmark.sent()))
	}

	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), `no mailer named "sse"`) {
			t.Errorf("sending with an unknown mailer recovered %v", r)
		}
	}()
	_ = mail.Use("sse").To(mail.Address{Email: "taylor@laravel.com"}).Send(ctx, mail.Message{Text: "Hi"})
}

type postmarkPackage struct{ transport mail.Transport }

func (p postmarkPackage) Register(app *laravel.Registrar) error {
	app.Mailer("postmark", p.transport)
	return nil
}

func TestAPackageAddsAMailer(t *testing.T) {
	fromPackage, own := &outbox{}, &outbox{}
	to := mail.Address{Email: "taylor@laravel.com"}
	ctx := appContext(t, func(o *laravel.Options) {
		o.Config.Mail.Mailer = "postmark"
		o.Packages = []laravel.Package{postmarkPackage{fromPackage}}
	})
	if err := mail.To(to).Send(ctx, mail.Message{Text: "Hi"}); err != nil {
		t.Fatal(err)
	}
	if len(fromPackage.sent()) != 1 {
		t.Errorf("the package's mailer sent %d, want 1", len(fromPackage.sent()))
	}

	ctx = appContext(t, func(o *laravel.Options) {
		o.Config.Mail.Mailer = "postmark"
		o.Packages = []laravel.Package{postmarkPackage{fromPackage}}
		o.Mailers = map[string]mail.Transport{"postmark": own}
	})
	if err := mail.To(to).Send(ctx, mail.Message{Text: "Hi"}); err != nil {
		t.Fatal(err)
	}
	if len(own.sent()) != 1 || len(fromPackage.sent()) != 1 {
		t.Errorf("the application's mailer sent %d and the package's %d, want one more from the application's", len(own.sent()), len(fromPackage.sent()))
	}
}

type failing struct{}

func (failing) Send(context.Context, *mail.Email) error { return errors.New("Resend is down") }

func TestTheFailoverMailerTriesEachMailerInTurn(t *testing.T) {
	backup := &outbox{}
	var logs strings.Builder
	// Without config.Mail.Failover, the failover mailer tries resend, then
	// ses.
	ctx := appContext(t, func(o *laravel.Options) {
		o.Config.Mail.Mailer = "failover"
		o.Mailers = map[string]mail.Transport{"resend": failing{}, "ses": backup}
		o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})

	err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Send(ctx, mail.Message{Text: "Hi"})
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.sent()) != 1 {
		t.Errorf("the backup sent %d, want 1", len(backup.sent()))
	}
	if !strings.Contains(logs.String(), "the resend mailer failed") || !strings.Contains(logs.String(), "Resend is down") {
		t.Errorf("logs lack the failover warning:\n%s", logs.String())
	}
}

func TestTheFailoverMailerTriesTheMailersThatTheConfigurationLists(t *testing.T) {
	resend := &outbox{}
	ctx := appContext(t, func(o *laravel.Options) {
		o.Config.Mail.Mailer = "failover"
		o.Config.Mail.Failover = []string{"ses", "resend"}
		o.Mailers = map[string]mail.Transport{"resend": resend, "ses": failing{}}
	})

	if err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Send(ctx, mail.Message{Text: "Hi"}); err != nil {
		t.Fatal(err)
	}
	if len(resend.sent()) != 1 {
		t.Errorf("resend sent %d after ses failed, want 1", len(resend.sent()))
	}
}

func TestAMailableThatNamesItsRecipientsSendsAndQueuesWithoutTo(t *testing.T) {
	client := app(t, nil)
	fake := mailtest.New(client)
	ctx := client.Context()
	message := mail.Message{To: []mail.Address{{Email: "taylor@laravel.com"}}, Subject: "Invoice paid", Text: "Thanks."}

	if err := mail.Send(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := mail.Queue(ctx, message); err != nil {
		t.Fatal(err)
	}
	if err := mail.Send(ctx, mail.Message{Text: "Nobody"}); err == nil || !strings.Contains(err.Error(), "no recipients") {
		t.Errorf("sending without recipients returned %v, want an error naming the missing recipients", err)
	}

	fake.AssertSent(func(_ mail.Message, email *mail.Email) bool { return email.HasTo("taylor@laravel.com") })
	fake.AssertQueued(func(_ mail.Message, email mail.QueuedEmail) bool { return email.HasTo("taylor@laravel.com") })
}

func TestAnEmailIsTracedFromItsRenderToItsSend(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	postmark := &outbox{}
	client := app(t, func(o *laravel.Options) {
		o.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		o.Config.Mail.Mailer = "postmark"
		o.Mailers = map[string]mail.Transport{"postmark": postmark}
	})

	client.Post("/orders/42/ship", nil).AssertRedirect("/orders/42")
	client.Get("/orders/42").AssertOK()

	spans := exporter.GetSpans()
	byName := map[string]tracetest.SpanStub{}
	for _, span := range spans {
		byName[span.Name] = span
	}
	request, render, send := byName["POST /orders/{order}/ship"], byName["mail.render"], byName["mail.send"]
	if !render.SpanContext.IsValid() || !send.SpanContext.IsValid() {
		t.Fatalf("spans %v lack mail.render or mail.send", names(spans))
	}
	for _, child := range []tracetest.SpanStub{render, send} {
		if child.Parent.SpanID() != request.SpanContext.SpanID() {
			t.Errorf("%s isn't a child of the request's span", child.Name)
		}
	}
	id := postmark.sent()[0].ID
	want := map[string]map[attribute.Key]attribute.Value{
		"mail.render": {"mail.mailable": attribute.StringValue("mail_test.orderShipped"), "mail.message.id": attribute.StringValue(id)},
		"mail.send": {
			"mail.mailer":     attribute.StringValue("postmark"),
			"mail.transport":  attribute.StringValue("mail_test"),
			"mail.message.id": attribute.StringValue(id),
			"mail.recipients": attribute.IntValue(1),
		},
	}
	for name, attrs := range want {
		got := map[attribute.Key]attribute.Value{}
		for _, kv := range byName[name].Attributes {
			got[kv.Key] = kv.Value
		}
		if diff := cmp.Diff(attrs, got, cmp.AllowUnexported(attribute.Value{})); diff != "" {
			t.Errorf("%s attributes (-want +got):\n%s", name, diff)
		}
	}
	for _, span := range spans {
		for _, kv := range span.Attributes {
			if strings.Contains(kv.Value.String(), "taylor@laravel.com") || strings.Contains(kv.Value.String(), "shipped") {
				t.Errorf("the span %s holds %s=%s, an address or subject", span.Name, kv.Key, kv.Value.String())
			}
		}
	}
}

func TestAFailedSendMarksItsSpanAsFailed(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	client := app(t, func(o *laravel.Options) {
		o.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		o.Config.Mail.Mailer = "resend"
		o.Mailers = map[string]mail.Transport{"resend": failing{}}
	})

	client.Post("/orders/42/ship", nil).AssertStatus(500)

	for _, span := range exporter.GetSpans() {
		if span.Name == "mail.send" {
			if span.Status.Code != codes.Error || span.Status.Description != "Resend is down" {
				t.Errorf("the failed send's span has status %v, want an error with the transport's message", span.Status)
			}
			return
		}
	}
	t.Error("the failed send started no mail.send span")
}

func names(spans tracetest.SpanStubs) []string {
	var names []string
	for _, span := range spans {
		names = append(names, span.Name)
	}

	return names
}

func TestAnUnknownMailerFailsTheApplication(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Mail.Mailer = "postmark"
	cfg.Mail.Failover = []string{"resend", "sparkpost"}

	_, err := laravel.New(laravel.Options{Config: cfg, Env: config.NewEnv(nil)})
	for _, want := range []string{`MAIL_MAILER is set to "postmark"`, `the failover mailer names "sparkpost"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want an error containing %s", err, want)
		}
	}
}

func TestTheTextVersionFollowsTheHTMLStructure(t *testing.T) {
	cases := map[string]struct{ html, want string }{
		"paragraphs, links, and headings": {
			"<h1>Your order\n shipped</h1><p>Hi <b>Taylor</b>,\n   order #42 is on its way.</p>" +
				`<p><a href="https://acme.test/track">Track your order</a></p>` +
				`<p>Questions? <a href="mailto:help@acme.test">help@acme.test</a> or <a href="https://acme.test">https://acme.test</a></p>`,
			"Your order shipped\n==================\n\nHi Taylor, order #42 is on its way.\n\nTrack your order: https://acme.test/track\n\nQuestions? help@acme.test or https://acme.test",
		},
		"entities decode once": {
			"<p>Q&amp;A with &lt;b&gt;Ann&lt;/b&gt; &copy; Acme&nbsp;Inc &amp;amp; &#x1F600;</p>",
			"Q&A with <b>Ann</b> © Acme Inc &amp; 😀",
		},
		"layout tables are blocks and data tables are rows": {
			`<table role="presentation"><tr><td>Acme</td></tr><tr><td>Body</td></tr></table>` +
				`<table><thead><tr><th>Item</th><th>Price</th></tr></thead><tbody><tr><td>Mug<td>$12</tr><tr><td>Tee</td><td>$20</td></tr></tbody></table>`,
			"Acme\n\nBody\n\nItem | Price\nMug | $12\nTee | $20",
		},
		"quotes, lists, breaks, and preformatted text": {
			"<blockquote><p>Arriving Friday</p><p>Signed for</p></blockquote>" +
				"<ul><li>One<li>Two</ul><ol><li>First</li><li><p>Second</p><p>more</p></li></ol>" +
				"<p>Line one<br>Line two</p><pre>  keep\n    this</pre><hr>",
			"    Arriving Friday\n\n    Signed for\n\n- One\n- Two\n\n1. First\n2. Second\n   more\n\nLine one\nLine two\n\n  keep\n    this\n\n---",
		},
		"heads, styles, scripts, comments, and images without alt text disappear": {
			`<!DOCTYPE html><html><head><title>Acme</title><style>p { color: red; }</style></head>` +
				`<body><!-- hidden --><script>alert(1)</script><img src="a.png"><img src="b.png" alt="Logo"><p>Shown</p></body></html>`,
			"Logo\n\nShown",
		},
		"broken markup still gives its text": {
			"<p>Open <b>bold</p><p>Next</i> 3 < 4 <",
			"Open bold\n\nNext 3 < 4 <",
		},
	}
	ctx := appContext(t, nil)
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			email, err := mail.Render(ctx, mail.Message{HTML: tc.html})
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, email.Text); diff != "" {
				t.Errorf("text body (-want +got):\n%s", diff)
			}
		})
	}
}

func TestTextReplacesTheGeneratedVersion(t *testing.T) {
	email, err := mail.Render(appContext(t, nil), mail.Message{HTML: "<p>Hi</p>", Text: "Written by hand"})
	if err != nil {
		t.Fatal(err)
	}
	if email.HTML != "<p>Hi</p>" || email.Text != "Written by hand" {
		t.Errorf("html %q, text %q", email.HTML, email.Text)
	}
}

func TestOutlookSeesItsConditionalComments(t *testing.T) {
	email, err := mail.Render(appContext(t, nil), mail.Message{View: "mails.receipt", Data: "https://acme.test/receipts/9"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<!--[if mso]><noscript><xml><o:OfficeDocumentSettings>`,
		`<!--[if mso]><table width="560"><tr><td><![endif]--><p>Only in Outlook's table</p><!--[if mso]></td></tr></table><![endif]-->`,
	} {
		if !strings.Contains(email.HTML, want) {
			t.Errorf("the HTML body lacks %s:\n%s", want, email.HTML)
		}
	}
	if strings.Contains(email.Text, "mso") || strings.Contains(email.Text, "<table") {
		t.Errorf("the text body shows Outlook's markup: %q", email.Text)
	}
}

func TestAnEmailMayHaveATextViewOfItsOwn(t *testing.T) {
	email, err := mail.Render(appContext(t, nil), mail.Message{View: "mails.order-shipped", TextView: "mails.order-shipped", Data: testviews.Order{ID: 42, ETA: "<Friday>"}})
	if err != nil {
		t.Fatal(err)
	}
	// text/template escapes nothing, so the text shows & and < as they are.
	if want := "Order #42 shipped & arrives <Friday>.\nTrack it at https://acme.test/orders/42/track"; email.Text != want {
		t.Errorf("text body %q, want %q", email.Text, want)
	}
	if !strings.Contains(email.HTML, "Arriving &lt;Friday&gt;") {
		t.Errorf("the HTML body doesn't escape the ETA:\n%s", email.HTML)
	}
}

func TestAnApplicationReplacesOneMailComponent(t *testing.T) {
	shipped, _ := fs.ReadFile(testviews.Files, "mails/order-shipped.html")
	views := fstest.MapFS{
		"vendor/mail/button.html":  {Data: []byte(`<a href="{{.URL}}" class="override">{{.Label}} →</a>`)},
		"mails/order-shipped.html": {Data: shipped},
	}
	ctx := appContext(t, func(o *laravel.Options) { o.Views = views })

	email, err := mail.Render(ctx, orderShipped{order: 42})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(email.HTML, `<a href="https://acme.test/orders/42/track" class="override">Track your order →</a>`) {
		t.Errorf("the button isn't the application's:\n%s", email.HTML)
	}
	// The rest of the kit is still Laravel's.
	for _, want := range []string{`class="panel"`, `© Acme. All rights reserved.`} {
		if !strings.Contains(email.HTML, want) {
			t.Errorf("the HTML body lacks Laravel's %s", want)
		}
	}
	if strings.Contains(email.HTML, `class="button-cell"`) {
		t.Error("Laravel's button still shows")
	}

	_, err = laravel.New(laravel.Options{Config: laraveltest.Config(), Env: config.NewEnv(nil), Views: fstest.MapFS{"vendor/mail/buton.html": {Data: []byte("x")}}})
	if err == nil || !strings.Contains(err.Error(), "replaces mail::buton, which isn't a view of the mail namespace") {
		t.Errorf("New returned %v, want an error naming the misspelled component", err)
	}
}

func TestMailViewsEscapeWhatTheyShow(t *testing.T) {
	email, err := mail.Render(appContext(t, nil), mail.Message{View: "mails.hostile", Data: `javascript:alert("<x>")`})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(email.HTML, `href="#ZgotmplZ"`) || strings.Contains(email.HTML, "<x>") {
		t.Errorf("the hostile URL wasn't escaped: %s", email.HTML)
	}
}

func TestAddrBuildsRecipientAddresses(t *testing.T) {
	email, err := mail.To(mail.Addr("ops@example.com")).
		CC(mail.Addr("taylor@laravel.com", "Taylor Otwell")).
		Render(appContext(t, nil), mail.Message{Text: "Release live."})
	if err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff([]mail.Address{{Email: "ops@example.com"}}, email.To); diff != "" {
		t.Errorf("To (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]mail.Address{{Name: "Taylor Otwell", Email: "taylor@laravel.com"}}, email.CC); diff != "" {
		t.Errorf("CC (-want +got):\n%s", diff)
	}
}

func TestTheLogTransportLogsTheHTMLBodyOnlyAtDebug(t *testing.T) {
	email := &mail.Email{
		ID:      "msg-1",
		From:    mail.Addr("app@example.com"),
		To:      []mail.Address{mail.Addr("taylor@laravel.com")},
		Subject: "Reset password",
		HTML:    "<p>Click https://example.test/reset</p>",
		Text:    "Visit https://example.test/reset to reset your password.",
	}

	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var logged bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: level}))
		if err := (mail.LogTransport{Logger: logger}).Send(t.Context(), email); err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(logged.String(), "Visit https://example.test/reset to reset your password.") {
			t.Errorf("at %s, the log lacks the text body:\n%s", level, logged.String())
		}
		if shown := strings.Contains(logged.String(), "<p>Click"); shown != (level == slog.LevelDebug) {
			t.Errorf("at %s, the log shows the HTML body: %v, want %v:\n%s", level, shown, level == slog.LevelDebug, logged.String())
		}
	}
}
