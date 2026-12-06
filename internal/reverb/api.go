package reverb

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The HTTP API that applications publish events through and read channel
// details from. Each request carries a signature made with the
// application's secret.

// signatureTolerance is how far a request's auth_timestamp may be from the
// server's clock, in seconds.
const signatureTolerance = 600

// A signedRequest is a request whose signature matches its application's
// secret.
type signedRequest struct {
	app   *app
	r     *http.Request
	query url.Values
	body  []byte
}

// signed verifies each request's signature before handle answers it. The
// signature covers the path without the server's prefix, which is how the
// application's broadcaster signs it.
func (s *server) signed(prefix string, maxBody int64, handle func(http.ResponseWriter, *signedRequest)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("app")
		a := s.byID(id)
		if a == nil {
			http.Error(w, "No matching application for ID ["+id+"].", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				http.Error(w, "The request body is too large.", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "The request body couldn't be read.", http.StatusBadRequest)
			}
			return
		}
		// A malformed pair doesn't stop the others being read, and the
		// signature then decides.
		query, _ := url.ParseQuery(r.URL.RawQuery)
		path := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
		if !verify(a.settings.Secret, r.Method, path, query, body, time.Now().Unix()) {
			http.Error(w, "Authentication signature invalid.", http.StatusUnauthorized)
			return
		}

		handle(w, &signedRequest{app: a, r: r, query: query, body: body})
	})
}

// verify reports whether the request's auth_signature signs its method,
// path, and query, with the body's MD5 standing in for the body, and its
// auth_timestamp is recent.
func verify(secret, method, path string, query url.Values, body []byte, now int64) bool {
	keys := make([]string, 0, len(query)+1)
	for key := range query {
		switch key {
		case "auth_signature", "body_md5", "appId", "appKey", "channelName":
		default:
			keys = append(keys, key)
		}
	}
	var digest string
	if len(body) > 0 {
		sum := md5.Sum(body)
		digest = hex.EncodeToString(sum[:])
		keys = append(keys, "body_md5")
	}
	slices.Sort(keys)

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = io.WriteString(mac, method+"\n"+path+"\n")
	for i, key := range keys {
		value := query.Get(key)
		if key == "body_md5" {
			value = digest
		}
		if i > 0 {
			_, _ = io.WriteString(mac, "&")
		}
		_, _ = io.WriteString(mac, key+"="+value)
	}
	expected := hex.AppendEncode(nil, mac.Sum(nil))
	timestamp, err := strconv.ParseInt(query.Get("auth_timestamp"), 10, 64)
	recent := err == nil && max(now-timestamp, timestamp-now) <= signatureTolerance

	return hmac.Equal(expected, []byte(query.Get("auth_signature"))) && recent
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// decodeObject reads body, a JSON object, into fields. When body isn't one,
// it answers with a 400 and returns false.
func decodeObject(w http.ResponseWriter, body []byte, fields any) bool {
	if !isObject(body) || json.Unmarshal(body, fields, lenient) != nil {
		http.Error(w, "The request body must be a JSON object.", http.StatusBadRequest)
		return false
	}

	return true
}

// An event is the body of a request to publish an event. Each field is the
// JSON value the application sent, or nil when it sent none.
type event struct {
	Name     jsontext.Value `json:"name"`
	Data     jsontext.Value `json:"data"`
	Channels jsontext.Value `json:"channels"`
	Channel  jsontext.Value `json:"channel"`
	SocketID jsontext.Value `json:"socket_id"`
	Info     jsontext.Value `json:"info"`
}

// events answers POST /apps/{app}/events, which publishes an event to one or
// more channels.
func events(w http.ResponseWriter, r *signedRequest) {
	var body event
	if !decodeObject(w, r.body, &body) {
		return
	}
	var errs fieldErrors
	errs.requireString(body.Name, "name")
	errs.requireString(body.Data, "data")
	channels := errs.channels(body.Channels, body.Channel)
	errs.optionalString(body.SocketID, "socket_id")
	errs.optionalString(body.Info, "info")
	if errs.respond(w) {
		return
	}

	name, _ := stringValue(body.Name)
	socket, _ := stringValue(body.SocketID)
	r.app.publish(name, body.Name, body.Data, channels, socket)

	info, ok := stringValue(body.Info)
	if !ok {
		writeJSON(w, http.StatusOK, []byte("{}"))
		return
	}
	details := r.app.info(channels, parseInfo(info))
	o := newObject([]byte(`{"channels":`))
	for i, channel := range channels {
		if slices.Index(channels, channel) == i {
			o.key(channel)
			o.b = append(o.b, details[i]...)
		}
	}
	writeJSON(w, http.StatusOK, append(o.end(), '}'))
}

// batchEvents answers POST /apps/{app}/batch_events, which publishes several
// events, each to one channel.
func batchEvents(w http.ResponseWriter, r *signedRequest) {
	var body struct {
		Batch jsontext.Value `json:"batch"`
	}
	if !decodeObject(w, r.body, &body) {
		return
	}
	var errs fieldErrors
	var batch []jsontext.Value
	switch {
	case body.Batch == nil:
		errs.add("batch", "The batch field is required.")
	case body.Batch[0] != '[' || json.Unmarshal(body.Batch, &batch, lenient) != nil:
		errs.add("batch", "The batch field must be an array.")
	}

	items := make([]event, len(batch))
	for i, value := range batch {
		item := &items[i]
		if isObject(value) {
			_ = json.Unmarshal(value, item, lenient)
		}
		prefix := "batch." + strconv.Itoa(i)
		errs.requireString(item.Name, prefix+".name")
		errs.requireString(item.Data, prefix+".data")
		switch _, ok := stringValue(item.Channel); {
		case ok:
		case item.Channel == nil || item.Channel[0] == 'n':
			errs.add(prefix+".channel", "The "+prefix+".channel field is required when channels is not present.")
		default:
			errs.add(prefix+".channel", "The "+prefix+".channel field must be a string.")
		}
		errs.optionalString(item.SocketID, prefix+".socket_id")
		errs.optionalString(item.Info, prefix+".info")
	}
	if errs.respond(w) {
		return
	}

	results := make([][]byte, len(items))
	answered := false
	for i, item := range items {
		name, _ := stringValue(item.Name)
		channel, _ := stringValue(item.Channel)
		socket, _ := stringValue(item.SocketID)
		channels := []string{channel}
		r.app.publish(name, item.Name, item.Data, channels, socket)
		if info, ok := stringValue(item.Info); ok {
			results[i], answered = r.app.info(channels, parseInfo(info))[0], true
		}
	}

	if !answered {
		writeJSON(w, http.StatusOK, []byte(`{"batch":{}}`))
		return
	}
	b := []byte(`{"batch":[`)
	for i, details := range results {
		if i > 0 {
			b = append(b, ',')
		}
		if details == nil {
			details = []byte("{}")
		}
		b = append(b, details...)
	}
	writeJSON(w, http.StatusOK, append(b, "]}"...))
}

// channels answers GET /apps/{app}/channels with the channels that have
// subscribers, or those whose names start with filter_by_prefix.
func channels(w http.ResponseWriter, r *signedRequest) {
	want := parseInfo(r.query.Get("info"))
	o := newObject([]byte(`{"channels":`))
	for _, channel := range r.app.channels(r.query.Get("filter_by_prefix"), want) {
		o.key(channel.name)
		o.b = append(o.b, channel.details...)
	}
	writeJSON(w, http.StatusOK, append(o.end(), '}'))
}

// channelDetails answers GET /apps/{app}/channels/{channel} with one
// channel's details.
func channelDetails(w http.ResponseWriter, r *signedRequest) {
	want := parseInfo(r.query.Get("info"))
	want.occupied = true
	writeJSON(w, http.StatusOK, r.app.info([]string{r.r.PathValue("channel")}, want)[0])
}

// channelUsers answers GET /apps/{app}/channels/{channel}/users with the user
// IDs subscribed to a presence channel.
func channelUsers(w http.ResponseWriter, r *signedRequest) {
	ids, failure := r.app.users(r.r.PathValue("channel"))
	switch failure {
	case usersNotFound:
		writeJSON(w, http.StatusNotFound, []byte("{}"))
		return
	case usersNotPresence:
		writeJSON(w, http.StatusBadRequest, []byte("{}"))
		return
	}

	b := []byte(`{"users":[`)
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(append(append(b, `{"id":`...), id...), '}')
	}
	writeJSON(w, http.StatusOK, append(b, "]}"...))
}

// connections answers GET /apps/{app}/connections with how many connections
// are subscribed to a channel.
func connections(w http.ResponseWriter, r *signedRequest) {
	b := strconv.AppendInt([]byte(`{"connections":`), r.app.subscribed.Load(), 10)
	writeJSON(w, http.StatusOK, append(b, '}'))
}

// terminateUser answers POST /apps/{app}/users/{user}/terminate_connections
// by closing every connection of a presence member.
func terminateUser(w http.ResponseWriter, r *signedRequest) {
	r.app.terminateUser(r.r.PathValue("user"))
	writeJSON(w, http.StatusOK, []byte("{}"))
}

// health answers GET /up for as long as the server runs.
func health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []byte(`{"health":"OK"}`))
}

// fieldErrors are validation errors for an event's fields, in the shape and
// wording of a 422 response from Laravel's validator.
type fieldErrors struct {
	fields   []string
	messages map[string][]string
}

func (e *fieldErrors) add(field, message string) {
	if e.messages == nil {
		e.messages = map[string][]string{}
	}
	if _, ok := e.messages[field]; !ok {
		e.fields = append(e.fields, field)
	}
	e.messages[field] = append(e.messages[field], message)
}

func (e *fieldErrors) requireString(v jsontext.Value, field string) {
	switch s, ok := stringValue(v); {
	case ok && s != "":
	case ok || v == nil || v[0] == 'n':
		e.add(field, "The "+label(field)+" field is required.")
	default:
		e.add(field, "The "+label(field)+" field must be a string.")
	}
}

func (e *fieldErrors) optionalString(v jsontext.Value, field string) {
	if v != nil && v[0] != '"' {
		e.add(field, "The "+label(field)+" field must be a string.")
	}
}

// channels returns the event's channels list, or its single channel.
func (e *fieldErrors) channels(list, single jsontext.Value) []string {
	switch {
	case list != nil:
		var values []jsontext.Value
		if list[0] != '[' || json.Unmarshal(list, &values, lenient) != nil {
			e.add("channels", "The channels field must be an array.")
			return nil
		}
		names := make([]string, 0, len(values))
		for i, value := range values {
			name, ok := stringValue(value)
			if !ok {
				field := "channels." + strconv.Itoa(i)
				e.add(field, "The "+field+" field must be a string.")
				continue
			}
			names = append(names, name)
		}

		return names
	case single != nil:
		name, ok := stringValue(single)
		if !ok {
			e.add("channel", "The channel field must be a string.")
			return nil
		}

		return []string{name}
	}

	e.add("channels", "The channels field is required when channel is not present.")
	e.add("channel", "The channel field is required when channels is not present.")

	return nil
}

// respond answers with the errors, if there are any, and reports whether it
// did.
func (e *fieldErrors) respond(w http.ResponseWriter) bool {
	if len(e.fields) == 0 {
		return false
	}
	o := newObject(nil)
	for _, field := range e.fields {
		o.key(field)
		o.b = append(o.b, '[')
		for i, message := range e.messages[field] {
			if i > 0 {
				o.b = append(o.b, ',')
			}
			o.b = quote(o.b, message)
		}
		o.b = append(o.b, ']')
	}
	writeJSON(w, http.StatusUnprocessableEntity, o.end())

	return true
}

// label returns a field's name as a validation message says it, with spaces
// for underscores.
func label(field string) string {
	return strings.ReplaceAll(field, "_", " ")
}
