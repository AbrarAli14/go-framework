package laravel_test

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

type orderShipped struct{ Order int }

func (m orderShipped) Build() mail.Message {
	return mail.Message{Subject: "Order shipped", Text: "Your order has shipped"}
}

// outbox is a transport that keeps the email it sends, or fails with err.
type outbox struct {
	mu     sync.Mutex
	emails []*mail.Email
	err    error
}

func (o *outbox) Send(_ context.Context, email *mail.Email) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	o.emails = append(o.emails, email)

	return nil
}

func queuedMailClient(t *testing.T, cfg *config.Config, transport mail.Transport, written ...*lockedBuffer) *laraveltest.Client {
	options := queueOptions(cfg)
	options.Mailers = map[string]mail.Transport{"log": transport}
	if len(written) > 0 {
		options.Logger = slog.New(slog.NewTextHandler(written[0], &slog.HandlerOptions{Level: slog.LevelDebug}))
	}

	return laraveltest.New(t, options)
}

func TestAQueuedEmailIsEncryptedAndTheWorkerSendsIt(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		sent := &outbox{}
		written := &lockedBuffer{}
		client := queuedMailClient(t, cfg, sent, written)

		customer := mail.Address{Email: "taylor@laravel.com"}
		if err := mail.To(customer).Queue(client.Context(), orderShipped{Order: 42}); err != nil {
			t.Fatal(err)
		}
		if len(sent.emails) != 0 {
			t.Fatal("Queue sent the email at once")
		}
		payload, err := db.Table("apptest_jobs").On(conn).Value[string](t.Context(), "payload")
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range []string{"Order shipped", "taylor@laravel.com"} {
			if strings.Contains(payload, plain) {
				t.Errorf("the job's payload holds %q in plain text: %s", plain, payload)
			}
		}
		if !strings.Contains(payload, `"mailable":"laravel_test.orderShipped"`) {
			t.Errorf("the job's payload doesn't name the mailable: %s", payload)
		}

		client.Command("queue:work --stop-when-empty").AssertSuccessful()
		if len(sent.emails) != 1 || sent.emails[0].Subject != "Order shipped" || !sent.emails[0].HasTo("taylor@laravel.com") {
			t.Fatalf("the worker sent %+v, want the order email to taylor@laravel.com", sent.emails)
		}
		client.AssertDatabaseCount("apptest_jobs", 0)
		if !strings.Contains(written.String(), "msg=\"mail sent\" mailer=log id="+sent.emails[0].ID+" mailable=laravel_test.orderShipped") {
			t.Errorf("the worker's log doesn't name the mailable:\n%s", written.String())
		}
	})
}

func TestAQueuedEmailFailsForGoodOnlyWhenTheProviderRejectsItForGood(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		for _, status := range []int{422, 429, 503} {
			useQueueTables(t, cfg, conn)
			rejecting := &outbox{err: &mail.RejectedError{Status: status, Err: context.DeadlineExceeded}}
			client := queuedMailClient(t, cfg, rejecting)

			if err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Queue(client.Context(), orderShipped{}); err != nil {
				t.Fatal(err)
			}
			client.Command("queue:work --stop-when-empty").AssertSuccessful()

			assertFailedForGood(client, status == 422)
		}
	})
}

func TestAQueuedEmailThroughTheFailoverMailerRetriesWhileAMailerMayStillSendIt(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		for _, second := range []int{503, 422} {
			useQueueTables(t, cfg, conn)
			cfg.Mail.Mailer = "failover"
			cfg.Mail.Failover = []string{"resend", "ses"}
			options := queueOptions(cfg)
			options.Mailers = map[string]mail.Transport{
				"resend": &outbox{err: &mail.RejectedError{Status: 403, Err: errors.New("resend: the API key is suspended")}},
				"ses":    &outbox{err: &mail.RejectedError{Status: second, Err: errors.New("ses: SES refused the email")}},
			}
			client := laraveltest.New(t, options)

			if err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Queue(client.Context(), orderShipped{}); err != nil {
				t.Fatal(err)
			}
			client.Command("queue:work --stop-when-empty").AssertSuccessful()

			assertFailedForGood(client, second == 422)
		}
	})
}

func TestTheMailFakeRecordsQueuedEmailWithWhereItWent(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Mail.Queue = "mail"
	client := laraveltest.New(t, laravel.Options{Config: cfg})
	fake := mailtest.New(client)
	ctx := client.Context()
	mailer := mail.To(mail.Address{Email: "taylor@laravel.com"})

	if err := mailer.Delay(10*time.Minute).Queue(ctx, orderShipped{Order: 42}); err != nil {
		t.Fatal(err)
	}
	if err := mailer.OnConnection("sync").OnQueue("priority").Queue(ctx, orderShipped{Order: 7}); err != nil {
		t.Fatal(err)
	}

	fake.AssertQueued(func(m orderShipped, email mail.QueuedEmail) bool {
		return m.Order == 42 && email.Queue == "mail" && email.Connection == "" && email.Delay == 10*time.Minute && email.HasTo("taylor@laravel.com")
	})
	fake.AssertQueued(func(m orderShipped, email mail.QueuedEmail) bool {
		return m.Order == 7 && email.Queue == "priority" && email.Connection == "sync" && email.Delay == 0
	})
	fake.AssertQueuedTimes[orderShipped](2)
	fake.AssertSentTimes[orderShipped](0)

	err := mailer.Queue(ctx, mail.Message{
		Subject:     "Report",
		Text:        "Attached",
		Attachments: []mail.Attachment{mail.AttachFS(fstest.MapFS{"report.csv": {Data: []byte("a,b")}}, "report.csv")},
	})
	if err == nil || !strings.Contains(err.Error(), "AttachDisk") {
		t.Errorf("queueing an AttachFS attachment returned %v, want an error that names AttachDisk", err)
	}
	fake.AssertQueuedTimes[mail.Message](0)
}

func TestTheMailFakeRecordsQueuedEmailThroughTheFailoverMailer(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Mail.Mailer = "failover"
	cfg.Mail.Failover = []string{"resend", "ses"}
	client := laraveltest.New(t, laravel.Options{Config: cfg})
	fake := mailtest.New(client)

	if err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Queue(client.Context(), orderShipped{Order: 42}); err != nil {
		t.Fatal(err)
	}
	fake.AssertQueued(func(m orderShipped, email mail.QueuedEmail) bool {
		return m.Order == 42 && email.Mailer == "failover"
	})
}

type welcomeJob struct{ Email string }

func (j welcomeJob) Handle(ctx context.Context) error {
	return mail.To(mail.Address{Email: j.Email}).Send(ctx, orderShipped{Order: 7})
}

func TestMailIsSentFromAJobAndATestsContext(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Jobs: []any{welcomeJob{}}})
	fake := mailtest.New(client)

	client.Attempt(welcomeJob{Email: "taylor@laravel.com"}).AssertSucceeded()
	if err := mail.To(mail.Address{Email: "abigail@laravel.com"}).Queue(client.Context(), orderShipped{Order: 8}); err != nil {
		t.Fatal(err)
	}

	fake.AssertSent(func(m orderShipped, email *mail.Email) bool {
		return m.Order == 7 && email.HasTo("taylor@laravel.com")
	})
	fake.AssertQueued(func(m orderShipped, email mail.QueuedEmail) bool {
		return m.Order == 8 && email.HasTo("abigail@laravel.com")
	})
}

func TestAMailerWithoutTheApplicationsContextPanicsWithTheFix(t *testing.T) {
	defer func() {
		message, _ := recover().(string)
		if !strings.Contains(message, "mail.Mailer.Send needs the application's context") {
			t.Errorf("the panic was %q, want one that names mail.Mailer.Send", message)
		}
	}()

	_ = mail.To(mail.Address{Email: "taylor@laravel.com"}).Send(t.Context(), orderShipped{})
}

func TestAQueuedEmailKeepsAnUploadThatTheRequestDeletes(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		sent := &outbox{}
		options := queueOptions(cfg)
		options.Mailers = map[string]mail.Transport{"log": sent}
		var uploaded string
		options.Routes = laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/contracts", func(r *web.Request) *web.Response {
				var form struct {
					Contract *web.Upload `json:"contract"`
				}
				if err := r.BindInto(&form); err != nil {
					return web.Fail(err)
				}
				contract := form.Contract
				uploaded = contract.Path()

				err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Queue(r, mail.Message{
					Subject:     "Your contract",
					Text:        "Attached.",
					Attachments: []mail.Attachment{mail.AttachUpload(contract, "Contract.pdf")},
				})
				if err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
		}}
		client := laraveltest.New(t, options)

		client.Upload("/api/contracts", nil, webtest.File{Field: "contract", Name: "scan-0042.pdf", Content: []byte("%PDF-1.7 signed")}).AssertNoContent()
		if _, err := os.Stat(uploaded); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the upload's temporary file is still there after the response: %v", err)
		}
		client.Command("queue:work --stop-when-empty").AssertSuccessful()

		if len(sent.emails) != 1 {
			t.Fatalf("the worker sent %d emails, want the contract", len(sent.emails))
		}
		attachment := sent.emails[0].Attachments[0]
		data, err := attachment.Read(t.Context())
		if err != nil || string(data) != "%PDF-1.7 signed" || attachment.Name() != "Contract.pdf" || attachment.ContentType() != "application/pdf" {
			t.Errorf("the worker attached %s (%s): %q, %v, want the uploaded PDF as Contract.pdf", attachment.Name(), attachment.ContentType(), data, err)
		}
	})
}
