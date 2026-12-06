package laravel_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/broadcasttest"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/notification"
	"go.laravel.com/notificationtest"
	"go.laravel.com/sms"
)

// member receives email and chat messages.
type member struct {
	Name, Email, Room string
}

func (m member) MailAddress() mail.Address { return mail.Address{Name: m.Name, Email: m.Email} }

func (m member) ChatRoom() string { return m.Room }

type chatter interface{ ChatRoom() string }

type chatPost struct {
	Text string `json:"text"`
}

// chatRejected is a chat service's refusal, which retrying can't fix when
// it's permanent.
type chatRejected struct{ permanent bool }

func (e chatRejected) Error() string   { return "the chat service rejected the message" }
func (e chatRejected) Permanent() bool { return e.permanent }

// chatService keeps what its channel posts, or fails with err.
type chatService struct {
	mu    sync.Mutex
	posts []string
	err   error
}

func (s *chatService) channel() notification.Channel {
	return notification.NewChannel("chat", chatter.ChatRoom, func(_ context.Context, room string, post chatPost) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return s.err
		}
		s.posts = append(s.posts, room+": "+post.Text)

		return nil
	})
}

type deployFinished struct{ Version string }

func (n deployFinished) Messages(m member) (notification.Messages, error) {
	return notification.Messages{
		Mail:     mail.Message{Subject: "Deployed " + n.Version, Text: "Hi " + m.Name},
		Channels: []any{chatPost{Text: fmt.Sprintf("%s deployed for %s", n.Version, m.Name)}},
	}, nil
}

func queuedNotificationClient(t *testing.T, cfg *config.Config, emails *outbox, chat *chatService) *laraveltest.Client {
	options := queueOptions(cfg)
	options.Mailers = map[string]mail.Transport{"log": emails}
	options.NotificationChannels = []notification.Channel{chat.channel()}

	return laraveltest.New(t, options)
}

var team = []member{{Name: "Taylor", Email: "taylor@laravel.com", Room: "ops"}, {Name: "Abigail", Email: "abigail@laravel.com", Room: "web"}}

func TestAQueuedNotificationQueuesAJobForEachNotifiableAndChannel(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		emails, chat := &outbox{}, &chatService{}
		client := queuedNotificationClient(t, cfg, emails, chat)

		err := notification.OnQueue("notifications").Queue(client.Context(), deployFinished{Version: "v2"}, team...)
		if err != nil {
			t.Fatal(err)
		}
		if len(emails.emails) != 0 || len(chat.posts) != 0 {
			t.Fatal("Queue sent the notification at once")
		}
		type jobRow struct {
			Queue   string
			Payload string
		}
		rows, err := db.Table("apptest_jobs").On(conn).OrderBy("id").Get[jobRow](t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 4 {
			t.Fatalf("Queue pushed %d jobs, want one for each of 2 notifiables on 2 channels", len(rows))
		}
		for _, row := range rows {
			if row.Queue != "notifications" {
				t.Errorf("a job went to the %q queue, want notifications", row.Queue)
			}
			for _, plain := range []string{"v2 deployed", "taylor@laravel.com", `"ops"`} {
				if strings.Contains(row.Payload, plain) {
					t.Errorf("a job's payload holds %q in plain text: %s", plain, row.Payload)
				}
			}
		}
		if !strings.Contains(rows[1].Payload, `"channel":"chat"`) {
			t.Errorf("the chat job doesn't name its channel: %s", rows[1].Payload)
		}

		client.Command("queue:work --stop-when-empty --queue notifications").AssertSuccessful()
		slices.Sort(chat.posts)
		if want := []string{"ops: v2 deployed for Taylor", "web: v2 deployed for Abigail"}; !slices.Equal(chat.posts, want) {
			t.Errorf("the worker posted %q, want %q", chat.posts, want)
		}
		if len(emails.emails) != 2 || !slices.ContainsFunc(emails.emails, func(e *mail.Email) bool { return e.HasTo("abigail@laravel.com") && e.Text == "Hi Abigail" }) {
			t.Errorf("the worker sent %d emails, want one to each member", len(emails.emails))
		}
		client.AssertDatabaseCount("apptest_jobs", 0)
	})
}

// pagedMember also receives text messages.
type pagedMember struct {
	member
	Phone string
}

func (m pagedMember) SMSNumber() string { return m.Phone }

type outage struct{}

func (outage) Messages(pagedMember) (notification.Messages, error) {
	return notification.Messages{
		Mail:     mail.Message{Subject: "The site is down", Text: "We're on it"},
		Channels: []any{sms.Text{Body: "The site is down"}, chatPost{Text: "The site is down"}},
	}, nil
}

func TestEachChannelsQueuedMessagesGoToItsQueueUnlessTheNotificationNamesOne(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		cfg.Mail.Queue, cfg.SMS.Queue = "mail", "texts"
		options := queueOptions(cfg)
		options.NotificationChannels = []notification.Channel{(&chatService{}).channel().OnQueue("chat")}
		client := laraveltest.New(t, options)
		oncall := pagedMember{member: team[0], Phone: "+15555550123"}

		queues := func() []string {
			queues, err := db.Table("apptest_jobs").On(conn).OrderBy("id").Pluck[string](t.Context(), "queue")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Table("apptest_jobs").On(conn).Delete(t.Context()); err != nil {
				t.Fatal(err)
			}

			return queues
		}

		if err := notification.Queue(client.Context(), outage{}, oncall); err != nil {
			t.Fatal(err)
		}
		if got, want := queues(), []string{"mail", "texts", "chat"}; !slices.Equal(got, want) {
			t.Errorf("the email, text, and chat jobs went to %q, want %q", got, want)
		}

		if err := notification.OnQueue("urgent").Queue(client.Context(), outage{}, oncall); err != nil {
			t.Fatal(err)
		}
		if got, want := queues(), []string{"urgent", "urgent", "urgent"}; !slices.Equal(got, want) {
			t.Errorf("with OnQueue, the jobs went to %q, want %q", got, want)
		}
	})
}

func TestAQueuedNotificationFailsForGoodOnlyWhenTheChannelSaysSo(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		for _, permanent := range []bool{true, false} {
			useQueueTables(t, cfg, conn)
			chat := &chatService{err: chatRejected{permanent: permanent}}
			client := queuedNotificationClient(t, cfg, &outbox{}, chat)

			if err := notification.Queue(client.Context(), deployFinished{Version: "v2"}, team[0]); err != nil {
				t.Fatal(err)
			}
			client.Command("queue:work --stop-when-empty").AssertSuccessful()

			assertFailedForGood(client, permanent)
		}
	})
}

func TestTheNotificationFakeRecordsQueuedNotifications(t *testing.T) {
	chat := &chatService{}
	options := laravel.Options{Config: laraveltest.Config(), NotificationChannels: []notification.Channel{chat.channel()}}
	options.Commands = []laravel.Command{dispatchCommand(func(ctx context.Context) error {
		return notification.Send(ctx, deployFinished{Version: "v3"}, team[1])
	})}
	client := laraveltest.New(t, options)
	fake := notificationtest.New(client)

	if err := notification.Delay(time.Minute).Queue(client.Context(), deployFinished{Version: "v2"}, team[0]); err != nil {
		t.Fatal(err)
	}
	client.Command("dispatch:check").AssertSuccessful()

	fake.AssertSentTo(team[0], func(sent notificationtest.Sent[deployFinished]) bool {
		return sent.Queued && sent.Notification.Version == "v2" && sent.Mail.Subject == "Deployed v2"
	})
	fake.AssertSentTo(team[1], func(sent notificationtest.Sent[deployFinished]) bool {
		return !sent.Queued && sent.Notification.Version == "v3"
	})
	if len(chat.posts) != 0 {
		t.Errorf("the fake let the chat channel post %q", chat.posts)
	}
}

func TestTheFakesRecordWhatATransactionQueuesOnlyOnceItCommits(t *testing.T) {
	chat := &chatService{}
	options := laravel.Options{
		Config:               laraveltest.Config(),
		Drivers:              []db.Driver{sqlite.Driver},
		NotificationChannels: []notification.Channel{chat.channel()},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options)
	emails := mailtest.New(client)
	broadcasts := broadcasttest.New(client)
	notifications := notificationtest.New(client)
	queueAll := func(ctx context.Context, version string) error {
		if err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Queue(ctx, orderShipped{Order: 42}); err != nil {
			return err
		}
		if err := broadcast.Send(ctx, broadcast.Private("deploys"), "deploy.finished", map[string]string{"version": version}); err != nil {
			return err
		}

		return notification.Queue(ctx, deployFinished{Version: version}, team[0])
	}

	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		if err := queueAll(ctx, "v1"); err != nil {
			return err
		}

		return errors.New("the deploy failed")
	})
	if err == nil {
		t.Fatal("the transaction committed, want it rolled back")
	}
	emails.AssertQueuedTimes[orderShipped](0)
	broadcasts.AssertNothingBroadcasted()
	notifications.AssertNothingSent()

	err = db.Transaction(client.Context(), func(ctx context.Context) error {
		return queueAll(ctx, "v2")
	})
	if err != nil {
		t.Fatal(err)
	}
	emails.AssertQueuedTimes[orderShipped](1)
	if got := len(broadcasts.Named("deploy.finished")); got != 1 {
		t.Errorf("the fake recorded %d broadcasts after the commit, want 1", got)
	}
	notifications.AssertSentTo(team[0], func(sent notificationtest.Sent[deployFinished]) bool {
		return sent.Queued && sent.Notification.Version == "v2"
	})
}
