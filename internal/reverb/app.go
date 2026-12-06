package reverb

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"hash/maphash"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"go.laravel.com/config"
)

// maxChannelName is the longest channel name a connection may subscribe to.
const maxChannelName = 164

// shardCount is how many locks the channel map is split across, so
// connections subscribing to different channels rarely wait for each other.
const shardCount = 64

// A shard holds some of an application's channels behind one lock. It fills
// a cache line, so goroutines locking neighboring shards don't slow each
// other down.
type shard struct {
	mu       sync.Mutex
	channels map[string]*channel
	_        [48]byte
}

// An app holds an application's connections and channels.
type app struct {
	settings config.ReverbApp
	log      Log

	seed maphash.Seed
	// shards hold the channels with subscribers, by name. A channel's lock
	// is only ever taken after its shard's, or with no shard locked.
	shards [shardCount]shard

	// connections counts the open connections.
	connections atomic.Int64
	// subscribed counts the connections subscribed to at least one channel.
	subscribed atomic.Int64
}

func newApp(settings config.ReverbApp, log Log) *app {
	a := &app{settings: settings, log: log, seed: maphash.MakeSeed()}
	for i := range a.shards {
		a.shards[i].channels = map[string]*channel{}
	}

	return a
}

func (a *app) shard(name string) *shard {
	return &a.shards[maphash.String(a.seed, name)%shardCount]
}

// sequence numbers each socket ID, so no two connections of this process
// share one.
var sequence atomic.Uint64

// newSocketID returns an ID in the digits.digits form that Pusher clients
// send back in X-Socket-ID: a random number, then a sequence number.
func newSocketID() string {
	return strconv.FormatUint(rand.Uint64N(1_000_000_000)+1, 10) + "." + strconv.FormatUint(sequence.Add(1), 10)
}

// open admits a new connection, whose messages go to out, and queues its
// pusher:connection_established message.
func (a *app) open(out *outbox) (*session, pusherError) {
	if limit := int64(a.settings.MaxConnections); limit > 0 {
		for {
			open := a.connections.Load()
			if open >= limit {
				return nil, errOverConnectionQuota
			}
			if a.connections.CompareAndSwap(open, open+1) {
				break
			}
		}
	} else {
		a.connections.Add(1)
	}

	s := &session{app: a, id: newSocketID(), out: out, channels: map[string]membership{}}
	out.send(connectionEstablished(s.id, a.settings.ActivityTimeout))
	a.log.record(Activity{kind: opened, socket: s.id})

	return s, 0
}

// enter runs f on the channel named name, which it creates if it doesn't
// exist, and returns the channel.
func (a *app) enter(name string, f func(*channel)) *channel {
	sh := a.shard(name)
	sh.mu.Lock()
	ch := sh.channels[name]
	if ch == nil {
		ch = newChannel(name)
		sh.channels[name] = ch
	}
	// Lock the channel before the shard lets go of it, so it can't be
	// forgotten first.
	ch.mu.Lock()
	sh.mu.Unlock()
	f(ch)
	ch.mu.Unlock()

	return ch
}

// with runs f on the channel named name, if it has subscribers, and reports
// whether it did.
func (a *app) with(name string, f func(*channel)) bool {
	sh := a.shard(name)
	sh.mu.Lock()
	ch := sh.channels[name]
	sh.mu.Unlock()
	if ch == nil {
		return false
	}

	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.empty() {
		return false
	}
	f(ch)

	return true
}

// leave removes socket from ch, telling its other members when a presence
// member's last connection leaves, and forgets the channel once it's empty.
func (a *app) leave(socket string, ch *channel) {
	ch.mu.Lock()
	if left, _ := ch.unsubscribe(socket); left != nil {
		ch.broadcast(memberRemoved(ch.name, left), "")
	}
	empty := ch.empty()
	ch.mu.Unlock()
	if !empty {
		return
	}

	// Lock the shard first, as everything else does, then check the channel
	// is still empty and wasn't already forgotten and replaced.
	sh := a.shard(ch.name)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.channels[ch.name] != ch {
		return
	}
	ch.mu.Lock()
	if ch.empty() {
		delete(sh.channels, ch.name)
	}
	ch.mu.Unlock()
}

// forEach calls f on each channel with its lock held, locking one shard at a
// time.
func (a *app) forEach(f func(*channel)) {
	for i := range a.shards {
		sh := &a.shards[i]
		sh.mu.Lock()
		for _, ch := range sh.channels {
			ch.mu.Lock()
			f(ch)
			ch.mu.Unlock()
		}
		sh.mu.Unlock()
	}
}

// authorize checks a private or presence subscription's signature, which the
// application's channel authorization endpoint made with the secret.
func (a *app) authorize(socket string, m *message) pusherError {
	_, signature, found := strings.Cut(m.auth, ":")
	if !found {
		signature = m.auth
	}
	mac := hmac.New(sha256.New, []byte(a.settings.Secret))
	mac.Write([]byte(socket))
	mac.Write([]byte(":"))
	mac.Write([]byte(m.channel))
	if m.hasChannelData {
		mac.Write([]byte(":"))
		mac.Write([]byte(m.channelData))
	}
	expected := hex.AppendEncode(make([]byte, 0, 2*sha256.Size), mac.Sum(nil))
	if !hmac.Equal(expected, []byte(signature)) {
		return errUnauthorized
	}

	return 0
}

// publish sends an event the application published to the subscribers of
// each channel, except the connection with the socket ID except. name and
// data are JSON strings, as the application sent them.
func (a *app) publish(event string, name, data jsontext.Value, channels []string, except string) {
	// Cache channels replay the application's events, not the server's own.
	remembered := !strings.HasPrefix(event, "pusher_internal:")
	for _, target := range channels {
		f := encodeEvent(name, data, target)
		recipients := 0
		if !a.with(target, func(ch *channel) {
			if remembered {
				ch.remember(f)
			}
			recipients = ch.broadcast(f, except)
		}) {
			continue
		}

		a.log.record(Activity{kind: published, event: event, channel: target, recipients: recipients})
	}
}

// info returns the details of each named channel.
func (a *app) info(channels []string, want infoFields) [][]byte {
	details := make([][]byte, len(channels))
	for i, name := range channels {
		if !a.with(name, func(ch *channel) { details[i] = ch.info(want) }) {
			details[i] = vacantInfo(want)
		}
	}

	return details
}

// A channelInfo is a channel's name and its details as a JSON object.
type channelInfo struct {
	name    string
	details []byte
}

// channels returns the details of each channel with subscribers whose name
// starts with prefix, by name.
func (a *app) channels(prefix string, want infoFields) []channelInfo {
	var channels []channelInfo
	a.forEach(func(ch *channel) {
		if strings.HasPrefix(ch.name, prefix) && !ch.empty() {
			channels = append(channels, channelInfo{ch.name, ch.info(want)})
		}
	})
	slices.SortFunc(channels, func(a, b channelInfo) int { return strings.Compare(a.name, b.name) })

	return channels
}

// A usersError is why a channel's users can't be listed. The zero value is
// no error.
type usersError uint8

const (
	usersNotFound usersError = iota + 1
	usersNotPresence
)

// users returns the user IDs subscribed to a presence channel.
func (a *app) users(name string) ([]jsontext.Value, usersError) {
	var ids []jsontext.Value
	failure := usersNotFound
	a.with(name, func(ch *channel) {
		if ch.kind != kindPresence {
			failure = usersNotPresence
			return
		}
		ids, failure = ch.userIDs(), 0
	})

	return ids, failure
}

// terminateUser closes every connection subscribed as the user userID.
func (a *app) terminateUser(userID string) {
	a.forEach(func(ch *channel) { ch.closeUser(userID) })
}

// A session is an open connection's place in its application: its socket ID
// and its subscriptions. Only the connection's reading goroutine uses it.
type session struct {
	app      *app
	id       string
	out      *outbox
	channels map[string]membership
}

// A membership is a connection's subscription to a channel, which keeps the
// channel open.
type membership struct {
	channel *channel
	// userID is the user ID the subscription's channel_data names.
	userID jsontext.Value
}

func (s *session) subscribe(m *message) pusherError {
	name := m.channel
	if utf8.RuneCountInString(name) > maxChannelName {
		s.out.send(subscriptionError(name, "InvalidChannelName", "Channel name is too long"))
		return 0
	}
	kind := kindOf(name)
	if kind != kindPublic {
		if err := s.app.authorize(s.id, m); err != 0 {
			return err
		}
	}
	if _, subscribed := s.channels[name]; !subscribed && len(s.channels) >= s.app.settings.MaxChannelsPerConnection {
		s.out.send(subscriptionError(name, "LimitReached", "Connection is over channel quota"))
		return 0
	}

	// Encode what the other members receive before taking the channel's
	// lock.
	var joined frame
	if kind == kindPresence {
		joined = memberAdded(name, cmp.Or(m.channelData, "{}"))
	}
	sub := &subscriber{socket: s.id, out: s.out, member: m.member}
	ch := s.app.enter(name, func(ch *channel) {
		joins := ch.subscribe(sub)
		s.out.send(subscriptionSucceeded(name, ch.subscriptionData()))
		if replay := ch.replay(); replay != nil {
			s.out.send(replay)
		}
		if joins && joined != nil {
			ch.broadcast(joined, s.id)
		}
	})

	if len(s.channels) == 0 {
		s.app.subscribed.Add(1)
	}
	s.channels[name] = membership{channel: ch, userID: m.member.id}
	s.app.log.record(Activity{kind: subscribed, socket: s.id, channel: name})

	return 0
}

func (s *session) unsubscribe(name string) {
	membership, ok := s.channels[name]
	if !ok {
		return
	}
	delete(s.channels, name)
	s.app.leave(s.id, membership.channel)
	if len(s.channels) == 0 {
		s.app.subscribed.Add(-1)
	}

	s.app.log.record(Activity{kind: unsubscribed, socket: s.id, channel: name})
}

// whisper relays a client event, such as a whisper, to the channel's other
// subscribers.
func (s *session) whisper(m *message) pusherError {
	membership, member := s.channels[m.channel]
	switch s.app.settings.ClientEvents {
	case config.ClientEventsFromNone:
		return errClientEventsDisabled
	case config.ClientEventsFromMembers:
		if !member {
			return errNotAMember
		}
	}

	// Rebuild the event, so a member can't claim another member's user ID.
	f := clientEvent(m.event, m.channel, m.data, membership.userID)
	recipients := 0
	relay := func(ch *channel) {
		ch.remember(f)
		recipients = ch.broadcast(f, s.id)
	}
	if member {
		ch := membership.channel
		ch.mu.Lock()
		relay(ch)
		ch.mu.Unlock()
	} else if !s.app.with(m.channel, relay) {
		return 0
	}

	s.app.log.record(Activity{kind: whispered, socket: s.id, event: m.event, channel: m.channel, recipients: recipients})

	return 0
}

// close unsubscribes the connection from its channels, once it has closed.
func (s *session) close() {
	if len(s.channels) > 0 {
		s.app.subscribed.Add(-1)
	}
	for name, membership := range s.channels {
		delete(s.channels, name)
		s.app.leave(s.id, membership.channel)
	}
	s.app.connections.Add(-1)

	s.app.log.record(Activity{kind: closed, socket: s.id})
}
