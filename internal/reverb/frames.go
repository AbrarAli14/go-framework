package reverb

import (
	"encoding/json/jsontext"
	"strconv"
	"time"
)

// The messages the server sends over a connection, in the Pusher protocol's
// format. An event's data is itself JSON, encoded as a string inside the
// message, which is how Pusher clients such as pusher-js read it.

var (
	pingFrame  = control(opText, []byte(`{"event":"pusher:ping"}`))
	pongFrame  = control(opText, []byte(`{"event":"pusher:pong"}`))
	closeFrame = closing(0)
)

// quote appends s to b as a JSON string.
func quote[S ~string | ~[]byte](b []byte, s S) []byte {
	b, _ = jsontext.AppendQuote(b, s)

	return b
}

// A jsonObject writes a JSON object's members onto a buffer.
type jsonObject struct {
	b       []byte
	members int
}

func newObject(b []byte) *jsonObject { return &jsonObject{b: append(b, '{')} }

// key starts the member name, whose value the caller appends to o.b.
func (o *jsonObject) key(name string) {
	if o.members > 0 {
		o.b = append(o.b, ',')
	}
	o.members++
	o.b = append(quote(o.b, name), ':')
}

func (o *jsonObject) end() []byte { return append(o.b, '}') }

// internalEvent encodes one of the server's own messages, whose data is JSON
// encoded as a string, on channel, or on no channel when it's empty.
func internalEvent[S ~string | ~[]byte](event string, data S, channel string) frame {
	b := append(newPayload(48+len(event)+len(data)+len(channel)), `{"event":"`...)
	b = quote(append(append(b, event...), `","data":`...), data)
	if channel != "" {
		b = quote(append(b, `,"channel":`...), channel)
	}

	return finish(append(b, '}'), opText)
}

func connectionEstablished(socket string, activityTimeout time.Duration) frame {
	data := `{"socket_id":"` + socket + `","activity_timeout":` + strconv.Itoa(int(activityTimeout/time.Second)) + `}`

	return internalEvent("pusher:connection_established", data, "")
}

// subscriptionSucceeded answers a subscription, with the channel's data
// already encoded as JSON.
func subscriptionSucceeded(channel string, data []byte) frame {
	return internalEvent("pusher_internal:subscription_succeeded", data, channel)
}

// subscriptionError answers a subscription that the server refuses without
// closing the connection, such as one over the connection's channel limit.
func subscriptionError(channel, kind, message string) frame {
	return internalEvent("pusher:subscription_error", `{"type":"`+kind+`","error":"`+message+`","status":4300}`, channel)
}

// cacheMiss answers a subscription to a cache channel that has no event to
// replay yet.
func cacheMiss(channel string) frame {
	b := append(newPayload(48+len(channel)), `{"event":"pusher:cache_miss","channel":`...)

	return finish(append(quote(b, channel), '}'), opText)
}

// memberAdded tells a presence channel's members about a new member, whose
// channel_data the subscription carried.
func memberAdded(channel, channelData string) frame {
	return internalEvent("pusher_internal:member_added", channelData, channel)
}

func memberRemoved(channel string, userID jsontext.Value) frame {
	return internalEvent("pusher_internal:member_removed", `{"user_id":`+string(userID)+`}`, channel)
}

// encodeEvent encodes an event the application published, whose name and
// data are JSON strings as the application sent them.
func encodeEvent(name, data jsontext.Value, channel string) frame {
	b := append(newPayload(32+len(name)+len(data)+len(channel)), `{"event":`...)
	b = append(append(append(append(b, name...), `,"data":`...), data...), `,"channel":`...)

	return finish(append(quote(b, channel), '}'), opText)
}

// clientEvent encodes a client event, which carries its data as JSON rather
// than as an encoded string, with the sender's presence user ID when it has
// one.
func clientEvent(name, channel string, data, userID jsontext.Value) frame {
	o := newObject(newPayload(48 + len(name) + len(channel) + len(data) + len(userID)))
	o.key("event")
	o.b = quote(o.b, name)
	o.key("channel")
	o.b = quote(o.b, channel)
	o.key("data")
	if data == nil {
		data = jsontext.Value("null")
	}
	o.b = append(o.b, data...)
	if userID != nil {
		o.key("user_id")
		o.b = append(o.b, userID...)
	}

	return finish(o.end(), opText)
}

// A pusherError is an error the server reports to a connection with a
// pusher:error message. Codes from 4000 to 4099 tell Pusher clients not to
// reconnect, and codes from 4200 to 4299 tell them to reconnect right away.
// The zero value is no error.
type pusherError uint8

const (
	errUnknownApplication pusherError = iota + 1
	errOverConnectionQuota
	errUnauthorized
	errOriginNotAllowed
	errNotAMember
	errInvalidMessage
	errPongNotReceived
	errClientEventsDisabled
	errRateLimited
)

var pusherErrors = [...]struct {
	code    int
	message string
}{
	errUnknownApplication:   {4001, "Application does not exist"},
	errOverConnectionQuota:  {4004, "Application is over connection quota"},
	errUnauthorized:         {4009, "Connection is unauthorized"},
	errOriginNotAllowed:     {4009, "Origin not allowed"},
	errNotAMember:           {4009, "The client is not a member of the specified channel."},
	errInvalidMessage:       {4200, "Invalid message format"},
	errPongNotReceived:      {4201, "Pong reply not received in time"},
	errClientEventsDisabled: {4301, "The app does not have client messaging enabled."},
	errRateLimited:          {4301, "Rate limit exceeded"},
}

func (e pusherError) code() int       { return pusherErrors[e].code }
func (e pusherError) message() string { return pusherErrors[e].message }

var errorFrames = func() []frame {
	frames := make([]frame, len(pusherErrors))
	for e := errUnknownApplication; e <= errRateLimited; e++ {
		frames[e] = internalEvent("pusher:error", `{"code":`+strconv.Itoa(e.code())+`,"message":"`+e.message()+`"}`, "")
	}

	return frames
}()

func (e pusherError) frame() frame { return errorFrames[e] }
