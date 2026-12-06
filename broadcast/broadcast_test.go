package broadcast_test

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/broadcast"
	"go.laravel.com/web"
)

type OrderShipped struct {
	OrderID        int64  `json:"order_id"`
	TrackingNumber string `json:"tracking_number"`
	InternalNote   string `json:"-"`
}

func (e OrderShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID)), broadcast.Public("shipping")}
}

// published is an event as a Reverb server received it.
type published struct {
	Name     string   `json:"name"`
	Channels []string `json:"channels"`
	Data     string   `json:"data"`
	SocketID string   `json:"socket_id"`
}

// reverb starts a server that checks each request's signature as the Pusher
// HTTP API describes it, and records the events it accepts.
func reverb(t *testing.T, status int) (*broadcast.Reverb, func() []published) {
	t.Helper()
	settings := &broadcast.Reverb{AppID: "app", Key: "key", Secret: "secret"}
	var mu sync.Mutex
	var events []published

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		query := r.URL.Query()
		digest := md5.Sum(body)
		if r.Method != http.MethodPost || r.URL.Path != "/apps/app/events" || query.Get("body_md5") != hex.EncodeToString(digest[:]) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		signature := query.Get("auth_signature")
		query.Del("auth_signature")
		var pairs []string
		for _, key := range slices.Sorted(maps.Keys(query)) {
			pairs = append(pairs, key+"="+query.Get(key))
		}
		mac := hmac.New(sha256.New, []byte(settings.Secret))
		mac.Write([]byte("POST\n/apps/app/events\n" + strings.Join(pairs, "&")))
		if query.Get("auth_key") != "key" || !hmac.Equal([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}

		var event published
		if err := json.Unmarshal(body, &event); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	settings.URL = server.URL

	return settings, func() []published {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(events)
	}
}

func broadcaster(connection broadcast.Connection) *broadcast.Broadcaster {
	return broadcast.New(broadcast.Options{Default: "reverb", Connections: map[string]broadcast.Connection{"reverb": connection}})
}

func TestAnEventPublishesItsJSONToItsChannels(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)

	err := broadcaster(settings).Event(t.Context(), OrderShipped{OrderID: 42, TrackingNumber: "TRACK-123", InternalNote: "Packed by warehouse B"})
	if err != nil {
		t.Fatal(err)
	}

	want := []published{{Name: "OrderShipped", Channels: []string{"private-orders.42", "shipping"}, Data: `{"order_id":42,"tracking_number":"TRACK-123"}`}}
	if diff := cmp.Diff(want, events()); diff != "" {
		t.Errorf("Reverb received (-want +got):\n%s", diff)
	}
}

type ExportProgress struct {
	ExportID int
	Percent  int
	Silent   bool
}

func (e *ExportProgress) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("exports.%d", e.ExportID))}
}

func (e *ExportProgress) BroadcastAs() string { return "export.progress" }
func (e *ExportProgress) BroadcastWith() any  { return map[string]int{"percent": e.Percent} }
func (e *ExportProgress) BroadcastWhen() bool { return !e.Silent }
func (e *ExportProgress) BroadcastVia() string {
	return "second"
}

func TestAnEventsMethodsNameShapeSkipAndRouteItsBroadcast(t *testing.T) {
	first, firstEvents := reverb(t, http.StatusOK)
	second, secondEvents := reverb(t, http.StatusOK)
	b := broadcast.New(broadcast.Options{Default: "first", Connections: map[string]broadcast.Connection{"first": first, "second": second}})

	if err := b.Event(t.Context(), &ExportProgress{ExportID: 7, Percent: 75}); err != nil {
		t.Fatal(err)
	}
	if err := b.Event(t.Context(), &ExportProgress{ExportID: 7, Percent: 80, Silent: true}); err != nil {
		t.Fatal(err)
	}

	want := []published{{Name: "export.progress", Channels: []string{"private-exports.7"}, Data: `{"percent":75}`}}
	if diff := cmp.Diff(want, secondEvents()); diff != "" {
		t.Errorf("the second connection received (-want +got):\n%s", diff)
	}
	if got := firstEvents(); len(got) > 0 {
		t.Errorf("the default connection received %v", got)
	}
}

func TestSendPublishesAMessageThatIsntAnEvent(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)
	ctx := broadcast.ExceptSocket(t.Context(), "123.456")

	if err := broadcaster(settings).Send(ctx, broadcast.Presence("teams.7"), "typing", map[string]string{"name": "Taylor"}); err != nil {
		t.Fatal(err)
	}

	want := []published{{Name: "typing", Channels: []string{"presence-teams.7"}, Data: `{"name":"Taylor"}`, SocketID: "123.456"}}
	if diff := cmp.Diff(want, events()); diff != "" {
		t.Errorf("Reverb received (-want +got):\n%s", diff)
	}
}

type Announcement struct {
	Channels []broadcast.Channel `json:"-"`
}

func (e Announcement) BroadcastOn() []broadcast.Channel { return e.Channels }

func TestMoreThanAHundredChannelsPublishInSeveralRequests(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)
	var channels []broadcast.Channel
	for i := range 150 {
		channels = append(channels, broadcast.Public(fmt.Sprintf("room.%d", i)))
	}

	if err := broadcaster(settings).Event(t.Context(), Announcement{Channels: channels}); err != nil {
		t.Fatal(err)
	}

	got := events()
	if len(got) != 2 || len(got[0].Channels) != 100 || len(got[1].Channels) != 50 || got[1].Channels[49] != "room.149" {
		t.Errorf("Reverb received %d requests, with %v", len(got), got)
	}
}

func TestAnEventWithoutChannelsIsntPublished(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)

	if err := broadcaster(settings).Event(t.Context(), Announcement{}); err != nil {
		t.Fatal(err)
	}

	if got := events(); len(got) > 0 {
		t.Errorf("Reverb received %v", got)
	}
}

func TestInvalidBroadcastsFailBeforeTheyArePublished(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)
	b := broadcaster(settings)
	ctx := t.Context()

	tests := []struct {
		name   string
		err    error
		status int
	}{
		{"a channel with a space", b.Send(ctx, broadcast.Private("orders 42"), "OrderShipped", map[string]any{}), http.StatusInternalServerError},
		{"an empty channel", b.Send(ctx, broadcast.Public(""), "OrderShipped", map[string]any{}), http.StatusInternalServerError},
		{"a channel over 200 bytes with its prefix", b.Send(ctx, broadcast.Presence(strings.Repeat("a", 192)), "OrderShipped", map[string]any{}), http.StatusInternalServerError},
		{"a reserved event name", b.Send(ctx, broadcast.Public("orders"), "pusher:subscribe", map[string]any{}), http.StatusInternalServerError},
		{"a payload that isn't an object", b.Send(ctx, broadcast.Public("orders"), "OrderShipped", []int{1}), http.StatusInternalServerError},
		{"a socket that isn't digits.digits", b.Send(broadcast.ExceptSocket(ctx, "123.abc"), broadcast.Public("orders"), "OrderShipped", map[string]any{}), http.StatusBadRequest},
		{"a connection that isn't configured", b.Via("pusher").Send(ctx, broadcast.Public("orders"), "OrderShipped", map[string]any{}), http.StatusInternalServerError},
	}
	for _, test := range tests {
		if test.err == nil {
			t.Errorf("%s was published", test.name)
		} else if status := web.StatusOf(test.err); status != test.status {
			t.Errorf("%s fails with a %d, want %d: %v", test.name, status, test.status, test.err)
		}
	}

	if broadcast.Presence(strings.Repeat("a", 191)).Validate() != nil {
		t.Error("a channel of 200 bytes with its prefix is invalid")
	}
	if got := events(); len(got) > 0 {
		t.Errorf("Reverb received %v", got)
	}
}

func TestATransportErrorDoesntShowTheSignedURL(t *testing.T) {
	settings := &broadcast.Reverb{AppID: "app", Key: "key", Secret: "secret", URL: "http://127.0.0.1:1"}

	err := broadcaster(settings).Send(t.Context(), broadcast.Public("orders"), "OrderShipped", map[string]any{})

	if err == nil || strings.Contains(err.Error(), "auth_signature") || strings.Contains(err.Error(), "auth_key") {
		t.Fatalf("the error is %v, want one without the signed URL", err)
	}
}

func TestReverbSettingsAreValidated(t *testing.T) {
	valid := broadcast.Reverb{AppID: "my-app_1", Key: "key", Secret: "secret", URL: "https://ws.example.com:443/"}
	if err := valid.Validate(); err != nil {
		t.Errorf("valid settings fail: %v", err)
	}

	for name, change := range map[string]func(r *broadcast.Reverb){
		"an app ID with a slash": func(r *broadcast.Reverb) { r.AppID = "my/app" },
		"no secret":              func(r *broadcast.Reverb) { r.Secret = "" },
		"a URL with a path":      func(r *broadcast.Reverb) { r.URL = "http://localhost:8080/reverb" },
		"a URL that isn't HTTP":  func(r *broadcast.Reverb) { r.URL = "ws://localhost:8080" },
		"a URL with a password":  func(r *broadcast.Reverb) { r.URL = "http://user:pass@localhost:8080" },
	} {
		settings := valid
		change(&settings)
		if settings.Validate() == nil {
			t.Errorf("settings with %s are valid", name)
		}
	}
}

func TestToOthersLeavesOutTheRequestsSocket(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)
	b := broadcaster(settings)
	ctx := broadcast.WithRequestSocket(context.Background(), "111.222")

	if err := b.Send(ctx, broadcast.Public("orders"), "everyone", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(broadcast.ToOthers(ctx), broadcast.Public("orders"), "others", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(broadcast.ToOthers(context.Background()), broadcast.Public("orders"), "no socket", map[string]any{}); err != nil {
		t.Fatal(err)
	}

	sockets := map[string]string{}
	for _, event := range events() {
		sockets[event.Name] = event.SocketID
	}
	if want := map[string]string{"everyone": "", "others": "111.222", "no socket": ""}; !cmp.Equal(want, sockets) {
		t.Errorf("the sockets left out were %v, want %v", sockets, want)
	}
}

func TestTheLogConnectionLogsWhatItWouldPublish(t *testing.T) {
	var out strings.Builder
	b := broadcast.New(broadcast.Options{Default: "log", Connections: map[string]broadcast.Connection{"log": broadcast.Log{Logger: slog.New(slog.NewTextHandler(&out, nil))}}})

	if err := b.Event(broadcast.ExceptSocket(t.Context(), "1.2"), OrderShipped{OrderID: 42}); err != nil {
		t.Fatal(err)
	}

	want := `level=INFO msg="broadcasting event" event=OrderShipped channels="private-orders.42, shipping" payload="{\"order_id\":42,\"tracking_number\":\"\"}" socket_id=1.2`
	if got := out.String(); !strings.Contains(got, want) {
		t.Errorf("the log is %s, want %s", got, want)
	}
}

func TestAMessageSurvivesJSON(t *testing.T) {
	message := broadcast.Message{
		Event:      OrderShipped{OrderID: 42},
		Name:       "OrderShipped",
		Channels:   []broadcast.Channel{broadcast.Private("orders.42"), broadcast.Presence("teams.7"), broadcast.Public("shipping")},
		Data:       []byte(`{"order_id":42}`),
		Socket:     "111.222",
		Connection: "reverb",
	}

	encoded, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"OrderShipped","channels":["private-orders.42","presence-teams.7","shipping"],"data":{"order_id":42},"socket":"111.222","connection":"reverb"}`
	if string(encoded) != want {
		t.Errorf("the message encodes as %s, want %s", encoded, want)
	}

	var decoded broadcast.Message
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	message.Event = nil
	if diff := cmp.Diff(message, decoded, cmp.AllowUnexported(broadcast.Channel{})); diff != "" {
		t.Errorf("the decoded message differs (-want +got):\n%s", diff)
	}

	if err := json.Unmarshal([]byte(`{"channels":["private-orders 42"]}`), &decoded); err == nil {
		t.Error("a message with an invalid channel decodes")
	}
}

type OrderUpdated struct {
	OrderID int64  `json:"order_id"`
	Props   any    `json:"-"`
	Extra   string `json:"__inertia,omitzero"`
}

func (e OrderUpdated) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.OrderID))}
}

func (e OrderUpdated) BroadcastProps() any { return e.Props }

func TestAnEventsInertiaPropsJoinItsPayload(t *testing.T) {
	settings, events := reverb(t, http.StatusOK)
	b := broadcaster(settings)
	status := map[string]any{"order": map[string]any{"status": "shipped"}, "order.total": 99}

	for _, e := range []OrderUpdated{{OrderID: 42, Props: status}, {OrderID: 7, Props: map[string]any{}}, {OrderID: 8}} {
		if err := b.Event(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for name, e := range map[string]OrderUpdated{
		"props that aren't an object":      {OrderID: 1, Props: []string{"shipped"}},
		"a payload with its own __inertia": {OrderID: 1, Props: status, Extra: "mine"},
	} {
		if err := b.Event(t.Context(), e); err == nil || !strings.Contains(err.Error(), "Inertia") {
			t.Errorf("an event with %s broadcasts, or fails with %v", name, err)
		}
	}

	want := []published{
		{Name: "OrderUpdated", Channels: []string{"private-orders.42"}, Data: `{"order_id":42,"__inertia":{"props":{"order":{"status":"shipped"},"order.total":99}}}`},
		{Name: "OrderUpdated", Channels: []string{"private-orders.7"}, Data: `{"order_id":7}`},
		{Name: "OrderUpdated", Channels: []string{"private-orders.8"}, Data: `{"order_id":8}`},
	}
	if diff := cmp.Diff(want, events()); diff != "" {
		t.Errorf("Reverb received (-want +got):\n%s", diff)
	}
}
