package sms_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/laraveltest"
	"go.laravel.com/notification"
	"go.laravel.com/notificationtest"
	"go.laravel.com/queuetest"
	"go.laravel.com/sms"
	"go.laravel.com/smstest"
	"go.laravel.com/tracing"
)

func TestNumbersNormalizeToE164AndNationalOrMalformedNumbersFail(t *testing.T) {
	for number, want := range map[string]string{
		"+15555550123":      "+15555550123",
		"+1 (555) 555-0123": "+15555550123",
		"+44 20.7946.0958":  "+442079460958",
		"+6834002":          "+6834002",
	} {
		if got, err := sms.Normalize(number); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v, want %q", number, got, err, want)
		}
	}
	for _, number := range []string{"555-0123", "15555550123", "+0155555501", "+123456", "+1234567890123456", "+1555555012x", "+1555\n5550123", ""} {
		if got, err := sms.Normalize(number); err == nil {
			t.Errorf("Normalize(%q) = %q, want an error", number, got)
		}
	}
}

func telnyxApp(t *testing.T, change func(cfg *config.Config)) *laraveltest.Client {
	cfg := laraveltest.Config()
	cfg.SMS.Sender = "telnyx"
	cfg.SMS.Telnyx.Key = "KEY_TEST"
	if change != nil {
		change(cfg)
	}

	return laraveltest.New(t, laravel.Options{Config: cfg})
}

func TestTheMessagesNumberWinsOverTheSendersAndTheSendersOverSMSFrom(t *testing.T) {
	client := telnyxApp(t, func(cfg *config.Config) {
		cfg.SMS.From = "+15555550100"
		cfg.SMS.Senders = map[string]config.Telnyx{
			"alerts": {Key: "KEY_ALERTS", From: "+15555550150", MessagingProfileID: "profile-alerts"},
		}
	})
	telnyx := httpclienttest.New(client)
	ctx := client.Context()

	for _, send := range []func() error{
		func() error { return sms.To("+15555550123").Send(ctx, "default") },
		func() error { return sms.Use("alerts").To("+15555550123").Send(ctx, "alerts") },
		func() error { return sms.Use("alerts").To("+15555550123").From("Acme").Send(ctx, "own") },
		func() error {
			return notification.Send(ctx, page{sms.Text{Body: "notified", Sender: "alerts"}}, customer{Phone: "+15555550123"})
		},
		func() error {
			return notification.Queue(ctx, page{sms.Text{Body: "queued", Sender: "alerts", From: "Acme"}}, customer{Phone: "+15555550123"})
		},
	} {
		if err := send(); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	for _, req := range telnyx.Sent() {
		data := req.Data()
		got = append(got, fmt.Sprintf("%s %s %v %s", data["text"], data["from"], data["messaging_profile_id"], req.Header.Get("Authorization")))
	}
	want := []string{
		"default +15555550100 <nil> Bearer KEY_TEST",
		"alerts +15555550150 profile-alerts Bearer KEY_ALERTS",
		"own Acme profile-alerts Bearer KEY_ALERTS",
		"notified +15555550150 profile-alerts Bearer KEY_ALERTS",
		"queued Acme profile-alerts Bearer KEY_ALERTS",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Telnyx got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestInvalidMessagesAndMissingSettingsFailBeforeTelnyxIsCalled(t *testing.T) {
	client := telnyxApp(t, nil)
	telnyx := httpclienttest.New(client)
	withoutKey := telnyxApp(t, func(cfg *config.Config) { cfg.SMS.Telnyx.Key = "" })
	telnyxWithoutKey := httpclienttest.New(withoutKey)
	ctx, noKey := client.Context(), withoutKey.Context()

	for _, failed := range []struct {
		err  error
		want string
	}{
		{sms.To("555-0123").Send(ctx, "Hi"), "E.164"},
		{sms.To("+15555550123").Send(ctx, ""), "no text"},
		{sms.To("+15555550123").From("Ac\x00me").Send(ctx, "Hi"), "sender ID"},
		{sms.To("+15555550123").Send(ctx, "Hi"), "SMS_FROM or TELNYX_MESSAGING_PROFILE_ID"},
		{sms.To("+15555550123").From("Acme").Send(noKey, "Hi"), "TELNYX_KEY"},
	} {
		if failed.err == nil || !strings.Contains(failed.err.Error(), failed.want) {
			t.Errorf("the send returned %v, want an error that says %s", failed.err, failed.want)
		}
	}
	telnyx.AssertNothingSent()
	telnyxWithoutKey.AssertNothingSent()
}

func TestTheLogSenderLogsTheTextOnlyAtDebug(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var written bytes.Buffer
		client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Logger: slog.New(slog.NewTextHandler(&written, &slog.HandlerOptions{Level: level}))})

		if err := sms.To("+15555550123").Send(client.Context(), "Your code is 913642"); err != nil {
			t.Fatal(err)
		}

		logged := written.String()
		if !strings.Contains(logged, `msg="SMS logged" id=`) || !strings.Contains(logged, "to=+15555550123") {
			t.Errorf("at %s, the log sender wrote %q, want the recipient", level, logged)
		}
		if shown := strings.Contains(logged, "913642"); shown != (level == slog.LevelDebug) {
			t.Errorf("at %s, the log shows the text: %v, want %v:\n%s", level, shown, level == slog.LevelDebug, logged)
		}
	}
}

func TestASendIsASpanWithTheMessagesIDButNotItsNumberOrText(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter)).Tracer("test")
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config()})
	ctx, parent := tracing.Start(telemetry.WithTracer(client.Context(), tracer), "SignIn")

	if err := sms.To("+15555550123").Send(ctx, "Your code is 913642"); err != nil {
		t.Fatal(err)
	}
	parent.End()

	var send tracetest.SpanStub
	for _, span := range exporter.GetSpans() {
		if span.Name == "sms.send" {
			send = span
		}
	}
	if send.Parent.SpanID() != parent.SpanContext().SpanID() {
		t.Fatalf("spans %v lack an sms.send span inside SignIn", exporter.GetSpans())
	}
	got := map[string]string{}
	for _, kv := range send.Attributes {
		got[string(kv.Key)] = kv.Value.String()
	}
	if got["sms.sender"] != "log" || got["sms.driver"] != "log" || len(got["sms.message.id"]) != 36 || len(got) != 3 {
		t.Errorf("sms.send has attributes %v, want the sender, its driver, and the message's ID alone", got)
	}
}

func TestTheFakeRecordsSentAndQueuedMessagesWithWhereTheyWent(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.SMS.Queue = "sms"
	client := laraveltest.New(t, laravel.Options{Config: cfg})
	texts := smstest.New(client)
	ctx := client.Context()

	if err := sms.To("+1 555 555 0123").Send(ctx, "Your code is 913642"); err != nil {
		t.Fatal(err)
	}
	if err := sms.Use("telnyx").To("+15555550124").Delay(5*time.Minute).Queue(ctx, "Your order shipped."); err != nil {
		t.Fatal(err)
	}
	if err := sms.To("555-0123").Send(ctx, "Hi"); err == nil {
		t.Error("the fake sent to a national number, want the send to fail as a real one would")
	}

	texts.AssertSentTimes(1)
	texts.AssertSent(func(message sms.Message) bool {
		return message.To == "+15555550123" && strings.Contains(message.Text, "913642")
	})
	texts.AssertQueuedTimes(1)
	texts.AssertQueued(func(message sms.QueuedMessage) bool {
		return message.To == "+15555550124" && message.Sender == "telnyx" && message.Queue == "sms" && message.Delay == 5*time.Minute
	})
}

func TestTheFakesFailuresListWhatItRecorded(t *testing.T) {
	recorder := &failures{TB: t}
	client := laraveltest.New(recorder, laravel.Options{Config: laraveltest.Config()})
	texts := smstest.New(client)
	if err := sms.To("+15555550123").Send(client.Context(), "Hello"); err != nil {
		t.Fatal(err)
	}

	texts.AssertNothingSent()

	if len(recorder.messages) != 1 || !strings.Contains(recorder.messages[0], `sent to +15555550123: "Hello"`) {
		t.Errorf("the failure was %q, want it to list the message", recorder.messages)
	}
}

type failures struct {
	testing.TB
	messages []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
}

type customer struct {
	Phone string
}

func (c customer) SMSNumber() string { return c.Phone }

type page struct {
	text sms.Text
}

func (n page) Messages(customer) (notification.Messages, error) {
	return notification.Messages{Channels: []any{n.text}}, nil
}

type orderShipped struct {
	Order int
}

func (n orderShipped) Messages(customer) (notification.Messages, error) {
	return notification.Messages{Channels: []any{sms.Text{Body: fmt.Sprintf("Order #%d has shipped.", n.Order)}}}, nil
}

func TestNotificationsSendTextsToEachNotifiablesNumber(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config()})
	texts := smstest.New(client)

	err := notification.Send(client.Context(), orderShipped{Order: 42}, customer{Phone: "+15555550123"}, customer{})
	if err != nil {
		t.Fatal(err)
	}

	texts.AssertSentTimes(1)
	texts.AssertSent(func(message sms.Message) bool {
		return message.To == "+15555550123" && message.Text == "Order #42 has shipped."
	})
}

func TestTheNotificationFakeRecordsTexts(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config()})
	sent := notificationtest.New(client)

	if err := notification.Send(client.Context(), orderShipped{Order: 42}, customer{Phone: "+15555550123"}); err != nil {
		t.Fatal(err)
	}

	sent.AssertSentTo(customer{Phone: "+15555550123"}, func(shipped notificationtest.Sent[orderShipped]) bool {
		text, ok := shipped.Message[sms.Text]()
		return ok && text.Body == "Order #42 has shipped."
	})
}

type emptyText struct{}

func (emptyText) Messages(customer) (notification.Messages, error) {
	return notification.Messages{Channels: []any{sms.Text{}}}, nil
}

func TestAnEmptyNotificationTextFailsBeforeAnythingIsSent(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config()})
	texts := smstest.New(client)

	err := notification.Send(client.Context(), emptyText{}, customer{Phone: "+15555550123"})

	if err == nil || !strings.Contains(err.Error(), "no text") {
		t.Errorf("Send returned %v, want an error that says the message has no text", err)
	}
	texts.AssertNothingSent()
}

func TestEveryAttemptOfAQueuedNotificationTextSendsTheSameIdempotencyKey(t *testing.T) {
	client := telnyxApp(t, func(cfg *config.Config) { cfg.SMS.From = "+15555550100" })
	jobs := queuetest.New(client)
	telnyx := httpclienttest.New(client).Respond("api.telnyx.com/*", httpclienttest.NewSequence(httpclienttest.Status(503), httpclienttest.JSON(map[string]any{"data": map[string]string{"id": "msg-1"}})))

	if err := notification.Queue(client.Context(), orderShipped{Order: 42}, customer{Phone: "+15555550123"}); err != nil {
		t.Fatal(err)
	}
	pushed := jobs.Pushed[any]()
	if len(pushed) != 1 {
		t.Fatalf("pushed %d jobs, want 1", len(pushed))
	}
	queuetest.Attempt(t, client.Context(), pushed[0].Job).AssertFailed()
	queuetest.Attempt(t, client.Context(), pushed[0].Job, queuetest.Number(2)).AssertSucceeded()

	sent := telnyx.Sent()
	if len(sent) != 2 {
		t.Fatalf("Telnyx got %d requests, want 2", len(sent))
	}
	key := sent[0].Header.Get("Idempotency-Key")
	if key == "" || sent[1].Header.Get("Idempotency-Key") != key {
		t.Errorf("the attempts sent the idempotency keys %q and %q, want one key", key, sent[1].Header.Get("Idempotency-Key"))
	}
}

func TestDeliveringAQueuedTextUsesTheInstalledFake(t *testing.T) {
	client := telnyxApp(t, func(cfg *config.Config) { cfg.SMS.From = "+15555550100" })
	jobs := queuetest.New(client)
	telnyx := httpclienttest.New(client)

	if err := sms.To("+15555550123").Queue(client.Context(), "Your order shipped."); err != nil {
		t.Fatal(err)
	}
	pushed := jobs.Pushed[any]()
	if len(pushed) != 1 {
		t.Fatalf("pushed %d jobs, want 1", len(pushed))
	}

	texts := smstest.New(client)
	queuetest.Attempt(t, client.Context(), pushed[0].Job).AssertSucceeded()

	telnyx.AssertNothingSent()
	texts.AssertSent(func(message sms.Message) bool {
		return message.To == "+15555550123" && message.Text == "Your order shipped."
	})
}
