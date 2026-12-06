package reverb

// The server end to end: browsers on real WebSocket connections, and the
// application through the signed HTTP API.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/broadcast"
	"go.laravel.com/config"
)

const secret = "secret"

type testServer struct {
	t      *testing.T
	addr   string
	prefix string
	// tls is the client configuration for a server that speaks TLS.
	tls *tls.Config
}

// start serves one application, app with key key and secret secret, which
// configure may change.
func start(t *testing.T, configure func(*config.ReverbApp)) *testServer {
	app := config.NewReverbApp("app", "key", secret)
	if configure != nil {
		configure(&app)
	}

	return serve(t, config.Reverb{MaxRequestSize: 10_000, Apps: []config.ReverbApp{app}}, nil, Log{})
}

func serve(t *testing.T, settings config.Reverb, tlsConfig *tls.Config, log Log) *testServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	return serveOn(t, listener, settings, tlsConfig, log)
}

func serveOn(t *testing.T, listener net.Listener, settings config.Reverb, tlsConfig *tls.Config, log Log) *testServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, listener, settings, tlsConfig, log) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("Serve returned %v", err)
		}
	})

	prefix := strings.Trim(settings.Path, "/")
	if prefix != "" {
		prefix = "/" + prefix
	}

	return &testServer{t: t, addr: listener.Addr().String(), prefix: prefix}
}

// signedQuery returns the auth_* query of a signed API request, as Pusher's
// clients send it.
func signedQuery(method, path string, body []byte, timestamp int64) url.Values {
	path, extra, _ := strings.Cut(path, "?")
	query, _ := url.ParseQuery(extra)
	query.Set("auth_key", "key")
	query.Set("auth_timestamp", strconv.FormatInt(timestamp, 10))
	query.Set("auth_version", "1.0")
	if len(body) > 0 {
		sum := md5.Sum(body)
		query.Set("body_md5", hex.EncodeToString(sum[:]))
	}
	canonical, _ := url.QueryUnescape(query.Encode())
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(method + "\n" + path + "\n" + canonical))
	query.Set("auth_signature", hex.EncodeToString(mac.Sum(nil)))

	return query
}

// request sends a signed API request, and returns the response's status and
// its body decoded from JSON.
func (s *testServer) request(method, path string, body any) (int, any) {
	s.t.Helper()
	var encoded []byte
	if body != nil {
		encoded, _ = json.Marshal(body)
	}
	query := signedQuery(method, path, encoded, time.Now().Unix())
	path, _, _ = strings.Cut(path, "?")

	return s.raw(method, s.prefix+path+"?"+query.Encode(), encoded)
}

func (s *testServer) raw(method, target string, body []byte) (int, any) {
	s.t.Helper()
	req, err := http.NewRequest(method, "http://"+s.addr+target, bytes.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(res.Body)
	var decoded any
	if json.Unmarshal(answer, &decoded) != nil {
		decoded = strings.TrimSpace(string(answer))
	}

	return res.StatusCode, decoded
}

func (s *testServer) publish(event any) (int, any) {
	return s.request(http.MethodPost, "/apps/app/events", event)
}

type browser struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
	id   string
}

// dial opens a WebSocket at path, and returns the browser and the handshake's
// response.
func (s *testServer) dial(path string, header http.Header) (*browser, *http.Response) {
	s.t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		s.t.Fatal(err)
	}
	if s.tls != nil {
		conn = tls.Client(conn, s.tls)
	}
	s.t.Cleanup(func() { conn.Close() })

	key := make([]byte, 16)
	rand.Read(key)
	req, _ := http.NewRequest(http.MethodGet, "http://"+s.addr+s.prefix+path, nil)
	req.Header = header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(key))
	if err := req.Write(conn); err != nil {
		s.t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, req)
	if err != nil {
		s.t.Fatal(err)
	}

	return &browser{t: s.t, conn: conn, r: r}, res
}

func (s *testServer) connect(key string) *browser {
	s.t.Helper()
	b, res := s.dial("/app/"+key+"?protocol=7&client=js&version=8.4.0", nil)
	if res.StatusCode != http.StatusSwitchingProtocols {
		s.t.Fatalf("the handshake answered %d, want 101", res.StatusCode)
	}

	return b
}

// browser returns a browser whose connection is established, with its socket
// ID.
func (s *testServer) browser() *browser {
	s.t.Helper()
	b := s.connect("key")
	established := b.receive()
	if established["event"] != "pusher:connection_established" {
		s.t.Fatalf("the first message is %v, want pusher:connection_established", established)
	}
	b.id = established["data"].(map[string]any)["socket_id"].(string)

	return b
}

// writeFrame sends a frame masked with a random key, as browsers do.
func (b *browser) writeFrame(fin bool, opcode byte, payload []byte) {
	b.t.Helper()
	header := []byte{opcode, 0x80}
	if fin {
		header[0] |= 0x80
	}
	switch {
	case len(payload) <= 125:
		header[1] |= byte(len(payload))
	case len(payload) <= 0xFFFF:
		header[1] |= 126
		header = binary.BigEndian.AppendUint16(header, uint16(len(payload)))
	default:
		header[1] |= 127
		header = binary.BigEndian.AppendUint64(header, uint64(len(payload)))
	}
	mask := make([]byte, 4)
	rand.Read(mask)
	masked := slices.Clone(payload)
	for i := range masked {
		masked[i] ^= mask[i%4]
	}
	if _, err := b.conn.Write(slices.Concat(header, mask, masked)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *browser) send(message any) {
	b.t.Helper()
	encoded, err := json.Marshal(message)
	if err != nil {
		b.t.Fatal(err)
	}
	b.writeFrame(true, opText, encoded)
}

// readFrame reads the next frame the server sends, within wait.
func (b *browser) readFrame(wait time.Duration) (byte, []byte, error) {
	_ = b.conn.SetReadDeadline(time.Now().Add(wait))
	header := make([]byte, 2)
	if _, err := io.ReadFull(b.r, header); err != nil {
		return 0, nil, err
	}
	if header[1]&0x80 != 0 {
		b.t.Fatal("the server masked a frame")
	}
	length := uint64(header[1] & 0x7F)
	switch length {
	case 126:
		ext := make([]byte, 2)
		io.ReadFull(b.r, ext)
		length = uint64(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		io.ReadFull(b.r, ext)
		length = binary.BigEndian.Uint64(ext)
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(b.r, payload); err != nil {
		return 0, nil, err
	}

	return header[0] & 0x0F, payload, nil
}

// receive returns the next message, with its data decoded when it's a JSON
// string, as pusher-js reads it.
func (b *browser) receive() map[string]any {
	b.t.Helper()
	opcode, payload, err := b.readFrame(5 * time.Second)
	if err != nil {
		b.t.Fatalf("expected a message within five seconds: %v", err)
	}
	if opcode != opText {
		b.t.Fatalf("expected a text message, got opcode %d: %q", opcode, payload)
	}

	return decode(b.t, payload)
}

func decode(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var message map[string]any
	if err := json.Unmarshal(payload, &message); err != nil {
		t.Fatalf("the server sent %q, which isn't a JSON object: %v", payload, err)
	}
	if data, ok := message["data"].(string); ok {
		var decoded any
		if json.Unmarshal([]byte(data), &decoded) == nil {
			message["data"] = decoded
		}
	}

	return message
}

func (b *browser) receivesNothing() {
	b.t.Helper()
	if opcode, payload, err := b.readFrame(200 * time.Millisecond); err == nil {
		b.t.Fatalf("expected no message, got opcode %d: %s", opcode, payload)
	}
}

// closes waits for the server's close frame, then for the connection to
// end, and returns the frame's status code, or 0 when it has none.
func (b *browser) closes() uint16 {
	b.t.Helper()
	opcode, payload, err := b.readFrame(5 * time.Second)
	if err != nil || opcode != opClose {
		b.t.Fatalf("expected a close frame, got opcode %d %q: %v", opcode, payload, err)
	}
	if _, _, err := b.readFrame(5 * time.Second); !errors.Is(err, io.EOF) {
		b.t.Fatalf("expected the server to end the connection, got %v", err)
	}
	if len(payload) < 2 {
		return 0
	}

	return binary.BigEndian.Uint16(payload)
}

func (b *browser) auth(channel, channelData string) string {
	message := b.id + ":" + channel
	if channelData != "" {
		message += ":" + channelData
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))

	return "key:" + hex.EncodeToString(mac.Sum(nil))
}

// subscribe subscribes to channel, signing the subscription when the
// channel's private, and returns the server's answer.
func (b *browser) subscribe(channel string, member any) map[string]any {
	b.t.Helper()
	data := map[string]any{"channel": channel}
	var channelData string
	if member != nil {
		encoded, _ := json.Marshal(member)
		channelData = string(encoded)
		data["channel_data"] = channelData
	}
	if kindOf(channel) != kindPublic {
		data["auth"] = b.auth(channel, channelData)
	}
	b.send(map[string]any{"event": "pusher:subscribe", "data": data})

	return b.receive()
}

// equalJSON fails the test unless got, decoded JSON, equals the JSON want.
func equalJSON(t *testing.T, got any, want string) {
	t.Helper()
	var expected any
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(expected, normalize(got)); diff != "" {
		t.Errorf("mismatch (-want +got):\n%s", diff)
	}
}

// normalize turns maps decoded as map[string]any into plain values that
// compare with cmp.
func normalize(v any) any {
	encoded, _ := json.Marshal(v)
	var plain any
	_ = json.Unmarshal(encoded, &plain)

	return plain
}

func TestPublishesEventsToSubscribersExceptTheSender(t *testing.T) {
	server := start(t, nil)
	sender, other := server.browser(), server.browser()
	for _, b := range []*browser{sender, other} {
		equalJSON(t, b.subscribe("orders", nil), `{"event":"pusher_internal:subscription_succeeded","channel":"orders","data":{}}`)
	}

	status, body := server.publish(map[string]any{
		"name":      "OrderShipped",
		"channels":  []string{"orders", "nobody-listens"},
		"data":      `{"order_id":42}`,
		"socket_id": sender.id,
		"info":      "subscription_count",
	})
	if status != http.StatusOK {
		t.Fatalf("publishing answered %d: %v", status, body)
	}
	equalJSON(t, body, `{"channels":{"orders":{"subscription_count":2},"nobody-listens":{}}}`)
	equalJSON(t, other.receive(), `{"event":"OrderShipped","channel":"orders","data":{"order_id":42}}`)
	sender.receivesNothing()

	status, body = server.request(http.MethodGet, "/apps/app/connections", nil)
	if status != http.StatusOK {
		t.Fatalf("connections answered %d", status)
	}
	equalJSON(t, body, `{"connections":2}`)
}

func TestTheFrameworksBroadcasterPublishes(t *testing.T) {
	server := start(t, nil)
	listener := server.browser()
	listener.subscribe("private-orders.1", nil)

	reverb := &broadcast.Reverb{AppID: "app", Key: "key", Secret: secret, URL: "http://" + server.addr}
	err := reverb.Publish(t.Context(), broadcast.Message{
		Name:     "OrderShipped",
		Channels: []broadcast.Channel{broadcast.Private("orders.1"), broadcast.Public("elsewhere")},
		Data:     []byte(`{"order":{"id":1,"note":"café \"fragile\""}}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	equalJSON(t, listener.receive(), `{"event":"OrderShipped","channel":"private-orders.1","data":{"order":{"id":1,"note":"café \"fragile\""}}}`)

	reverb.Secret = "wrong"
	if err := reverb.Publish(t.Context(), broadcast.Message{Name: "OrderShipped", Channels: []broadcast.Channel{broadcast.Public("orders")}, Data: []byte("{}")}); err == nil {
		t.Error("publishing with the wrong secret succeeded")
	}
}

func TestPrivateChannelsNeedASignatureForThisSocket(t *testing.T) {
	server := start(t, nil)
	owner, thief := server.browser(), server.browser()

	stolen := owner.auth("private-orders.1", "")
	thief.send(map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": "private-orders.1", "auth": stolen}})
	equalJSON(t, thief.receive(), `{"event":"pusher:error","data":{"code":4009,"message":"Connection is unauthorized"}}`)
	thief.send(map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": "private-orders.1"}})
	equalJSON(t, thief.receive()["data"], `{"code":4009,"message":"Connection is unauthorized"}`)
	// A presence signature covers its member, so another member can't be
	// claimed with it.
	signed := owner.auth("presence-team.1", `{"user_id":1}`)
	owner.send(map[string]any{"event": "pusher:subscribe", "data": map[string]any{
		"channel": "presence-team.1", "auth": signed, "channel_data": `{"user_id":2}`,
	}})
	equalJSON(t, owner.receive()["data"], `{"code":4009,"message":"Connection is unauthorized"}`)

	if event := owner.subscribe("private-orders.1", nil)["event"]; event != "pusher_internal:subscription_succeeded" {
		t.Fatalf("the signed subscription answered %v", event)
	}
	server.publish(map[string]any{"name": "OrderShipped", "channel": "private-orders.1", "data": "{}"})
	owner.receive()
	thief.receivesNothing()

	_, body := server.request(http.MethodGet, "/apps/app/channels", nil)
	equalJSON(t, body, `{"channels":{"private-orders.1":{}}}`)
}

func TestPresenceChannelsTrackMembersAcrossTheirTabs(t *testing.T) {
	server := start(t, nil)
	taylor := map[string]any{"user_id": 1, "user_info": map[string]any{"name": "Taylor"}}
	first, secondTab, jess := server.browser(), server.browser(), server.browser()

	first.subscribe("presence-team.1", taylor)
	here := secondTab.subscribe("presence-team.1", taylor)
	equalJSON(t, here["data"], `{"presence":{"count":1,"ids":[1],"hash":{"1":{"name":"Taylor"}}}}`)
	first.receivesNothing()

	here = jess.subscribe("presence-team.1", map[string]any{"user_id": "2", "user_info": map[string]any{"name": "Jess"}})
	equalJSON(t, here["data"].(map[string]any)["presence"].(map[string]any)["ids"], `[1,"2"]`)
	for _, b := range []*browser{first, secondTab} {
		equalJSON(t, b.receive(), `{"event":"pusher_internal:member_added","channel":"presence-team.1","data":{"user_id":"2","user_info":{"name":"Jess"}}}`)
	}

	_, users := server.request(http.MethodGet, "/apps/app/channels/presence-team.1/users", nil)
	equalJSON(t, users, `{"users":[{"id":1},{"id":"2"}]}`)
	_, details := server.request(http.MethodGet, "/apps/app/channels/presence-team.1", nil)
	equalJSON(t, details, `{"occupied":true}`)
	status, _ := server.request(http.MethodGet, "/apps/app/channels/nobody/users", nil)
	if status != http.StatusNotFound {
		t.Errorf("an empty channel's users answered %d, want 404", status)
	}

	// Taylor's first tab leaving doesn't remove her while her second tab
	// stays.
	first.writeFrame(true, opClose, nil)
	first.closes()
	jess.receivesNothing()
	secondTab.conn.Close()
	equalJSON(t, jess.receive(), `{"event":"pusher_internal:member_removed","channel":"presence-team.1","data":{"user_id":1}}`)
}

func TestWhispersReachOtherMembersWithTheSendersUserID(t *testing.T) {
	server := start(t, nil)
	taylor, jess, outsider := server.browser(), server.browser(), server.browser()
	taylor.subscribe("presence-chat", map[string]any{"user_id": 1})
	jess.subscribe("presence-chat", map[string]any{"user_id": 2})
	taylor.receive()

	taylor.send(map[string]any{"event": "client-typing", "channel": "presence-chat", "data": map[string]any{"name": "Taylor"}, "user_id": 2})
	equalJSON(t, jess.receive(), `{"event":"client-typing","channel":"presence-chat","data":{"name":"Taylor"},"user_id":1}`)
	taylor.receivesNothing()
	// Echo sends a whisper's data as a JSON string.
	taylor.send(map[string]any{"event": "client-typing", "channel": "presence-chat", "data": `{"typing":false}`})
	equalJSON(t, jess.receive(), `{"event":"client-typing","channel":"presence-chat","data":{"typing":false},"user_id":1}`)

	outsider.send(map[string]any{"event": "client-typing", "channel": "presence-chat", "data": map[string]any{}})
	equalJSON(t, outsider.receive()["data"], `{"code":4009,"message":"The client is not a member of the specified channel."}`)
	jess.receivesNothing()
}

func TestClientEventsFollowTheApplicationsSetting(t *testing.T) {
	none := start(t, func(app *config.ReverbApp) { app.ClientEvents = config.ClientEventsFromNone })
	b := none.browser()
	b.subscribe("orders", nil)
	b.send(map[string]any{"event": "client-typing", "channel": "orders", "data": map[string]any{}})
	equalJSON(t, b.receive()["data"], `{"code":4301,"message":"The app does not have client messaging enabled."}`)

	all := start(t, func(app *config.ReverbApp) { app.ClientEvents = config.ClientEventsFromAll })
	listener, outsider := all.browser(), all.browser()
	listener.subscribe("orders", nil)
	outsider.send(map[string]any{"event": "client-typing", "channel": "orders", "data": map[string]any{"x": 1}})
	equalJSON(t, listener.receive(), `{"event":"client-typing","channel":"orders","data":{"x":1}}`)
}

func TestCacheChannelsReplayTheirLatestEvent(t *testing.T) {
	server := start(t, nil)
	early := server.browser()
	early.subscribe("cache-prices", nil)
	equalJSON(t, early.receive(), `{"event":"pusher:cache_miss","channel":"cache-prices"}`)

	server.publish(map[string]any{"name": "PriceChanged", "channel": "cache-prices", "data": `{"price":10}`})
	early.receive()
	server.publish(map[string]any{"name": "pusher_internal:ignored", "channel": "cache-prices", "data": `{}`})
	early.receive()

	late := server.browser()
	late.subscribe("cache-prices", nil)
	equalJSON(t, late.receive(), `{"event":"PriceChanged","channel":"cache-prices","data":{"price":10}}`)
	_, details := server.request(http.MethodGet, "/apps/app/channels/cache-prices?info=cache,subscription_count", nil)
	equalJSON(t, details, `{"occupied":true,"subscription_count":2,"cache":{"event":"PriceChanged","data":"{\"price\":10}","channel":"cache-prices"}}`)
}

func TestRefusesUnknownKeysOriginsAndConnectionsOverTheLimit(t *testing.T) {
	server := start(t, func(app *config.ReverbApp) {
		app.MaxConnections = 1
		app.AllowedOrigins = []string{"*.laravel.test"}
	})

	unknown := server.connect("wrong")
	equalJSON(t, unknown.receive()["data"], `{"code":4001,"message":"Application does not exist"}`)
	unknown.closes()

	stranger, _ := server.dial("/app/key", http.Header{"Origin": {"https://evil.test"}})
	equalJSON(t, stranger.receive()["data"], `{"code":4009,"message":"Origin not allowed"}`)

	first, _ := server.dial("/app/key", http.Header{"Origin": {"https://chat.laravel.test:5173"}})
	equalJSON(t, first.receive()["event"], `"pusher:connection_established"`)
	second, _ := server.dial("/app/key", http.Header{"Origin": {"https://chat.laravel.test"}})
	equalJSON(t, second.receive()["data"], `{"code":4004,"message":"Application is over connection quota"}`)

	// A closed connection makes room for another.
	first.conn.Close()
	for attempt := 0; ; attempt++ {
		third, _ := server.dial("/app/key", http.Header{"Origin": {"https://chat.laravel.test"}})
		if third.receive()["event"] == "pusher:connection_established" {
			break
		}
		if attempt == 20 {
			t.Fatal("the closed connection never made room for another")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTheAPIRejectsBadSignaturesAndInvalidEvents(t *testing.T) {
	server := start(t, nil)

	status, body := server.raw(http.MethodPost, "/apps/app/events?auth_key=key&auth_timestamp=1&auth_signature=nope", []byte("{}"))
	if status != http.StatusUnauthorized || body != "Authentication signature invalid." {
		t.Errorf("a bad signature answered %d %v", status, body)
	}
	stale := signedQuery(http.MethodGet, "/apps/app/connections", nil, time.Now().Unix()-601)
	if status, _ := server.raw(http.MethodGet, "/apps/app/connections?"+stale.Encode(), nil); status != http.StatusUnauthorized {
		t.Errorf("a stale signature answered %d, want 401", status)
	}
	// The signature covers the body.
	query := signedQuery(http.MethodPost, "/apps/app/events", []byte(`{"name":"A"}`), time.Now().Unix())
	if status, _ := server.raw(http.MethodPost, "/apps/app/events?"+query.Encode(), []byte(`{"name":"B"}`)); status != http.StatusUnauthorized {
		t.Errorf("a changed body answered %d, want 401", status)
	}

	status, errs := server.publish(map[string]any{"name": "OrderShipped", "data": 5})
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid event answered %d", status)
	}
	equalJSON(t, errs, `{
		"data": ["The data field must be a string."],
		"channels": ["The channels field is required when channel is not present."],
		"channel": ["The channel field is required when channels is not present."]
	}`)
	_, errs = server.publish(map[string]any{"name": "", "data": "{}", "channels": []any{"a", 5}, "socket_id": 1})
	equalJSON(t, errs, `{
		"name": ["The name field is required."],
		"channels.1": ["The channels.1 field must be a string."],
		"socket_id": ["The socket id field must be a string."]
	}`)
	if status, _ := server.publish([]int{1}); status != http.StatusBadRequest {
		t.Errorf("a body that isn't an object answered %d, want 400", status)
	}

	if status, _ := server.request(http.MethodGet, "/apps/other/connections", nil); status != http.StatusNotFound {
		t.Errorf("an unknown application answered %d, want 404", status)
	}
	if status, _ := server.publish(map[string]any{"name": "Big", "channel": "a", "data": strings.Repeat("x", 10_000)}); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over the limit answered %d, want 413", status)
	}
}

func TestBatchEventsPublishEachEventToItsChannel(t *testing.T) {
	server := start(t, nil)
	orders, prices := server.browser(), server.browser()
	orders.subscribe("orders", nil)
	prices.subscribe("prices", nil)

	_, body := server.request(http.MethodPost, "/apps/app/batch_events", map[string]any{"batch": []any{
		map[string]any{"name": "OrderShipped", "channel": "orders", "data": "{}", "info": "subscription_count"},
		map[string]any{"name": "PriceChanged", "channel": "prices", "data": `{"price":1}`},
	}})
	equalJSON(t, body, `{"batch":[{"subscription_count":1},{}]}`)
	equalJSON(t, orders.receive()["event"], `"OrderShipped"`)
	equalJSON(t, prices.receive(), `{"event":"PriceChanged","channel":"prices","data":{"price":1}}`)

	_, body = server.request(http.MethodPost, "/apps/app/batch_events", map[string]any{"batch": []any{
		map[string]any{"name": "OrderShipped", "channel": "orders", "data": "{}"},
	}})
	equalJSON(t, body, `{"batch":{}}`)
	orders.receive()

	status, errs := server.request(http.MethodPost, "/apps/app/batch_events", map[string]any{"batch": []any{
		map[string]any{"name": "A", "data": "{}"}, "nope",
	}})
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid batch answered %d", status)
	}
	equalJSON(t, errs, `{
		"batch.0.channel": ["The batch.0.channel field is required when channels is not present."],
		"batch.1.name": ["The batch.1.name field is required."],
		"batch.1.data": ["The batch.1.data field is required."],
		"batch.1.channel": ["The batch.1.channel field is required when channels is not present."]
	}`)
}

func TestTerminatingAUserClosesTheirConnections(t *testing.T) {
	server := start(t, nil)
	taylor, jess := server.browser(), server.browser()
	taylor.subscribe("presence-team", map[string]any{"user_id": 1})
	jess.subscribe("presence-team", map[string]any{"user_id": "2"})
	taylor.receive()

	if status, _ := server.request(http.MethodPost, "/apps/app/users/1/terminate_connections", map[string]any{}); status != http.StatusOK {
		t.Fatalf("terminating answered %d", status)
	}
	taylor.closes()
	equalJSON(t, jess.receive(), `{"event":"pusher_internal:member_removed","channel":"presence-team","data":{"user_id":1}}`)
}

func TestServesUnderAPathAndAnswersHealthChecks(t *testing.T) {
	app := config.NewReverbApp("app", "key", secret)
	server := serve(t, config.Reverb{Path: "/reverb/", MaxRequestSize: 10_000, Apps: []config.ReverbApp{app}}, nil, Log{})
	listener := server.browser()
	listener.subscribe("orders", nil)

	if status, _ := server.publish(map[string]any{"name": "OrderShipped", "channel": "orders", "data": "{}"}); status != http.StatusOK {
		t.Errorf("publishing under the path answered %d", status)
	}
	listener.receive()
	status, body := server.raw(http.MethodGet, "/reverb/up", nil)
	if status != http.StatusOK {
		t.Errorf("/reverb/up answered %d", status)
	}
	equalJSON(t, body, `{"health":"OK"}`)
	if status, _ := server.raw(http.MethodGet, "/up", nil); status != http.StatusNotFound {
		t.Errorf("/up outside the path answered %d, want 404", status)
	}
}

func TestPingsSilentConnectionsAndClosesThoseThatStaySilent(t *testing.T) {
	server := start(t, func(app *config.ReverbApp) { app.PingInterval = 300 * time.Millisecond })
	b := server.browser()

	// Messages keep the connection alive past the interval.
	for range 3 {
		time.Sleep(150 * time.Millisecond)
		b.send(map[string]any{"event": "pusher:ping"})
		equalJSON(t, b.receive(), `{"event":"pusher:pong"}`)
	}
	equalJSON(t, b.receive(), `{"event":"pusher:ping"}`)
	b.send(map[string]any{"event": "pusher:pong"})
	equalJSON(t, b.receive(), `{"event":"pusher:ping"}`)

	equalJSON(t, b.receive()["data"], `{"code":4201,"message":"Pong reply not received in time"}`)
	b.closes()

	// A browser that sends WebSocket pings is pinged the same way.
	control := server.browser()
	control.writeFrame(true, opPing, []byte("hi"))
	if opcode, payload, _ := control.readFrame(time.Second); opcode != opPong || string(payload) != "hi" {
		t.Fatalf("a ping was answered with opcode %d %q, want a pong", opcode, payload)
	}
	if opcode, _, _ := control.readFrame(time.Second); opcode != opPing {
		t.Fatalf("a silent connection got opcode %d, want a ping frame", opcode)
	}
}

func TestRateLimitsAnswerOrCloseConnections(t *testing.T) {
	limit := func(terminate bool) func(*config.ReverbApp) {
		return func(app *config.ReverbApp) {
			app.RateLimit = &config.ReverbRateLimit{MaxAttempts: 2, Decay: time.Minute, Terminate: terminate}
		}
	}
	b := start(t, limit(false)).browser()
	for range 2 {
		b.send(map[string]any{"event": "pusher:ping"})
		b.receive()
	}
	b.send(map[string]any{"event": "pusher:ping"})
	equalJSON(t, b.receive()["data"], `{"code":4301,"message":"Rate limit exceeded"}`)

	b = start(t, limit(true)).browser()
	for range 3 {
		b.send(map[string]any{"event": "pusher:ping"})
	}
	b.receive()
	b.receive()
	equalJSON(t, b.receive()["data"], `{"code":4301,"message":"Rate limit exceeded"}`)
	b.closes()
}

func TestReadsFragmentedMessagesAndClosesOnProtocolErrors(t *testing.T) {
	server := start(t, func(app *config.ReverbApp) { app.MaxMessageSize = 100 })
	b := server.browser()

	// A ping can arrive between a message's frames.
	b.writeFrame(false, opText, []byte(`{"event":`))
	b.writeFrame(true, opPing, nil)
	b.writeFrame(true, opContinuation, []byte(`"pusher:ping"}`))
	if opcode, _, _ := b.readFrame(time.Second); opcode != opPong {
		t.Fatalf("the ping between frames got opcode %d, want a pong", opcode)
	}
	equalJSON(t, b.receive(), `{"event":"pusher:pong"}`)
	b.send("not an object")
	equalJSON(t, b.receive()["data"], `{"code":4200,"message":"Invalid message format"}`)

	b.writeFrame(true, opText, []byte(strings.Repeat(" ", 101)))
	if code := b.closes(); code != closeTooBig {
		t.Errorf("a message over the limit closed with %d, want %d", code, closeTooBig)
	}

	b = server.browser()
	b.writeFrame(true, opText, []byte{0xff, 0xfe})
	if code := b.closes(); code != closeInvalidData {
		t.Errorf("text that isn't UTF-8 closed with %d, want %d", code, closeInvalidData)
	}

	// Browsers must mask what they send.
	b = server.browser()
	b.conn.Write([]byte{0x81, 0x02, '{', '}'})
	if code := b.closes(); code != closeProtocolError {
		t.Errorf("an unmasked frame closed with %d, want %d", code, closeProtocolError)
	}
}

func TestRefusesRequestsThatArentWebSocketUpgrades(t *testing.T) {
	server := start(t, nil)
	if status, _ := server.raw(http.MethodGet, "/app/key", nil); status != http.StatusUpgradeRequired {
		t.Errorf("a plain GET answered %d, want 426", status)
	}
}

func TestStoppingSendsEveryConnectionACloseFrame(t *testing.T) {
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	app := config.NewReverbApp("app", "key", secret)
	go func() { served <- Serve(ctx, listener, config.Reverb{Apps: []config.ReverbApp{app}}, nil, Log{}) }()
	server := &testServer{t: t, addr: listener.Addr().String()}
	browsers := []*browser{server.browser(), server.browser()}
	browsers[0].subscribe("orders", nil)

	cancel()
	for _, b := range browsers {
		b.closes()
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve didn't return once its connections closed")
	}
}

func TestASlowConnectionIsDroppedWhenItsOutboxFills(t *testing.T) {
	app := config.NewReverbApp("app", "key", secret)
	server := serve(t, config.Reverb{MaxRequestSize: 1 << 20, Apps: []config.ReverbApp{app}}, nil, Log{})
	slow, fast := server.browser(), server.browser()
	_ = slow.conn.(*net.TCPConn).SetReadBuffer(4096)
	slow.subscribe("orders", nil)
	fast.subscribe("orders", nil)

	// The slow browser reads nothing while the fast one keeps up.
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if _, _, err := fast.readFrame(2 * time.Second); err != nil {
				return
			}
		}
	})
	defer wg.Wait()
	defer fast.conn.Close()
	batch := make([]any, 100)
	for i := range batch {
		batch[i] = map[string]any{"name": "Tick", "channel": "orders", "data": strings.Repeat("x", 9000)}
	}
	for range 40 {
		server.request(http.MethodPost, "/apps/app/batch_events", map[string]any{"batch": batch})
	}

	for attempt := 0; ; attempt++ {
		_, body := server.request(http.MethodGet, "/apps/app/channels/orders?info=subscription_count", nil)
		if body.(map[string]any)["subscription_count"] == 1.0 {
			break
		}
		if attempt == 100 {
			t.Fatalf("the slow connection is still subscribed: %v", body)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// smallSendBuffers accepts connections whose send buffers hold only a few
// kilobytes, so writes to a connection that isn't reading soon stop short.
type smallSendBuffers struct{ net.Listener }

func (l smallSendBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4096)
	}

	return conn, err
}

func TestALaggingConnectionReceivesEveryMessageInOrder(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app := config.NewReverbApp("app", "key", secret)
	server := serveOn(t, smallSendBuffers{listener}, config.Reverb{MaxRequestSize: 1 << 20, Apps: []config.ReverbApp{app}}, nil, Log{})
	lagging := server.browser()
	lagging.subscribe("orders", nil)

	// The browser reads nothing until every event is published, so the
	// server's writes to it stop short, though its outbox doesn't fill.
	const events = 600
	for start := 0; start < events; start += 100 {
		batch := make([]any, 100)
		for i := range batch {
			batch[i] = map[string]any{"name": "Tick", "channel": "orders", "data": strconv.Itoa(start+i) + ":" + strings.Repeat("x", 4000)}
		}
		server.request(http.MethodPost, "/apps/app/batch_events", map[string]any{"batch": batch})
	}

	for want := range events {
		data, _ := lagging.receive()["data"].(string)
		if got, _, _ := strings.Cut(data, ":"); got != strconv.Itoa(want) {
			t.Fatalf("received event %s, want %d", got, want)
		}
	}
}

func TestMembersChurningOnAChannelKeepOneConsistentMemberList(t *testing.T) {
	const members, rounds = 8, 200
	server := start(t, nil)
	browsers := make([]*browser, members)
	for user := range browsers {
		browsers[user] = server.browser()
	}

	var ready, wg sync.WaitGroup
	ready.Add(members)
	for user, b := range browsers {
		wg.Go(func() {
			data := `{"user_id":` + strconv.Itoa(user) + `}`
			subscribe := map[string]any{"event": "pusher:subscribe", "data": map[string]any{
				"channel": "presence-churn", "auth": b.auth("presence-churn", data), "channel_data": data,
			}}
			// Empty and refill the channel while the other members do the
			// same.
			for range rounds {
				b.send(subscribe)
				b.send(map[string]any{"event": "pusher:unsubscribe", "data": map[string]any{"channel": "presence-churn"}})
			}
			b.send(subscribe)

			// The member list this subscription received, then each join and
			// leave after it, must add up without a member arriving twice or
			// leaving without having arrived.
			present := map[float64]bool{}
			for subscriptions := 0; subscriptions <= rounds; {
				message := b.receive()
				if message["event"] != "pusher_internal:subscription_succeeded" {
					continue
				}
				if subscriptions++; subscriptions == rounds+1 {
					for _, id := range message["data"].(map[string]any)["presence"].(map[string]any)["ids"].([]any) {
						present[id.(float64)] = true
					}
				}
			}
			ready.Done()
			ready.Wait()
			for {
				opcode, payload, err := b.readFrame(500 * time.Millisecond)
				if err != nil {
					break
				}
				if opcode != opText {
					continue
				}
				message := decode(t, payload)
				id := message["data"].(map[string]any)["user_id"].(float64)
				switch message["event"] {
				case "pusher_internal:member_added":
					if present[id] {
						t.Errorf("user %d was told %v joined twice", user, id)
					}
					present[id] = true
				case "pusher_internal:member_removed":
					if !present[id] {
						t.Errorf("user %d was told %v left without having joined", user, id)
					}
					delete(present, id)
				default:
					t.Errorf("user %d got %v", user, message)
				}
			}
			if len(present) != members {
				t.Errorf("user %d's member list is %v, want all %d members", user, slices.Sorted(maps.Keys(present)), members)
			}
		})
	}
	wg.Wait()

	_, users := server.request(http.MethodGet, "/apps/app/channels/presence-churn/users", nil)
	if got := len(users.(map[string]any)["users"].([]any)); got != members {
		t.Errorf("the channel lists %d users, want %d", got, members)
	}
	// Every member is subscribed to the channel the application publishes
	// to, rather than to one the server forgot as it emptied.
	server.publish(map[string]any{"name": "Ping", "channel": "presence-churn", "data": "{}"})
	for _, b := range browsers {
		equalJSON(t, b.receive()["event"], `"Ping"`)
	}
}

func TestALateLeaveFromAnEmptiedChannelKeepsItsReplacement(t *testing.T) {
	a := newApp(config.NewReverbApp("app", "key", secret), Log{})
	first, _ := a.open(newOutbox(nil, nil))
	first.subscribe(&message{kind: msgSubscribe, channel: "orders"})
	emptied := first.channels["orders"].channel
	first.unsubscribe("orders")

	out := newOutbox(nil, nil)
	second, _ := a.open(out)
	second.subscribe(&message{kind: msgSubscribe, channel: "orders"})
	// The first connection's leave finishes only now, after the channel came
	// back.
	a.leave(first.id, emptied)

	a.publish("OrderShipped", []byte(`"OrderShipped"`), []byte(`"{}"`), []string{"orders"}, "")
	frames, _, _, _ := out.take()
	if len(frames) != 3 || !bytes.Contains(frames[2], []byte("OrderShipped")) {
		t.Errorf("the second connection received %q, want its handshake, subscription, and the event", frames)
	}
}

func TestServesSecureWebSocketsWithTheConfiguredCertificate(t *testing.T) {
	tlsConfig, err := TLSConfig("testdata/localhost.pem", "testdata/localhost-key.pem", ".")
	if err != nil {
		t.Fatal(err)
	}
	app := config.NewReverbApp("app", "key", secret)
	server := serve(t, config.Reverb{MaxRequestSize: 10_000, Apps: []config.ReverbApp{app}}, tlsConfig, Log{})
	ca, _ := os.ReadFile("testdata/ca.pem")
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	server.tls = &tls.Config{RootCAs: roots, ServerName: "localhost"}

	b := server.browser()
	if state := b.conn.(*tls.Conn).ConnectionState(); state.NegotiatedProtocol != "http/1.1" && state.NegotiatedProtocol != "" {
		t.Errorf("negotiated %q, want http/1.1", state.NegotiatedProtocol)
	}
	b.subscribe("orders", nil)

	// The port speaks only TLS.
	conn, _ := net.Dial("tcp", server.addr)
	defer conn.Close()
	io.WriteString(conn, "GET /up HTTP/1.1\r\nHost: localhost\r\n\r\n")
	answer, _ := io.ReadAll(io.LimitReader(conn, 512))
	if bytes.Contains(answer, []byte("health")) {
		t.Errorf("the TLS port answered plain HTTP: %q", answer)
	}
}

func TestReadsTheKeyFromItsOwnFileOrTheCertificates(t *testing.T) {
	dir := t.TempDir()
	certificate, _ := os.ReadFile("testdata/localhost.pem")
	key, _ := os.ReadFile("testdata/localhost-key.pem")
	os.WriteFile(dir+"/localhost.pem", certificate, 0o600)
	os.WriteFile(dir+"/localhost-key.pem", key, 0o600)
	os.WriteFile(dir+"/combined.pem", slices.Concat(certificate, key), 0o600)
	ca, _ := os.ReadFile("testdata/ca.pem")
	os.WriteFile(dir+"/ca.pem", ca, 0o600)

	if _, err := TLSConfig("localhost.pem", "localhost-key.pem", dir); err != nil {
		t.Errorf("separate files: %v", err)
	}
	if _, err := TLSConfig(dir+"/combined.pem", "", "/elsewhere"); err != nil {
		t.Errorf("one combined file: %v", err)
	}
	for _, c := range []struct{ certificate, key, want string }{
		{"localhost.pem", "", "holds no private key; set `REVERB_SERVER_TLS_KEY` to the key's file"},
		{"missing.pem", "", "failed to read the TLS certificate"},
		{"localhost-key.pem", "localhost-key.pem", "holds no TLS certificate"},
		{"ca.pem", "localhost-key.pem", "don't belong together"},
	} {
		if _, err := TLSConfig(c.certificate, c.key, dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("TLSConfig(%q, %q) = %v, want an error containing %q", c.certificate, c.key, err, c.want)
		}
	}
}

func TestDebugLogDescribesActivity(t *testing.T) {
	log, activities := NewLog()
	app := config.NewReverbApp("app", "key", secret)
	server := serve(t, config.Reverb{MaxRequestSize: 10_000, Apps: []config.ReverbApp{app}}, nil, log)
	b := server.browser()
	b.subscribe("orders", nil)
	b.send(map[string]any{"event": "pusher:subscribe", "data": map[string]any{"channel": "private-orders"}})
	b.receive()
	server.publish(map[string]any{"name": "OrderShipped", "channel": "orders", "data": "{}"})
	b.receive()

	var lines []string
	for range 4 {
		select {
		case activity := <-activities:
			lines = append(lines, activity.String())
		case <-time.After(time.Second):
			t.Fatalf("got only %q", lines)
		}
	}
	want := []string{
		"Connection `" + b.id + "` opened.",
		"Connection `" + b.id + "` subscribed to `orders`.",
		"Connection `" + b.id + "` received error 4009: Connection is unauthorized",
		"Event `OrderShipped` published on `orders` to 1 connection.",
	}
	if diff := cmp.Diff(want, lines); diff != "" {
		t.Errorf("activity mismatch (-want +got):\n%s", diff)
	}
}

func TestOriginsMatchHostsInAnyCase(t *testing.T) {
	allowed := []string{"Laravel.test", "*.Example.com"}
	for origin, want := range map[string]bool{
		"https://laravel.test":        true,
		"http://APP.example.com:5173": true,
		"https://example.com":         false,
		"https://evil.test":           false,
		"":                            false,
	} {
		if got := allows(allowed, origin); got != want {
			t.Errorf("allows(%q) = %v, want %v", origin, got, want)
		}
	}
}

func TestTheRateLimitWindowStartsWithItsFirstMessage(t *testing.T) {
	b := start(t, func(app *config.ReverbApp) {
		app.RateLimit = &config.ReverbRateLimit{MaxAttempts: 2, Decay: 600 * time.Millisecond}
	}).browser()
	ping := func() map[string]any {
		b.send(map[string]any{"event": "pusher:ping"})
		return b.receive()
	}

	// The connection stays quiet for most of a window before its first
	// message, and its third comes after a window from the connection's
	// opening would have ended.
	time.Sleep(400 * time.Millisecond)
	ping()
	ping()
	time.Sleep(300 * time.Millisecond)
	equalJSON(t, ping()["data"], `{"code":4301,"message":"Rate limit exceeded"}`)
}
