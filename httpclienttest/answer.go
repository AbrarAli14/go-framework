package httpclienttest

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"go.laravel.com/httpclient"
	"go.laravel.com/internal/fake"
)

// Answer produces a fake response or error for an outgoing [Request]. Build
// one with [Status], [Text], [JSON], [NewSequence], [FailedConnection], or
// [AnswerFunc].
type Answer interface {
	answer(req *Request) (Response, error)
}

// Response is a scripted HTTP response returned by a [Fake]. Construct one
// with [Status], [Text], or [JSON], then customize it with
// [Response.WithStatus], [Response.WithHeader], and [Response.WithBody].
type Response struct {
	status int
	header http.Header
	body   []byte
}

// Status returns an empty [Response] with the given HTTP status code.
func Status(status int) Response {
	return Response{status: status, header: http.Header{}}
}

// Text returns a 200 OK [Response] with body as its response body.
func Text(body string) Response {
	return Status(http.StatusOK).WithBody([]byte(body))
}

// JSON returns a 200 OK [Response] with Content-Type set to application/json
// and body encoded as JSON. It panics if body cannot be marshaled to JSON.
func JSON(body any) Response {
	encoded, err := json.Marshal(body)
	if err != nil {
		panic(fmt.Sprintf("httpclienttest: the fake JSON body can't be encoded: %v", err))
	}

	return Status(http.StatusOK).WithHeader("Content-Type", "application/json").WithBody(encoded)
}

// WithStatus returns a copy of r with its HTTP status code set to status.
func (r Response) WithStatus(status int) Response {
	r.status = status

	return r
}

// WithHeader returns a copy of r with header name set to value, replacing any
// existing value for that header.
func (r Response) WithHeader(name, value string) Response {
	header := r.header.Clone()
	if header == nil {
		header = http.Header{}
	}
	header.Set(name, value)
	r.header = header

	return r
}

// WithBody returns a copy of r with its response body replaced by body.
func (r Response) WithBody(body []byte) Response {
	r.body = body

	return r
}

func (r Response) answer(*Request) (Response, error) {
	return r, nil
}

// FailedConnection returns an [Answer] that simulates a network connection
// failure, as if the remote host were unreachable. The outgoing request fails
// with [*httpclient.ConnectionError].
func FailedConnection() Answer {
	return failedConnection{}
}

type failedConnection struct{}

func (failedConnection) answer(*Request) (Response, error) {
	return Response{}, errors.New("the connection failed (faked)")
}

// AnswerFunc adapts a function to an [Answer] when the fake response depends
// on the incoming [Request]:
//
//	httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
//		if req.HasHeader("Authorization", "Bearer secret") {
//			return httpclienttest.Status(200)
//		}
//		return httpclienttest.Status(401)
//	})
type AnswerFunc func(req *Request) Answer

func (f AnswerFunc) answer(req *Request) (Response, error) {
	return f(req).answer(req)
}

// Sequence answers successive matching requests with each [Answer] in order.
// Create one with [NewSequence]. Sequence is safe for concurrent use.
type Sequence struct {
	answers fake.Sequence[Answer]
}

// NewSequence returns a [Sequence] that serves answers in order, such as
// failing twice before succeeding:
//
//	httpclienttest.NewSequence(
//		httpclienttest.FailedConnection(),
//		httpclienttest.Status(503),
//		httpclienttest.JSON(user),
//	)
//
// Once all answers are consumed, further requests fail with
// [httpclient.ErrNotFaked] unless a fallback is configured with
// [Sequence.WhenEmpty].
func NewSequence(answers ...Answer) *Sequence {
	s := &Sequence{}
	s.answers.Add(answers...)

	return s
}

// WhenEmpty configures answer as the fallback response once every answer in s
// has been consumed, instead of failing with [httpclient.ErrNotFaked], and
// returns s for chaining.
func (s *Sequence) WhenEmpty(answer Answer) *Sequence {
	s.answers.WhenEmpty(answer)

	return s
}

func (s *Sequence) answer(req *Request) (Response, error) {
	next := s.answers.Next()
	if next == nil {
		return Response{}, fmt.Errorf("%w: the fake sequence for %s %s has no answers left: add more, or one for WhenEmpty", httpclient.ErrNotFaked, req.Method, req.URL)
	}

	return next.answer(req)
}
