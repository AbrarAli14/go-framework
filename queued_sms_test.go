package laravel_test

import (
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queuetest"
	"go.laravel.com/sms"
)

var telnyxCreated = httpclienttest.JSON(map[string]any{"data": map[string]string{"id": "msg-1"}})

func useTelnyx(cfg *config.Config) {
	cfg.SMS.Sender = "telnyx"
	cfg.SMS.From = "+15555550100"
	cfg.SMS.Telnyx.Key = "KEY_TEST"
}

func TestAQueuedTextIsEncryptedAndTheWorkerSendsIt(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		useTelnyx(cfg)
		client := laraveltest.New(t, queueOptions(cfg))
		telnyx := httpclienttest.New(client).Respond("api.telnyx.com/*", telnyxCreated)

		if err := sms.To("+1 (555) 555-0123").Queue(client.Context(), "Your sign-in code is 913642"); err != nil {
			t.Fatal(err)
		}
		telnyx.AssertNothingSent()
		payload, err := db.Table("apptest_jobs").On(conn).Value[string](t.Context(), "payload")
		if err != nil {
			t.Fatal(err)
		}
		for _, plain := range []string{"913642", "5555550123"} {
			if strings.Contains(payload, plain) {
				t.Errorf("the job's payload holds %q in plain text: %s", plain, payload)
			}
		}

		client.Command("queue:work --stop-when-empty").AssertSuccessful()
		telnyx.AssertSent(func(req *httpclienttest.Request) bool {
			data := req.Data()
			return req.URL == "https://api.telnyx.com/v2/messages" && req.HasHeader("Authorization", "Bearer KEY_TEST") &&
				data["to"] == "+15555550123" && data["from"] == "+15555550100" && data["text"] == "Your sign-in code is 913642"
		})
		client.AssertDatabaseCount("apptest_jobs", 0)
	})
}

func TestAQueuedTextFailsForGoodOnlyWhenTelnyxRefusesItForGood(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		for _, refusal := range []struct {
			status    int
			code      string
			permanent bool
		}{
			{422, "40002", true},
			{409, "40321", true},
			{409, "10036", false},
			{429, "10011", false},
			{503, "10016", false},
		} {
			useQueueTables(t, cfg, conn)
			useTelnyx(cfg)
			answer := httpclienttest.JSON(map[string]any{"errors": []map[string]string{{"code": refusal.code, "title": "Refused"}}}).WithStatus(refusal.status)
			client := laraveltest.New(t, queueOptions(cfg))
			httpclienttest.New(client).Respond("api.telnyx.com/*", answer)

			if err := sms.To("+15555550123").Queue(client.Context(), "Hi"); err != nil {
				t.Fatal(err)
			}
			client.Command("queue:work --stop-when-empty").AssertSuccessful()

			assertFailedForGood(client, refusal.permanent)
		}
	})
}

func TestEveryAttemptOfAQueuedTextSendsTheSameIdempotencyKey(t *testing.T) {
	cfg := laraveltest.Config()
	useTelnyx(cfg)
	client := laraveltest.New(t, queueOptions(cfg))
	telnyx := httpclienttest.New(client).Respond("api.telnyx.com/*", httpclienttest.NewSequence(httpclienttest.Status(503), telnyxCreated))
	jobs := queuetest.New(client)

	if err := sms.To("+15555550123").OnQueue("sms").Queue(client.Context(), "Hi"); err != nil {
		t.Fatal(err)
	}
	pushed := jobs.Pushed[any]()
	if len(pushed) != 1 || pushed[0].Queue != "sms" {
		t.Fatalf("pushed %+v, want one job on the sms queue", pushed)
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

func TestTheSMSSenderAndQueueConnectionMustExist(t *testing.T) {
	for _, change := range []struct {
		name string
		set  func(cfg *config.Config)
		want string
	}{
		{"sender", func(cfg *config.Config) { cfg.SMS.Sender = "twilio" }, `SMS_SENDER is set to "twilio"`},
		{"queue connection", func(cfg *config.Config) { cfg.SMS.QueueConnection = "missing" }, `SMS_QUEUE_CONNECTION is set to "missing"`},
	} {
		t.Run(change.name, func(t *testing.T) {
			options := queueOptions(laraveltest.Config())
			change.set(options.Config)
			_, err := laravel.New(options)
			if err == nil || !strings.Contains(err.Error(), change.want) {
				t.Errorf("New returned %v, want an error that says %s", err, change.want)
			}
		})
	}
}
