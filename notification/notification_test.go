package notification_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/mail"
	"go.laravel.com/notification"
)

type user struct {
	name, email, room string
}

func (u *user) MailAddress() mail.Address {
	if u.email == "" {
		return mail.Address{}
	}

	return mail.Address{Name: u.name, Email: u.email}
}

func (u *user) ChatRoom() string {
	return u.room
}

type chatMessage struct {
	Text string
}

func (m chatMessage) Validate() error {
	if len(m.Text) > 20 {
		return errors.New("a chat message holds at most 20 characters")
	}

	return nil
}

type receivesChat interface {
	ChatRoom() string
}

type delivered struct {
	channel, to, text string
}

// outbox records what each channel delivered, in order.
type outbox struct {
	delivered []delivered
	fail      string
}

func (o *outbox) Send(_ context.Context, email *mail.Email) error {
	o.delivered = append(o.delivered, delivered{"mail", email.To[0].Email, email.Subject})

	return nil
}

func (o *outbox) notifier(t *testing.T) *notification.Notifier {
	t.Helper()

	mailer, err := mail.New(mail.Options{Transports: map[string]mail.Transport{"log": o}})
	if err != nil {
		t.Fatal(err)
	}
	chat := notification.NewChannel("chat", receivesChat.ChatRoom, func(_ context.Context, room string, message chatMessage) error {
		if room == o.fail {
			return errors.New("the chat service is down")
		}
		o.delivered = append(o.delivered, delivered{"chat", room, message.Text})

		return nil
	})

	notifier, err := notification.New(notification.Options{Mailer: mailer, Channels: []notification.Channel{chat}})
	if err != nil {
		t.Fatal(err)
	}

	return notifier
}

type invoicePaid struct {
	id int
}

func (n invoicePaid) Messages(u *user) (notification.Messages, error) {
	if u.name == "" {
		return notification.Messages{}, errors.New("the user has no name")
	}

	return notification.Messages{
		Mail:     mail.Message{Subject: fmt.Sprintf("Invoice #%d is paid", n.id), Text: "Thanks."},
		Channels: []any{chatMessage{Text: fmt.Sprintf("#%d paid by %s", n.id, u.name)}},
	}, nil
}

func TestSendDeliversEachChannelToEachNotifiable(t *testing.T) {
	var out outbox
	taylor := &user{name: "Taylor", email: "taylor@laravel.com", room: "general"}
	abigail := &user{name: "Abigail", email: "abigail@laravel.com", room: "billing"}

	if err := out.notifier(t).Send(t.Context(), invoicePaid{id: 7}, taylor, abigail); err != nil {
		t.Fatal(err)
	}

	want := []delivered{
		{"mail", "taylor@laravel.com", "Invoice #7 is paid"},
		{"chat", "general", "#7 paid by Taylor"},
		{"mail", "abigail@laravel.com", "Invoice #7 is paid"},
		{"chat", "billing", "#7 paid by Abigail"},
	}
	if diff := cmp.Diff(want, out.delivered, cmp.AllowUnexported(delivered{})); diff != "" {
		t.Errorf("delivered (-want +got):\n%s", diff)
	}
}

func TestSendSkipsChannelsTheNotifiableHasNoRouteFor(t *testing.T) {
	var out outbox
	noEmail := &user{name: "Taylor", room: "general"}
	noRoom := &user{name: "Abigail", email: "abigail@laravel.com"}

	if err := out.notifier(t).Send(t.Context(), invoicePaid{id: 7}, noEmail, noRoom); err != nil {
		t.Fatal(err)
	}

	want := []delivered{
		{"chat", "general", "#7 paid by Taylor"},
		{"mail", "abigail@laravel.com", "Invoice #7 is paid"},
	}
	if diff := cmp.Diff(want, out.delivered, cmp.AllowUnexported(delivered{})); diff != "" {
		t.Errorf("delivered (-want +got):\n%s", diff)
	}
}

func TestSendBuildsEveryMessageBeforeSendingAny(t *testing.T) {
	tests := map[string]*user{
		"a notifiable's Messages fails":          {email: "nameless@laravel.com"},
		"a package channel's message is invalid": {name: "Someone with a long name", room: "general"},
		"an email's address is invalid":          {name: "Abigail", email: "abigail at laravel.com"},
	}
	for name, second := range tests {
		t.Run(name, func(t *testing.T) {
			var out outbox
			first := &user{name: "Taylor", email: "taylor@laravel.com", room: "general"}
			err := out.notifier(t).Send(t.Context(), invoicePaid{id: 7}, first, second)
			if err == nil {
				t.Fatal("Send succeeded, want an error")
			}
			if len(out.delivered) > 0 {
				t.Errorf("delivered %v before the error, want nothing", out.delivered)
			}
		})
	}
}

func TestAProviderFailureStopsTheSendAndKeepsWhatWasSent(t *testing.T) {
	out := outbox{fail: "billing"}
	taylor := &user{name: "Taylor", email: "taylor@laravel.com", room: "general"}
	abigail := &user{name: "Abigail", email: "abigail@laravel.com", room: "billing"}
	nuno := &user{name: "Nuno", email: "nuno@laravel.com", room: "design"}

	err := out.notifier(t).Send(t.Context(), invoicePaid{id: 7}, taylor, abigail, nuno)
	if err == nil || !strings.Contains(err.Error(), "the chat service is down") {
		t.Fatalf("the error is %v, want the chat service's", err)
	}

	want := []delivered{
		{"mail", "taylor@laravel.com", "Invoice #7 is paid"},
		{"chat", "general", "#7 paid by Taylor"},
		{"mail", "abigail@laravel.com", "Invoice #7 is paid"},
	}
	if diff := cmp.Diff(want, out.delivered, cmp.AllowUnexported(delivered{})); diff != "" {
		t.Errorf("delivered (-want +got):\n%s", diff)
	}
}

type deployed struct{}

func (deployed) Messages(notification.Routes) (notification.Messages, error) {
	return notification.Messages{
		Mail:     mail.Message{Subject: "Deployed", Text: "Deployed."},
		Channels: []any{chatMessage{Text: "Deployed"}},
	}, nil
}

func TestRoutesSendOnDemandToTheChannelsTheyName(t *testing.T) {
	var out outbox
	ops := notification.Routes{"mail": mail.Address{Email: "ops@laravel.com"}}

	if err := out.notifier(t).Send(t.Context(), deployed{}, ops); err != nil {
		t.Fatal(err)
	}

	want := []delivered{{"mail", "ops@laravel.com", "Deployed"}}
	if diff := cmp.Diff(want, out.delivered, cmp.AllowUnexported(delivered{})); diff != "" {
		t.Errorf("delivered (-want +got):\n%s", diff)
	}
}

func TestNewRejectsChannelsThatShareANameOrMessageType(t *testing.T) {
	send := func(context.Context, string, chatMessage) error { return nil }
	sendOther := func(context.Context, string, string) error { return nil }

	_, err := notification.New(notification.Options{Channels: []notification.Channel{
		notification.NewChannel("chat", receivesChat.ChatRoom, send),
		notification.NewChannel("chat", receivesChat.ChatRoom, sendOther),
		notification.NewChannel("other-chat", receivesChat.ChatRoom, send),
		notification.NewChannel("mail", receivesChat.ChatRoom, sendOther),
	}})

	for _, want := range []string{`two channels are named "chat"`, `"chat" and "other-chat" both send`, `two channels are named "mail"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the error is %v, want it to contain %s", err, want)
		}
	}
}

type pager struct{}

func (pager) Messages(*user) (notification.Messages, error) {
	return notification.Messages{Channels: []any{struct{ Page string }{"up"}}}, nil
}

func TestAMessageNoChannelSendsPanicsWithTheFix(t *testing.T) {
	var out outbox
	defer func() {
		if message := fmt.Sprint(recover()); !strings.Contains(message, "no channel sends struct { Page string }") {
			t.Errorf("the panic is %q, want one that names the message type", message)
		}
	}()

	_ = out.notifier(t).Send(t.Context(), pager{}, &user{name: "Taylor"})
}

func TestAQueuedMessageForAChannelThatIsGoneFails(t *testing.T) {
	notifier, err := notification.New(notification.Options{})
	if err != nil {
		t.Fatal(err)
	}

	err = notifier.Deliver(t.Context(), "chat", []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), `there's no channel named "chat"`) {
		t.Errorf("Deliver returned %v, want an error that names the channel", err)
	}
}

func TestSendAllSendsToEachElementOfAValueSlice(t *testing.T) {
	var out outbox
	users := []user{
		{name: "Taylor", email: "taylor@laravel.com"},
		{name: "Abigail", email: "abigail@laravel.com"},
	}

	if err := out.notifier(t).SendAll(t.Context(), invoicePaid{id: 42}, users); err != nil {
		t.Fatal(err)
	}

	want := []delivered{
		{"mail", "taylor@laravel.com", "Invoice #42 is paid"},
		{"mail", "abigail@laravel.com", "Invoice #42 is paid"},
	}
	if diff := cmp.Diff(want, out.delivered, cmp.AllowUnexported(delivered{})); diff != "" {
		t.Errorf("delivered (-want +got):\n%s", diff)
	}
}
