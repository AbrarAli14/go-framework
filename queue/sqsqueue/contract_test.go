package sqsqueue_test

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/queue/sqsqueue"
	"go.laravel.com/queuetest"
)

// creating is a driver that creates each queue before its first use,
// since the driver, like Laravel, expects the queues to exist.
type creating struct {
	*sqsqueue.Driver
	t       *testing.T
	mu      sync.Mutex
	created map[string]bool
}

func (c *creating) ensure(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.created[name] {
		if err := c.CreateQueue(c.t.Context(), name); err != nil {
			c.t.Fatal(err)
		}
		c.created[name] = true
	}
}

func (c *creating) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	c.ensure(name)
	return c.Driver.Push(ctx, name, payload, delay)
}

func (c *creating) PushBulk(ctx context.Context, name string, payloads [][]byte) error {
	c.ensure(name)
	return c.Driver.PushBulk(ctx, name, payloads)
}

func (c *creating) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	for _, name := range queues {
		c.ensure(name)
	}
	return c.Driver.Reserve(ctx, queues)
}

func (c *creating) Clear(ctx context.Context, name string) (int64, error) {
	c.ensure(name)
	return c.Driver.Clear(ctx, name)
}

func (c *creating) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	c.ensure(name)
	return c.Driver.Sizes(ctx, name)
}

// emulator returns the settings of the SQS emulator in
// LARAVEL_TEST_SQS_URL, and skips the test when it isn't set.
func emulator(t *testing.T) config.SQS {
	t.Helper()
	endpoint := os.Getenv("LARAVEL_TEST_SQS_URL")
	if endpoint == "" {
		t.Skip("LARAVEL_TEST_SQS_URL isn't set")
	}

	return config.SQS{
		Endpoint:    endpoint,
		Prefix:      strings.TrimRight(endpoint, "/") + "/000000000000",
		Credentials: config.AWSCredentials{AccessKeyID: "key", SecretAccessKey: "secret"},
	}
}

func TestTheDriverKeepsTheDriverContract(t *testing.T) {
	d := sqsqueue.New(emulator(t), sqsqueue.Options{})

	// A standard queue keeps order only as best it can.
	queuetest.TestDriver(t, &creating{Driver: d, t: t, created: map[string]bool{}}, queuetest.Unordered())
}

var ran struct {
	sync.Mutex
	notes map[string][]string
}

func note(key, what string) {
	ran.Lock()
	defer ran.Unlock()
	if ran.notes == nil {
		ran.notes = map[string][]string{}
	}
	ran.notes[key] = append(ran.notes[key], what)
}

func noted(key string) []string {
	ran.Lock()
	defer ran.Unlock()

	return slices.Clone(ran.notes[key])
}

type noteJob struct{ Key, Note string }

func (j noteJob) Handle(ctx context.Context) error {
	note(j.Key, j.Note)
	return nil
}

type failingJob struct{ Key string }

func (failingJob) JobOptions() queue.Options { return queue.Options{Tries: 1} }

func (j failingJob) Handle(ctx context.Context) error {
	note(j.Key, "ran")
	return fmt.Errorf("the invoice service is down: %w", os.ErrDeadlineExceeded)
}

func (j failingJob) Failed(ctx context.Context, err error) error {
	note(j.Key, "failed")
	return nil
}

// emulatorConfig returns an application's configuration whose connection
// keeps its jobs on the emulator, in a queue of its own that exists.
func emulatorConfig(t *testing.T, connection string) *config.Config {
	t.Helper()
	sqs := emulator(t)
	cfg := laraveltest.Config()
	name := fmt.Sprintf("app-%d", time.Now().UnixNano())
	if err := sqsqueue.New(sqs, sqsqueue.Options{}).CreateQueue(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	c := cfg.Queue.Connections[connection]
	c.Driver, c.Queue, c.SQS = connection, name, sqs
	cfg.Queue.Connections[connection] = c
	cfg.Queue.Default = connection

	return cfg
}

func TestTheWorkerRunsTheJobsOnAnSQSQueue(t *testing.T) {
	cfg := emulatorConfig(t, "sqs")
	client := laraveltest.New(t, laravel.Options{Config: cfg, Jobs: []any{noteJob{}}})
	q := queue.From(client.Context())

	key := t.Name()
	if _, err := q.Bulk(t.Context(), noteJob{Key: key, Note: "a"}, noteJob{Key: key, Note: "b"}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Delay(time.Hour).Dispatch(t.Context(), noteJob{Key: key, Note: "later"}); err != nil {
		t.Fatal(err)
	}

	client.Command("queue:work --stop-when-empty").AssertSuccessful().
		AssertErrorOutputContains("Processing jobs from `sqs:" + cfg.Queue.Connections["sqs"].Queue + "`.")
	got := noted(key)
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("the worker ran %q, want a and b, and not the delayed job", got)
	}
}

func TestLaravelCloudKeepsTheJobsThatFailForGood(t *testing.T) {
	cfg := emulatorConfig(t, "cloud")
	dir, err := os.MkdirTemp("", "sqs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "events.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	events := make(chan map[string]any, 100)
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
					if json.Unmarshal(lines.Bytes(), &event) == nil {
						events <- event
					}
				}
			}()
		}
	}()
	cloud := cfg.Queue.Connections["cloud"]
	cloud.Cloud.Events = "unix://" + socket
	cfg.Queue.Connections["cloud"] = cloud
	// The application keeps failed jobs, so the test sees that a job
	// Laravel Cloud kept doesn't go to its table too.
	cfg.Database.URL = "sqlite://" + filepath.Join(t.TempDir(), "database.sqlite")
	conn, err := db.Open(db.Config{URL: cfg.Database.URL}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Schema().Create(t.Context(), "failed_jobs", func(table *db.Blueprint) {
		table.ID()
		table.String("job_id").Unique()
		table.String("connection")
		table.String("queue")
		table.LongText("payload")
		table.LongText("error")
		table.Timestamp("failed_at")
	})
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	client := laraveltest.New(t, laravel.Options{Config: cfg, Jobs: []any{failingJob{}}, Drivers: []db.Driver{sqlite.Driver}, Logger: slog.New(slog.DiscardHandler)})

	key := t.Name()
	if _, err := queue.Dispatch(client.Context(), failingJob{Key: key}); err != nil {
		t.Fatal(err)
	}
	client.Command("queue:work --stop-when-empty").AssertSuccessful()

	if got := noted(key); !slices.Equal(got, []string{"ran", "failed"}) {
		t.Errorf("noted %q, want one run and the Failed method", got)
	}
	client.AssertDatabaseCount("failed_jobs", 0)
	var kinds []string
	var failed map[string]any
	for len(kinds) < 4 {
		select {
		case event := <-events:
			kinds = append(kinds, fmt.Sprint(event["_cloud_event"], ":", event["type"]))
			if event["_cloud_event"] == "failed_job" {
				failed = event
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Laravel Cloud received %q, want queued, started, the failed job, and failed", kinds)
		}
	}
	if want := []string{"queue:queued", "queue:started", "failed_job:<nil>", "queue:failed"}; !slices.Equal(kinds, want) {
		t.Errorf("Laravel Cloud received %q, want %q", kinds, want)
	}
	// The preview names the type that fmt.Errorf wraps, not *fmt.wrapError.
	preview := "*poll.DeadlineExceededError: the invoice service is down: i/o timeout"
	if failed["exception_preview"] != preview || failed["exception"] != preview+"\nCaused by: i/o timeout" || !strings.HasSuffix(fmt.Sprint(failed["job_name"]), "failingJob") {
		t.Errorf("the failed job's event was %v, want its error and name", failed)
	}
	if id, ok := failed["exception_id"]; ok {
		t.Errorf("the failed job's event has the exception ID %v, want none", id)
	}
}
