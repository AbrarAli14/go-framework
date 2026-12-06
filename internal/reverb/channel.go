package reverb

import (
	"cmp"
	"encoding/json/jsontext"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// kind decides who may subscribe to a channel, by its name's prefix.
type kind uint8

const (
	// kindPublic channels accept anyone.
	kindPublic kind = iota
	// kindPrivate channels, whose names start with private, accept
	// connections the application authorized.
	kindPrivate
	// kindPresence channels, whose names start with presence, accept
	// connections the application authorized as a member, and tell
	// subscribers who else is subscribed.
	kindPresence
)

func kindOf(name string) kind {
	switch {
	case strings.HasPrefix(name, "private"):
		return kindPrivate
	case strings.HasPrefix(name, "presence"):
		return kindPresence
	}

	return kindPublic
}

// A member is who a subscription's channel_data says subscribes.
type member struct {
	// id is the user_id as the application encoded it, or nil when there's
	// none.
	id jsontext.Value
	// key is id as userKey compares it.
	key string
	// info is the user_info, or nil when there's none.
	info jsontext.Value
}

type subscriber struct {
	socket string
	out    *outbox
	member member
}

// A presenceMember is a user subscribed to a presence channel, with their
// connections in the order they subscribed. The first stands for them.
type presenceMember struct {
	sockets []*subscriber
	// joined orders the members by when they joined.
	joined uint64
}

// A channel and its subscribers. Its lock is held only to change its
// subscribers and queue its messages, so connections on different channels
// never wait for each other. Queueing messages under the lock keeps each
// change atomic: a new presence member either appears in a subscriber's
// member list or reaches it as member_added, never both, and the subscribers
// receive the channel's messages in the order the server handled them.
type channel struct {
	mu   sync.Mutex
	name string
	kind kind
	// caches reports whether the channel replays its latest event to new
	// subscribers, and cached is that event, nil until there's one.
	caches bool
	cached frame

	subscribers []*subscriber
	// index locates each socket's subscriber in subscribers.
	index map[string]int

	// members are a presence channel's members by user key.
	members map[string]*presenceMember
	joins   uint64
	// anonymous counts a presence channel's subscribers without a user ID.
	anonymous int
}

func newChannel(name string) *channel {
	c := &channel{name: name, index: map[string]int{}}
	switch {
	case strings.HasPrefix(name, "private-cache-"):
		c.kind, c.caches = kindPrivate, true
	case strings.HasPrefix(name, "presence-cache-"):
		c.kind, c.caches = kindPresence, true
	case strings.HasPrefix(name, "cache"):
		c.kind, c.caches = kindPublic, true
	default:
		c.kind = kindOf(name)
	}
	if c.kind == kindPresence {
		c.members = map[string]*presenceMember{}
	}

	return c
}

func (c *channel) empty() bool { return len(c.subscribers) == 0 }

// subscribe adds s, replacing a subscription its socket already has. It
// reports whether s joins a presence channel as a new member, which the other
// members are told.
func (c *channel) subscribe(s *subscriber) bool {
	c.unsubscribe(s.socket)
	c.index[s.socket] = len(c.subscribers)
	c.subscribers = append(c.subscribers, s)
	if c.kind != kindPresence {
		return false
	}
	if s.member.id == nil {
		c.anonymous++
		return true
	}

	m := c.members[s.member.key]
	if m == nil {
		c.joins++
		m = &presenceMember{joined: c.joins}
		c.members[s.member.key] = m
	}
	m.sockets = append(m.sockets, s)

	return len(m.sockets) == 1
}

// unsubscribe removes socket's subscription and reports whether it had one.
// When it was a presence member's last connection, so the member left, it
// returns the member's user ID.
func (c *channel) unsubscribe(socket string) (left jsontext.Value, ok bool) {
	i, ok := c.index[socket]
	if !ok {
		return nil, false
	}
	s := c.subscribers[i]
	last := len(c.subscribers) - 1
	c.subscribers[i] = c.subscribers[last]
	c.index[c.subscribers[i].socket] = i
	c.subscribers[last] = nil
	c.subscribers = c.subscribers[:last]
	delete(c.index, socket)

	if c.kind != kindPresence {
		return nil, true
	}
	if s.member.id == nil {
		c.anonymous--
		return nil, true
	}
	m := c.members[s.member.key]
	m.sockets = slices.DeleteFunc(m.sockets, func(other *subscriber) bool { return other == s })
	if len(m.sockets) > 0 {
		return nil, true
	}
	delete(c.members, s.member.key)

	return s.member.id, true
}

// broadcast queues f for each subscriber other than the socket except, and
// returns how many it reached.
func (c *channel) broadcast(f frame, except string) int {
	skip := -1
	if except != "" {
		if i, ok := c.index[except]; ok {
			skip = i
		}
	}
	for i, s := range c.subscribers {
		if i != skip {
			s.out.send(f)
		}
	}
	if skip >= 0 {
		return len(c.subscribers) - 1
	}

	return len(c.subscribers)
}

// closeUser asks each connection subscribed as the user key to close.
func (c *channel) closeUser(key string) {
	for _, s := range c.subscribers {
		if s.member.id != nil && s.member.key == key {
			s.out.close()
		}
	}
}

// roster returns the presence members in the order they joined.
func (c *channel) roster() []*presenceMember {
	members := make([]*presenceMember, 0, len(c.members))
	for _, m := range c.members {
		members = append(members, m)
	}
	slices.SortFunc(members, func(a, b *presenceMember) int { return cmp.Compare(a.joined, b.joined) })

	return members
}

func (c *channel) userIDs() []jsontext.Value {
	members := c.roster()
	ids := make([]jsontext.Value, len(members))
	for i, m := range members {
		ids[i] = m.sockets[0].member.id
	}

	return ids
}

// subscriptionData returns the data of pusher_internal:subscription_succeeded
// as JSON: a presence channel's members, or an empty object for other
// channels. A subscriber without a user ID makes the member list unknowable,
// so it's empty.
func (c *channel) subscriptionData() []byte {
	if c.kind != kindPresence {
		return []byte("{}")
	}
	var members []*presenceMember
	if c.anonymous == 0 {
		members = c.roster()
	}

	b := strconv.AppendInt(append(make([]byte, 0, 48+64*len(members)), `{"presence":{"count":`...), int64(len(members)), 10)
	b = append(b, `,"ids":[`...)
	for i, m := range members {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, m.sockets[0].member.id...)
	}
	b = append(b, `],"hash":{`...)
	for i, m := range members {
		if i > 0 {
			b = append(b, ',')
		}
		first := m.sockets[0].member
		b = append(quote(b, first.key), ':')
		if first.info == nil {
			b = append(b, "{}"...)
		} else {
			b = append(b, first.info...)
		}
	}

	return append(b, "}}}"...)
}

// remember keeps f for later subscribers, if this is a cache channel.
func (c *channel) remember(f frame) {
	if c.caches {
		c.cached = f
	}
}

// replay returns what a cache channel sends a new subscriber: its latest
// event, or a pusher:cache_miss. It's nil for other channels.
func (c *channel) replay() frame {
	switch {
	case !c.caches:
		return nil
	case c.cached == nil:
		return cacheMiss(c.name)
	}

	return c.cached
}

// infoFields are the attributes of channels that an API request asks for
// with its comma-separated info parameter.
type infoFields struct {
	occupied, userCount, subscriptionCount, cache bool
}

func parseInfo(info string) infoFields {
	var fields infoFields
	for attribute := range strings.SplitSeq(info, ",") {
		switch strings.TrimSpace(attribute) {
		case "occupied":
			fields.occupied = true
		case "user_count":
			fields.userCount = true
		case "subscription_count":
			fields.subscriptionCount = true
		case "cache":
			fields.cache = true
		}
	}

	return fields
}

// info returns the channel's details that want asks for, as a JSON object.
func (c *channel) info(want infoFields) []byte {
	o := newObject(nil)
	if want.occupied {
		o.key("occupied")
		o.b = strconv.AppendBool(o.b, !c.empty())
	}
	if want.userCount && c.kind == kindPresence {
		o.key("user_count")
		o.b = strconv.AppendInt(o.b, int64(len(c.members)), 10)
	}
	if want.subscriptionCount && c.kind != kindPresence {
		o.key("subscription_count")
		o.b = strconv.AppendInt(o.b, int64(len(c.subscribers)), 10)
	}
	if want.cache && c.cached != nil {
		o.key("cache")
		o.b = append(o.b, c.cached.payload()...)
	}

	return o.end()
}

// vacantInfo returns the details of a channel without subscribers, which
// doesn't exist.
func vacantInfo(want infoFields) []byte {
	if want.occupied {
		return []byte(`{"occupied":false}`)
	}

	return []byte("{}")
}
