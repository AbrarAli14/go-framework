package httpclient_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/httpclient"
)

// echo starts a server that answers each request with its method, URL,
// chosen headers, and body.
func echo(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen", strings.Join([]string{
			r.Method,
			r.URL.RequestURI(),
			r.Header.Get("Authorization"),
			r.Header.Get("Content-Type"),
			r.Header.Get("User-Agent"),
			r.Header.Get("X-Tenant"),
		}, " | "))
		w.Write(body)
	}))
	t.Cleanup(server.Close)

	return server
}

func TestRequestsCarryTheirOptions(t *testing.T) {
	server := echo(t)
	api := httpclient.New(httpclient.Options{UserAgent: "Acme/1.0"}).BaseURL(server.URL+"/v1/").Token("secret").Header("X-Tenant", "acme")

	res, err := api.
		Query(url.Values{"page": {"2"}}).
		URLParameters("login", "../admin?x=1 #y").
		JSON(map[string]string{"name": "Taylor"}).
		Post(t.Context(), "/users/{login}/posts?sort=new")
	if err != nil {
		t.Fatal(err)
	}

	want := "POST | /v1/users/..%2Fadmin%3Fx%3D1%20%23y/posts?sort=new&page=2 | Bearer secret | application/json | Acme/1.0 | acme"
	if diff := cmp.Diff(want, res.Header.Get("X-Seen")); diff != "" {
		t.Errorf("request (-want +got):\n%s", diff)
	}
	if res.Text() != `{"name":"Taylor"}` {
		t.Errorf("body = %q", res.Text())
	}
}

func TestBaseURLsKeepTheirQueryString(t *testing.T) {
	server := echo(t)
	api := httpclient.New(httpclient.Options{}).BaseURL(server.URL + "/v1?key=secret").Query(url.Values{"page": {"2"}})

	res, err := api.Get(t.Context(), "/users?sort=new")
	if err != nil {
		t.Fatal(err)
	}

	if seen := res.Header.Get("X-Seen"); !strings.HasPrefix(seen, "GET | /v1/users?key=secret&sort=new&page=2 |") {
		t.Errorf("request = %q", seen)
	}

	// Empty and query-only URLs keep the base URL's path as given without appending a trailing slash.
	resource := httpclient.New(httpclient.Options{}).BaseURL(server.URL + "/v1/users")
	for _, tc := range []struct {
		rawURL string
		want   string
	}{
		{"", "GET | /v1/users |"},
		{"?page=2", "GET | /v1/users?page=2 |"},
		{"/", "GET | /v1/users/ |"},
	} {
		res, err := resource.Get(t.Context(), tc.rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if seen := res.Header.Get("X-Seen"); !strings.HasPrefix(seen, tc.want) {
			t.Errorf("Get(%q) sent %q, want prefix %q", tc.rawURL, seen, tc.want)
		}
	}

	// Base query parameters stay before any #fragment on the request URL.
	res, err = api.Get(t.Context(), "/docs#install")
	if err != nil {
		t.Fatal(err)
	}
	if seen := res.Header.Get("X-Seen"); !strings.HasPrefix(seen, "GET | /v1/docs?key=secret&page=2 |") {
		t.Errorf("Get(/docs#install) sent %q", seen)
	}
	if res.URL.Fragment != "install" {
		t.Errorf("Get(/docs#install) fragment = %q, want %q", res.URL.Fragment, "install")
	}
}

func TestOptionsLeaveTheTemplateAsItIs(t *testing.T) {
	server := echo(t)
	template := httpclient.New(httpclient.Options{}).BaseURL(server.URL).Query(url.Values{"a": {"1"}})
	_ = template.Query(url.Values{"a": {"2"}}).Header("X-Tenant", "acme").BasicAuth("taylor", "secret")

	res, err := template.Get(t.Context(), "/")
	if err != nil {
		t.Fatal(err)
	}

	if seen := res.Header.Get("X-Seen"); seen != "GET | /?a=1 |  |  | Laravel-Go |" {
		t.Errorf("the template changed: %q", seen)
	}
}

func TestInvalidOptionsFailTheRequest(t *testing.T) {
	client := httpclient.New(httpclient.Options{})
	tests := map[string]struct {
		client *httpclient.Client
		url    string
		want   string
	}{
		"header name":       {client.Header("bad name", "x"), "https://example.com", `"bad name" isn't a valid header name`},
		"relative URL":      {client, "/users", "isn't absolute, and the client has no base URL"},
		"scheme":            {client, "localhost:8000/users", "must start with http:// or https://"},
		"missing value":     {client.URLParameters("a", "1"), "https://example.com/{a}/{b}", "a {b} placeholder without a value"},
		"dot segment":       {client.URLParameters("login", ".."), "https://example.com/users/{login}", `the URL parameter login can't be ".."`},
		"unpaired":          {client.URLParameters("login"), "https://example.com", "names and values in pairs"},
		"attachment on raw": {client.JSON(1).Attach("f", httpclient.AttachData(nil, "a.txt")), "https://example.com", "files can't be attached to a JSON or raw body"},
		"file name":         {client.Attach("f", httpclient.AttachData(nil, "a\r\nb")), "https://example.com", "can't hold a line break"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := test.client.Get(t.Context(), test.url)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("err = %v, want it to contain %q", err, test.want)
			}
		})
	}
}

func TestReservedPlaceholdersKeepURLCharacters(t *testing.T) {
	server := echo(t)

	res, err := httpclient.New(httpclient.Options{}).URLParameters("endpoint", server.URL+"/docs", "page", "13.x").Get(t.Context(), "{+endpoint}/{page}")
	if err != nil {
		t.Fatal(err)
	}

	if seen := res.Header.Get("X-Seen"); !strings.HasPrefix(seen, "GET | /docs/13.x |") {
		t.Errorf("request = %q", seen)
	}
}

func TestFormsFilesAndMultipart(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "q3.pdf"), []byte("%PDF"), 0o644); err != nil {
		t.Fatal(err)
	}
	var form *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			r.ParseMultipartForm(1 << 20)
			form = r
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Write([]byte(r.Header.Get("Content-Type") + " " + string(body)))
	}))
	t.Cleanup(server.Close)
	client := httpclient.New(httpclient.Options{BasePath: dir})

	res, err := client.Form(url.Values{"name": {"Sara Smith"}}).Post(t.Context(), server.URL)
	if err != nil || res.Text() != "application/x-www-form-urlencoded name=Sara+Smith" {
		t.Errorf("form: %q, %v", res.Text(), err)
	}
	res, err = client.BodyFile("q3.pdf", "application/pdf").Put(t.Context(), server.URL)
	if err != nil || res.Text() != "application/pdf %PDF" {
		t.Errorf("body file: %q, %v", res.Text(), err)
	}

	_, err = client.
		Attach("report", httpclient.AttachFile("q3.pdf")).
		Attach("avatar", httpclient.AttachData([]byte("png"), "a.tmp").As("avatar.png")).
		Form(url.Values{"quarter": {"Q3"}}).
		Post(t.Context(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	report, avatar := form.MultipartForm.File["report"][0], form.MultipartForm.File["avatar"][0]
	got := []string{form.FormValue("quarter"), report.Filename, report.Header.Get("Content-Type"), avatar.Filename, avatar.Header.Get("Content-Type")}
	if diff := cmp.Diff([]string{"Q3", "q3.pdf", "application/pdf", "avatar.png", "image/png"}, got); diff != "" {
		t.Errorf("multipart form (-want +got):\n%s", diff)
	}
}

func TestStatusesAreResponsesUnlessEnsuredSuccessful(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"message":"Not found"}`))
	}))
	t.Cleanup(server.Close)
	client := httpclient.New(httpclient.Options{})

	res, err := client.Get(t.Context(), server.URL+"/users?token=secret")
	if err != nil || res.Status != 404 || !res.ClientError() || !res.Failed() || res.Successful() {
		t.Fatalf("got %+v, %v", res, err)
	}

	_, err = client.EnsureSuccessful().Get(t.Context(), server.URL+"/users?token=secret")
	var status *httpclient.StatusError
	if !errors.As(err, &status) || status.Response.Status != 404 {
		t.Fatalf("err = %v, want a status error", err)
	}
	if want := "httpclient: the request to " + server.URL + `/users returned 404 Not Found: {"message":"Not found"}`; err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
}

func TestStatusErrorsSayWhetherSendingAgainCanSucceed(t *testing.T) {
	for status, permanent := range map[int]bool{
		http.StatusBadRequest:          true,
		http.StatusNotFound:            true,
		http.StatusGone:                true,
		http.StatusUnprocessableEntity: true,
		http.StatusRequestTimeout:      false,
		http.StatusConflict:            false,
		http.StatusTooManyRequests:     false,
		http.StatusInternalServerError: false,
		http.StatusServiceUnavailable:  false,
	} {
		err := (&httpclient.Response{Status: status, URL: &url.URL{Scheme: "https", Host: "discord.com"}}).EnsureSuccessful()

		// A queued delivery stops retrying on an error with this method.
		refused, ok := errors.AsType[interface {
			error
			Permanent() bool
		}](err)
		if got := ok && refused.Permanent(); got != permanent {
			t.Errorf("a %d response is permanent = %v, want %v", status, got, permanent)
		}
	}
}

func TestJSONFailuresNameTheBody(t *testing.T) {
	res := &httpclient.Response{Status: 200, Body: []byte("<html>"), URL: &url.URL{Scheme: "https", Host: "example.com", RawQuery: "key=secret"}}
	type user struct{ Login string }

	_, err := res.JSON[user]()

	var decode *httpclient.DecodeError
	if !errors.As(err, &decode) || !strings.HasPrefix(err.Error(), "httpclient: the response from https://example.com (200) can't be decoded as httpclient_test.user (its body starts: <html>)") {
		t.Errorf("err = %v", err)
	}
}

func TestRetriesUntilASuccess(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	var statuses []int
	client := httpclient.New(httpclient.Options{}).AfterResponse(func(res *httpclient.Response) {
		statuses = append(statuses, res.Status)
	})

	started := time.Now()
	res, err := client.Retry(3, 20*time.Millisecond, 40*time.Millisecond).Get(t.Context(), server.URL)
	if err != nil || res.Status != 200 {
		t.Fatalf("got %v, %v", res, err)
	}

	if elapsed := time.Since(started); elapsed < 60*time.Millisecond {
		t.Errorf("the retries waited %s, want at least 60ms", elapsed)
	}
	if diff := cmp.Diff([]int{503, 503, 200}, statuses); diff != "" {
		t.Errorf("responses (-want +got):\n%s", diff)
	}
}

func TestRetriesReturnTheLastError(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	var seen []int
	client := httpclient.New(httpclient.Options{}).Retry(5).RetryWhen(func(err error, attempt int) bool {
		seen = append(seen, attempt)
		return attempt < 2
	})

	_, err := client.Get(t.Context(), server.URL)

	var status *httpclient.StatusError
	if !errors.As(err, &status) || status.Response.Status != 429 {
		t.Errorf("err = %v, want the last status error", err)
	}
	if attempts.Load() != 2 || !cmp.Equal(seen, []int{1, 2}) {
		t.Errorf("made %d attempts and asked about %v, want 2 and [1 2]", attempts.Load(), seen)
	}
}

func TestRetryAfterSetsTheShortestWait(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		header   string
		client   func(c *httpclient.Client) *httpclient.Client
		attempts int32
		atLeast  time.Duration
	}{
		{"seconds within the timeout", 503, "1", func(c *httpclient.Client) *httpclient.Client { return c.Timeout(5 * time.Second) }, 2, time.Second},
		{"seconds within the total timeout", 429, "1", func(c *httpclient.Client) *httpclient.Client {
			return c.Timeout(200 * time.Millisecond).TotalTimeout(3 * time.Second)
		}, 2, time.Second},
		{"a date that has passed", 503, "Mon, 01 Jan 2001 00:00:00 GMT", func(c *httpclient.Client) *httpclient.Client { return c }, 2, 0},
		{"another status", 500, "3600", func(c *httpclient.Client) *httpclient.Client { return c }, 2, 0},
		{"longer than the timeout", 429, "3600", func(c *httpclient.Client) *httpclient.Client { return c.Timeout(5 * time.Second) }, 1, 0},
		{"longer than the backoff without a timeout", 503, "1", func(c *httpclient.Client) *httpclient.Client { return c.Timeout(0) }, 1, 0},
		{"longer than the total timeout", 503, "1", func(c *httpclient.Client) *httpclient.Client {
			return c.Timeout(5 * time.Second).TotalTimeout(500 * time.Millisecond)
		}, 1, 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", test.header)
					w.WriteHeader(test.status)
				}
			}))
			t.Cleanup(server.Close)

			started := time.Now()
			res, err := test.client(httpclient.New(httpclient.Options{}).Retry(2, 10*time.Millisecond)).Get(t.Context(), server.URL)
			elapsed := time.Since(started)

			var status *httpclient.StatusError
			switch {
			case attempts.Load() != test.attempts:
				t.Errorf("made %d attempts, want %d", attempts.Load(), test.attempts)
			case test.attempts == 2 && (err != nil || res.Status != 200):
				t.Errorf("got %v, %v, want the second attempt's 200", res, err)
			case test.attempts == 1 && (!errors.As(err, &status) || status.Response.Status != test.status):
				t.Errorf("err = %v, want the first attempt's %d", err, test.status)
			case elapsed < test.atLeast || test.atLeast == 0 && elapsed > 500*time.Millisecond:
				t.Errorf("took %s, want at least %s and no long wait", elapsed, test.atLeast)
			}
		})
	}
}

func TestTotalTimeoutCutsAnAttempt(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	started := time.Now()
	_, err := httpclient.New(httpclient.Options{}).Timeout(5*time.Second).Retry(3, 10*time.Millisecond).TotalTimeout(200*time.Millisecond).Get(t.Context(), server.URL)
	elapsed := time.Since(started)

	var failed *httpclient.ConnectionError
	if !errors.As(err, &failed) || !failed.Timeout() {
		t.Errorf("err = %v, want a timeout", err)
	}
	if attempts.Load() != 1 || elapsed < 200*time.Millisecond || elapsed > time.Second {
		t.Errorf("made %d attempts in %s, want one cut at 200ms", attempts.Load(), elapsed)
	}
}

func TestTimeoutsAreConnectionErrors(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	_, err := httpclient.New(httpclient.Options{}).Timeout(50*time.Millisecond).Get(t.Context(), server.URL+"/slow?key=secret")

	var failed *httpclient.ConnectionError
	if !errors.As(err, &failed) || !failed.Timeout() || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if want := "httpclient: the request to " + server.URL + "/slow failed: it timed out"; err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
}

func TestAContextEndedWithACauseMatchesBoth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	slow := errors.New("routing: GET /probe took longer than 100ms to answer")

	for name, client := range map[string]*httpclient.Client{
		"waiting for a response": httpclient.New(httpclient.Options{}),
		"waiting to retry":       httpclient.New(httpclient.Options{}).Timeout(50*time.Millisecond).Retry(2, time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			time.AfterFunc(100*time.Millisecond, func() { cancel(slow) })

			_, err := client.Get(ctx, server.URL)
			if _, ok := errors.AsType[*httpclient.ConnectionError](err); !ok || !errors.Is(err, context.Canceled) || !errors.Is(err, slow) {
				t.Errorf("err = %v, want a connection error matching context.Canceled and the cause", err)
			}
			if want := "httpclient: the request to " + server.URL + " failed: " + slow.Error(); err.Error() != want {
				t.Errorf("message = %q, want %q", err, want)
			}
		})
	}
}

func TestUnreachableHostsAreConnectionErrors(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	_, err := httpclient.New(httpclient.Options{}).Get(t.Context(), server.URL)

	var failed *httpclient.ConnectionError
	if !errors.As(err, &failed) || failed.Timeout() {
		t.Errorf("err = %v, want a connection error", err)
	}
}

func TestConnectTimeoutsReuseConnections(t *testing.T) {
	var accepted atomic.Int32
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	client := httpclient.New(httpclient.Options{})

	before := runtime.NumGoroutine()
	for range 20 {
		if _, err := client.ConnectTimeout(5*time.Second).Get(t.Context(), server.URL); err != nil {
			t.Fatal(err)
		}
	}

	if accepted.Load() != 1 {
		t.Errorf("opened %d connections, want 1", accepted.Load())
	}
	if after := runtime.NumGoroutine(); after > before+5 {
		t.Errorf("goroutines grew from %d to %d", before, after)
	}
}

func TestConnectTimeoutsLimitDialing(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	_, err := httpclient.New(httpclient.Options{}).ConnectTimeout(time.Nanosecond).Get(t.Context(), server.URL)

	var failed *httpclient.ConnectionError
	if !errors.As(err, &failed) || !failed.Timeout() {
		t.Errorf("err = %v, want a timeout", err)
	}
}

func TestStreamsTimeOutOnlyWhileWaiting(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 4 {
			io.WriteString(w, "data: "+string(rune('a'+i))+"\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(30 * time.Millisecond)
		}
		// Then it stalls.
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	res, err := httpclient.New(httpclient.Options{}).Timeout(80*time.Millisecond).Stream(t.Context(), http.MethodGet, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	var data []string
	var streamErr error
	for event, err := range httpclient.Events(res.Body) {
		if err != nil {
			streamErr = err
			break
		}
		data = append(data, event.Data)
	}

	if diff := cmp.Diff([]string{"a", "b", "c", "d"}, data); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
	var failed *httpclient.ConnectionError
	if !errors.As(streamErr, &failed) || !failed.Timeout() {
		t.Errorf("err = %v, want a timeout once the stream stalls", streamErr)
	}
}

func TestFailedStreamsKeepTheStartOfTheirBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(strings.Repeat("x", 20<<10)))
	}))
	t.Cleanup(server.Close)

	_, err := httpclient.New(httpclient.Options{}).EnsureSuccessful().Stream(t.Context(), http.MethodGet, server.URL)

	var status *httpclient.StatusError
	if !errors.As(err, &status) || len(status.Response.Body) != 8<<10 {
		t.Errorf("err = %v, want a status error with 8 KiB of the body", err)
	}
}

func TestHooksSeeEachRequestAndResponse(t *testing.T) {
	server := echo(t)
	client := httpclient.New(httpclient.Options{}).BeforeSending(func(req *http.Request) error {
		if req.URL.Host == strings.TrimPrefix(server.URL, "http://") {
			req.Header.Set("X-Tenant", "acme")
		}
		return nil
	})

	res, err := client.Get(t.Context(), server.URL)
	if err != nil || !strings.HasSuffix(res.Header.Get("X-Seen"), "| acme") {
		t.Errorf("got %q, %v", res.Header.Get("X-Seen"), err)
	}

	refused := errors.New("refused")
	_, err = client.Retry(3).BeforeSending(func(*http.Request) error { return refused }).Get(t.Context(), server.URL)
	if !errors.Is(err, refused) {
		t.Errorf("err = %v, want the hook's error", err)
	}
}

func TestRedirectPolicy(t *testing.T) {
	server := httptest.NewServer(http.RedirectHandler("/elsewhere", http.StatusFound))
	t.Cleanup(server.Close)

	res, err := httpclient.New(httpclient.Options{}).CheckRedirect(func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}).Get(t.Context(), server.URL)

	if err != nil || res.Status != 302 || !res.Redirect() {
		t.Errorf("got %v, %v, want the redirect itself", res, err)
	}
}

func TestEventsFollowTheSpecification(t *testing.T) {
	body := "\uFEFFevent: added\r\n: a comment\r\nid: 7\r\ndata: first\r\ndata:second\r\n\r\ndata\n\nevent: ignored\n\ndata: unfinished"

	var events []httpclient.Event
	for event, err := range httpclient.Events(strings.NewReader(body)) {
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}

	want := []httpclient.Event{{Name: "added", Data: "first\nsecond", ID: "7"}, {Data: "", ID: "7"}}
	if diff := cmp.Diff(want, events); diff != "" {
		t.Errorf("events (-want +got):\n%s", diff)
	}
}

func TestJSONVerbsDecodeSuccessfulResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		json.MarshalWrite(w, map[string]string{"seen": r.Method + " " + r.URL.RequestURI() + " " + string(body)})
	}))
	t.Cleanup(server.Close)
	api := httpclient.New(httpclient.Options{}).BaseURL(server.URL).QueryParam("page", "2")
	taylor := api.JSON(map[string]string{"name": "Taylor"})
	type seen struct {
		Seen string `json:"seen"`
	}

	tests := map[string]func() (seen, error){
		"GET /items?filter=active&page=2 ": func() (seen, error) {
			return api.QueryParam("filter", "active").GetJSON[seen](t.Context(), "/items")
		},
		`POST /items?page=2 {"name":"Taylor"}`:  func() (seen, error) { return taylor.PostJSON[seen](t.Context(), "/items") },
		`PUT /items?page=2 {"name":"Taylor"}`:   func() (seen, error) { return taylor.PutJSON[seen](t.Context(), "/items") },
		`PATCH /items?page=2 {"name":"Taylor"}`: func() (seen, error) { return taylor.PatchJSON[seen](t.Context(), "/items") },
		"DELETE /items?page=2 ":                 func() (seen, error) { return api.DeleteJSON[seen](t.Context(), "/items") },
	}
	for want, send := range tests {
		if got, err := send(); err != nil || got.Seen != want {
			t.Errorf("got %q, %v, want %q", got.Seen, err, want)
		}
	}

	if _, err := api.GetJSON[seen](t.Context(), "/missing"); !errors.As(err, new(*httpclient.StatusError)) {
		t.Errorf("GetJSON of a 404 = %v, want a status error", err)
	}
}

func TestRedactURLOmitsPathFromDebugLogsAndErrors(t *testing.T) {
	const secret = "SECRET_TOKEN_9876"
	var seenPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		switch {
		case strings.Contains(r.URL.Path, "/fail"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "denied")
		case strings.Contains(r.URL.Path, "/bad-json"):
			_, _ = io.WriteString(w, "not json")
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	t.Cleanup(server.Close)

	var logs bytes.Buffer
	base := httpclient.New(httpclient.Options{
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	redacted := base.RedactURL()

	// The actual request still receives the full path.
	if _, err := redacted.Post(t.Context(), server.URL+"/webhooks/"+secret); err != nil {
		t.Fatalf("Post failed: %v", err)
	}
	if seenPath != "/webhooks/"+secret {
		t.Fatalf("server saw path %q, want %q", seenPath, "/webhooks/"+secret)
	}

	// StatusError omits the path.
	_, err := redacted.EnsureSuccessful().Post(t.Context(), server.URL+"/fail/"+secret)
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), server.URL+" returned 403") {
		t.Errorf("StatusError = %v, want origin %s without %s", err, server.URL, secret)
	}

	// DecodeError omits the path.
	res, err := redacted.Post(t.Context(), server.URL+"/bad-json/"+secret)
	if err != nil {
		t.Fatalf("Post /bad-json failed: %v", err)
	}
	_, err = res.JSON[map[string]string]()
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), server.URL+" (200)") {
		t.Errorf("DecodeError = %v, want origin %s without %s", err, server.URL, secret)
	}

	// ConnectionError omits the path.
	closed := httptest.NewServer(http.NewServeMux())
	closedURL := closed.URL
	closed.Close()
	_, err = redacted.Post(t.Context(), closedURL+"/webhooks/"+secret)
	var connErr *httpclient.ConnectionError
	if !errors.As(err, &connErr) {
		t.Fatalf("Post to closed server returned %v, want *ConnectionError", err)
	}
	if connErr.URL != closedURL || strings.Contains(connErr.Error(), secret) {
		t.Errorf("ConnectionError.URL = %q (%v), want %q without %s", connErr.URL, connErr, closedURL, secret)
	}

	// Invalid URLs omit the path even when parsing fails.
	for _, invalid := range []string{
		"ftp://hooks.example.com/services/" + secret,
		"hooks.example.com/services/" + secret,
		"https:///services/" + secret,
		"https://hooks.example.com/services/" + secret + "\x7f",
	} {
		_, err = redacted.Post(t.Context(), invalid)
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("Post(%q) error = %v, want non-nil without %s", invalid, err, secret)
		}
	}

	// Debug logs omit the path across all redacted requests.
	if got := logs.String(); strings.Contains(got, secret) {
		t.Errorf("debug logs leaked secret path:\n%s", got)
	}

	// Non-redacted requests on the parent client still keep their path.
	logs.Reset()
	if _, err := base.Post(t.Context(), server.URL+"/public/path"); err != nil {
		t.Fatalf("unredacted Post failed: %v", err)
	}
	if got := logs.String(); !strings.Contains(got, server.URL+"/public/path") {
		t.Errorf("unredacted debug log = %q, want %s/public/path", got, server.URL)
	}
}
