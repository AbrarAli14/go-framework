package sqsqueue

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/queue"
)

// emulator returns a driver for the SQS emulator in LARAVEL_TEST_SQS_URL,
// such as ElasticMQ, and skips the test when it isn't set.
func emulator(t *testing.T, cfg config.SQS, options Options) *Driver {
	t.Helper()
	endpoint := os.Getenv("LARAVEL_TEST_SQS_URL")
	if endpoint == "" {
		t.Skip("LARAVEL_TEST_SQS_URL isn't set")
	}
	cfg.Endpoint = endpoint
	cfg.Prefix = strings.TrimRight(endpoint, "/") + "/000000000000"
	cfg.Credentials = config.AWSCredentials{AccessKeyID: "key", SecretAccessKey: "secret"}

	return New(cfg, options)
}

// create creates the queue named name on the emulator.
func create(t *testing.T, d *Driver, name string) {
	t.Helper()
	in := map[string]any{"QueueName": name}
	if strings.HasSuffix(name, ".fifo") {
		in["Attributes"] = map[string]string{"FifoQueue": "true"}
	}
	if err := d.call(t.Context(), "CreateQueue", in, nil); err != nil {
		t.Fatal(err)
	}
}

func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func TestAFIFOQueueKeepsGroupsInOrderAndRefusesDelays(t *testing.T) {
	d := emulator(t, config.SQS{Suffix: "-testing"}, Options{})
	name := uniqueName("orders") + ".fifo"
	create(t, d, strings.TrimSuffix(name, ".fifo")+"-testing.fifo")

	err := d.Push(t.Context(), name, []byte(`{}`), time.Minute)
	if err == nil || !strings.Contains(err.Error(), "can't delay jobs") {
		t.Errorf("a delayed Push returned %v, want an error saying FIFO queues can't delay", err)
	}

	for _, payload := range []string{`{"n":1,"group":"customer-7"}`, `{"n":2,"group":"customer-7"}`, `{"n":3,"group":"customer-7","deduplication_id":"same"}`, `{"n":4,"group":"customer-7","deduplication_id":"same"}`} {
		if err := d.Push(t.Context(), name, []byte(payload), 0); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for range 4 {
		job, err := d.Reserve(t.Context(), []string{name})
		if err != nil {
			t.Fatal(err)
		}
		if job == nil {
			break
		}
		got = append(got, string(job.Payload()))
		if ok, err := job.Delete(t.Context()); !ok || err != nil {
			t.Fatalf("Delete returned %t, %v", ok, err)
		}
	}
	want := []string{`{"n":1,"group":"customer-7"}`, `{"n":2,"group":"customer-7"}`, `{"n":3,"group":"customer-7","deduplication_id":"same"}`}
	if !slices.Equal(got, want) {
		t.Errorf("the queue gave %q, want the group's jobs in order, with the repeated deduplication ID dropped", got)
	}
}

func TestALargePayloadOverflowsIntoTheCache(t *testing.T) {
	store := cache.New(cache.NewMemoryStore(), "")
	name := uniqueName("exports")
	large := []byte(`{"data":"` + strings.Repeat("x", maxMessage) + `"}`)

	without := emulator(t, config.SQS{}, Options{Cache: store})
	create(t, without, name)
	if err := without.Push(t.Context(), name, large, 0); err == nil || !strings.Contains(err.Error(), "SQS_OVERFLOW_ENABLED") {
		t.Errorf("Push without overflow returned %v, want an error naming SQS_OVERFLOW_ENABLED", err)
	}

	d := emulator(t, config.SQS{Overflow: true}, Options{Cache: store})
	if err := d.Push(t.Context(), name, large, 0); err != nil {
		t.Fatal(err)
	}
	job, err := d.Reserve(t.Context(), []string{name})
	if err != nil || job == nil {
		t.Fatalf("Reserve returned %v, %v", job, err)
	}
	if string(job.Payload()) != string(large) {
		t.Errorf("Reserve returned a payload of %d bytes, want the %d pushed", len(job.Payload()), len(large))
	}
}

// stoppingStore stops the worker as it reads a payload, as when SIGTERM
// arrives while the cache answers.
type stoppingStore struct {
	cache.Store
	stop context.CancelFunc
}

func (s stoppingStore) Get(ctx context.Context, key string) ([]byte, error) {
	s.stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return s.Store.Get(ctx, key)
}

func TestAJobReceivedAsTheWorkerStopsIsReturned(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	store := cache.New(stoppingStore{Store: cache.NewMemoryStore(), stop: stop}, "")
	d := emulator(t, config.SQS{Overflow: true}, Options{Cache: store})
	name := uniqueName("exports")
	create(t, d, name)
	large := []byte(`{"data":"` + strings.Repeat("x", maxMessage) + `"}`)
	if err := d.Push(t.Context(), name, large, 0); err != nil {
		t.Fatal(err)
	}

	job, err := d.Reserve(ctx, []string{name})
	if err != nil || job == nil {
		t.Fatalf("Reserve returned %v, %v, want the job SQS handed out", job, err)
	}
	if string(job.Payload()) != string(large) {
		t.Errorf("Reserve returned a payload of %d bytes, want the %d pushed", len(job.Payload()), len(large))
	}
}

func TestADelayLongerThanSQSAllowsIsSentInHops(t *testing.T) {
	d := emulator(t, config.SQS{}, Options{})

	m, err := d.message(t.Context(), "https://sqs.test/1/emails", envelope{Payload: new(`{}`)}, 40*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	var e envelope
	if err := json.Unmarshal([]byte(m.body), &e); err != nil {
		t.Fatal(err)
	}
	if want := time.Now().Add(40 * time.Minute).Unix(); m.delaySeconds != 900 || e.AvailableAt < want-2 || e.AvailableAt > want+2 {
		t.Errorf("the message waits %ds and is available at %d, want 900s and about %d", m.delaySeconds, e.AvailableAt, want)
	}

	// A message whose hop ends before its delay goes back for the rest.
	name := uniqueName("hops")
	create(t, d, name)
	early, _ := json.Marshal(envelope{Payload: new(`{"job":"later"}`), AvailableAt: time.Now().Add(2 * time.Second).Unix()})
	url, _ := d.url(t.Context(), name)
	if err := d.call(t.Context(), "SendMessage", map[string]any{"QueueUrl": url, "MessageBody": string(early)}, nil); err != nil {
		t.Fatal(err)
	}
	if job, err := d.Reserve(t.Context(), []string{name}); job != nil || err != nil {
		t.Fatalf("Reserve returned %v, %v before the delay ended, want nil", job, err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		job, err := d.Reserve(t.Context(), []string{name})
		if err != nil {
			t.Fatal(err)
		}
		if job != nil {
			if string(job.Payload()) != `{"job":"later"}` {
				t.Errorf("Reserve returned %q, want the delayed job", job.Payload())
			}
			return
		}
	}
	t.Error("the job didn't come back once its delay ended")
}

func TestAReleaseHidesAMessageAtMostTwelveHoursAfterItWasReceived(t *testing.T) {
	d := New(config.SQS{}, Options{Logger: slog.New(slog.DiscardHandler)})
	held := 9500 * time.Millisecond

	for _, c := range []struct {
		delay, held time.Duration
		want        int64
	}{
		{0, held, 0},
		{1500 * time.Millisecond, held, 2},
		{13 * time.Hour, held, 12*60*60 - 11},
		{time.Minute, 13 * time.Hour, 0},
	} {
		if got := d.releasedFor(t.Context(), c.delay, c.held); got != c.want {
			t.Errorf("releasedFor(%s, %s) = %d, want %d", c.delay, c.held, got, c.want)
		}
	}
}

func TestABodyThatIsntAnEnvelopeIsAPayload(t *testing.T) {
	for body, want := range map[string]envelope{
		`{"payload":"{\"job\":\"a\"}","group":"g"}`: {Payload: new(`{"job":"a"}`), Group: "g"},
		`{"job":"a"}`: {Payload: new(`{"job":"a"}`)},
		`not json`:    {Payload: new(`not json`)},
	} {
		got := read(body)
		if *got.Payload != *want.Payload || got.Group != want.Group {
			t.Errorf("read(%s) = %q in group %q, want %q in group %q", body, *got.Payload, got.Group, *want.Payload, want.Group)
		}
	}
}

// cloudAgent serves Laravel Cloud's agent on a Unix socket, handing out
// the messages in next and recording each result.
type cloudAgent struct {
	mu      sync.Mutex
	next    []map[string]any
	results []map[string]any
}

// tempSocketPath returns a Unix socket path inside a short temporary directory
// so macOS's 104-byte SUN_LEN limit isn't exceeded by long test names.
func tempSocketPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sqs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	return filepath.Join(dir, name)
}

func (a *cloudAgent) serve(t *testing.T) string {
	t.Helper()
	socket := tempSocketPath(t, "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch r.URL.Path {
		case "/next":
			if len(a.next) == 0 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			body, _ := json.Marshal(a.next[0])
			a.next = a.next[1:]
			_, _ = w.Write(body)
		case "/result":
			var result map[string]any
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &result)
			a.results = append(a.results, result)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	return socket
}

// cloudEvents listens on a Unix socket for Laravel Cloud's events.
func cloudEvents(t *testing.T) (address string, received func() []map[string]any) {
	t.Helper()
	socket := tempSocketPath(t, "events.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var mu sync.Mutex
	var got []map[string]any
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				lines := bufio.NewScanner(conn)
				for lines.Scan() {
					var event map[string]any
					if json.Unmarshal(lines.Bytes(), &event) != nil {
						return
					}
					mu.Lock()
					got = append(got, event)
					mu.Unlock()
				}
			}()
		}
	}()

	return "unix://" + socket, func() []map[string]any {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

func TestTheCloudAgentHandsOutJobsAndTakesTheirResults(t *testing.T) {
	agent := &cloudAgent{next: []map[string]any{
		{"messageId": "m-1", "receiptHandle": "r-1", "body": `{"job":"app.SendInvoice"}`, "attributes": map[string]any{"ApproximateReceiveCount": "2"}},
		{"messageId": "m-2", "receiptHandle": "r-2", "body": `{"job":"app.SendInvoice"}`, "attributes": map[string]any{"ApproximateReceiveCount": 1}},
	}}
	address, events := cloudEvents(t)
	d := NewCloud(config.SQS{}, config.Cloud{Agent: agent.serve(t), Events: address}, Options{Logger: slog.New(slog.DiscardHandler)})

	first, err := d.Reserve(t.Context(), []string{"emails"})
	if err != nil || first == nil || first.Attempts() != 2 || first.Queue() != "emails" {
		t.Fatalf("Reserve returned %v, %v, want the agent's first job on its second attempt", first, err)
	}
	if ok, err := first.Release(t.Context(), 1500*time.Millisecond); !ok || err != nil {
		t.Errorf("Release returned %t, %v", ok, err)
	}
	second, _ := d.Reserve(t.Context(), []string{"emails"})
	if ok, err := second.(queue.Failer).Fail(t.Context(), fmt.Errorf("sending the invoice: %w", errors.New("the mail server refused"))); !ok || err != nil {
		t.Errorf("Fail returned %t, %v", ok, err)
	}
	if job, err := d.Reserve(t.Context(), []string{"emails"}); job != nil || err != nil {
		t.Errorf("Reserve returned %v, %v from an agent with no jobs, want nil", job, err)
	}

	agent.mu.Lock()
	results := slices.Clone(agent.results)
	agent.mu.Unlock()
	want := []map[string]any{
		{"messageId": "m-1", "receiptHandle": "r-1", "status": "released", "delay": float64(2)},
		{"messageId": "m-2", "receiptHandle": "r-2", "status": "processed"},
	}
	if fmt.Sprint(results) != fmt.Sprint(want) {
		t.Errorf("the agent received %v, want %v", results, want)
	}

	var kinds []string
	var failed map[string]any
	for _, event := range events() {
		kinds = append(kinds, fmt.Sprint(event["_cloud_event"], ":", event["type"]))
		if event["_cloud_event"] == "failed_job" {
			failed = event
		}
	}
	if want := []string{"queue:started", "queue:released", "queue:started", "failed_job:<nil>", "queue:failed"}; !slices.Equal(kinds, want) {
		t.Errorf("the events were %q, want %q", kinds, want)
	}
	if failed["job_name"] != "app.SendInvoice" || failed["queue"] != "emails" || !strings.Contains(fmt.Sprint(failed["exception"]), "Caused by: the mail server refused") {
		t.Errorf("the failed job's event was %v, want its name, queue, and cause", failed)
	}
}

func TestAFailedJobEventThatCantBeSentIsAnErrorNamingTheJob(t *testing.T) {
	var logged strings.Builder
	logger := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e := newEvents("unix:///nonexistent/cloud-events.sock", Options{Logger: logger})

	e.emit(t.Context(), map[string]any{"_cloud_event": "queue", "type": "processed", "queue": "emails"})
	e.emit(t.Context(), map[string]any{"_cloud_event": "failed_job", "queue": "emails", "job_name": "app.SendInvoice"})

	lines := strings.Split(strings.TrimSpace(logged.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "level=DEBUG") || !strings.Contains(lines[1], "level=ERROR") || !strings.Contains(lines[1], "job=app.SendInvoice") || !strings.Contains(lines[1], "queue=emails") {
		t.Errorf("logged %q, want a debug line, then an error that names the job and queue", lines)
	}
}

func TestCloudFailedJobPagesAreReadByVersion(t *testing.T) {
	page, err := readPage("1", `{"data":[{"id":7,"connection":"cloud","queue":"default","payload":"{}"}],"links":{"self":"https://cloud.test/a","next":"https://cloud.test/b"}}`)
	if err != nil || len(page.Data) != 1 || string(page.Data[0].ID) != "7" || page.Links.Next != "https://cloud.test/b" {
		t.Errorf("readPage(1) returned %+v, %v", page, err)
	}
	single, err := readPage("", `{"id":"a1","connection":"cloud","queue":"emails","payload":"{}"}`)
	if err != nil || len(single.Data) != 1 || string(single.Data[0].ID) != `"a1"` || single.Links.Next != "" {
		t.Errorf("readPage() returned %+v, %v", single, err)
	}
	if _, err := readPage("2", "{}"); err == nil || err.Error() != "sqsqueue: unsupported payload version: 2" {
		t.Errorf("readPage(2) returned %v", err)
	}
}

func TestCloudEventsReconnectsOnceAfterPeerDisconnect(t *testing.T) {
	socketPath := tempSocketPath(t, "events.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	received := make(chan map[string]any, 4)
	closedFirst := make(chan struct{})
	go func() {
		first, err := listener.Accept()
		if err != nil {
			return
		}
		if line, err := bufio.NewReader(first).ReadBytes('\n'); err == nil {
			var event map[string]any
			if json.Unmarshal(line, &event) == nil {
				received <- event
			}
		}
		_ = first.Close()
		close(closedFirst)

		second, err := listener.Accept()
		if err != nil {
			return
		}
		defer second.Close()
		if line, err := bufio.NewReader(second).ReadBytes('\n'); err == nil {
			var event map[string]any
			if json.Unmarshal(line, &event) == nil {
				received <- event
			}
		}
	}()

	e := newEvents("unix://"+socketPath, Options{Logger: slog.New(slog.DiscardHandler)})
	e.emit(t.Context(), map[string]any{"_cloud_event": "queue", "type": "queued"})
	select {
	case got := <-received:
		if got["type"] != "queued" {
			t.Fatalf("first event = %v, want queued", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first event")
	}
	<-closedFirst

	e.emit(t.Context(), map[string]any{"_cloud_event": "queue", "type": "processed"})
	select {
	case got := <-received:
		if got["type"] != "processed" {
			t.Fatalf("second event = %v, want processed", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retried second event")
	}
}

func TestMultiHopDelayDoesNotDeliverEarly(t *testing.T) {
	if got, want := availableAt(time.Date(2026, 12, 7, 12, 0, 0, 805_000_000, time.UTC), 15*time.Minute+59*time.Second+995*time.Millisecond), time.Date(2026, 12, 7, 12, 16, 1, 0, time.UTC).Unix(); got != want {
		t.Errorf("availableAt sub-second = %d, want %d", got, want)
	}
	if got, want := availableAt(time.Date(2026, 12, 7, 12, 0, 0, 200_000_000, time.UTC), 15*time.Minute+59*time.Second+800*time.Millisecond), time.Date(2026, 12, 7, 12, 16, 0, 0, time.UTC).Unix(); got != want {
		t.Errorf("availableAt exact second = %d, want %d", got, want)
	}

	target := time.Date(2026, 12, 7, 12, 16, 1, 0, time.UTC).Unix()
	for _, tc := range []struct {
		now       time.Time
		available int64
		want      time.Duration
		wantSecs  int64
	}{
		{time.Date(2026, 12, 7, 12, 15, 2, 150_000_000, time.UTC), target, 58*time.Second + 850*time.Millisecond, 59},
		{time.Date(2026, 12, 7, 12, 16, 0, 900_000_000, time.UTC), target, 100 * time.Millisecond, 1},
		{time.Date(2026, 12, 7, 12, 16, 1, 0, time.UTC), target, 0, 0},
		{time.Date(2026, 12, 7, 12, 16, 0, 0, time.UTC), 0, 0, 0},
	} {
		got := remainingWait(tc.now, tc.available)
		if got != tc.want || seconds(got) != tc.wantSecs {
			t.Errorf("remainingWait(%s, %d) = %v (%ds), want %v (%ds)", tc.now.Format(time.RFC3339Nano), tc.available, got, seconds(got), tc.want, tc.wantSecs)
		}
	}

	d := New(config.SQS{}, Options{Logger: slog.New(slog.DiscardHandler)})
	for _, tc := range []struct {
		delay    time.Duration
		wantSecs int64
	}{
		{25 * time.Minute, 900},
		{58_850 * time.Millisecond, 59},
	} {
		m, err := d.message(t.Context(), "https://sqs.test/1/emails", envelope{Payload: new(`{}`), AvailableAt: target}, tc.delay, "")
		if err != nil {
			t.Fatal(err)
		}
		if m.delaySeconds != tc.wantSecs {
			t.Errorf("delaySeconds(%s) = %d, want %d", tc.delay, m.delaySeconds, tc.wantSecs)
		}
		var got envelope
		if err := json.Unmarshal([]byte(m.body), &got); err != nil {
			t.Fatal(err)
		}
		if got.AvailableAt != target {
			t.Errorf("envelope AvailableAt = %d, want preserved %d", got.AvailableAt, target)
		}
	}
}
