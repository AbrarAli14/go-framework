package redisqueue_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"go.laravel.com/queue/redisqueue"
	"go.laravel.com/queuetest"
)

// client connects to the Redis server in LARAVEL_TEST_REDIS_URL, and
// skips the test when it isn't set.
func client(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("LARAVEL_TEST_REDIS_URL")
	if url == "" {
		t.Skip("LARAVEL_TEST_REDIS_URL isn't set")
	}
	options, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	options.ContextTimeoutEnabled = true
	c := redis.NewClient(options)
	t.Cleanup(func() { _ = c.Close() })

	return c
}

func driver(t *testing.T, blockFor time.Duration) *redisqueue.Driver {
	return redisqueue.New(client(t), blockFor)
}

func TestTheDriverKeepsTheDriverContract(t *testing.T) {
	queuetest.TestDriver(t, driver(t, 0))
}

func TestABlockedWorkerTakesAJobAsSoonAsItsPushed(t *testing.T) {
	d := driver(t, 5*time.Second)
	name := "blocking:" + time.Now().Format(time.RFC3339Nano)

	pushed := make(chan time.Time, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		pushed <- time.Now()
		if err := d.Push(context.Background(), name, []byte("job"), 0); err != nil {
			t.Error(err)
		}
	}()

	job, err := d.Reserve(t.Context(), []string{name})
	took := time.Now()
	if err != nil || job == nil || string(job.Payload()) != "job" {
		t.Fatalf("Reserve returned %v, %v, want the pushed job", job, err)
	}
	if wait := took.Sub(<-pushed); wait > time.Second {
		t.Errorf("Reserve took the job %s after it was pushed, want it at once", wait)
	}

	// The token the wait popped went back, and the reservation took it, so
	// a second worker doesn't wake up to an empty queue.
	start := time.Now()
	if job, err := driver(t, time.Second).Reserve(t.Context(), []string{name}); job != nil || err != nil {
		t.Errorf("a second Reserve returned %v, %v, want nil", job, err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Errorf("a second Reserve returned after %s, want it to wait out its block", waited)
	}
}

func TestABlockedWorkerStopsWaitingWhenItsContextEnds(t *testing.T) {
	d := driver(t, time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	job, err := d.Reserve(ctx, []string{"cancelled:" + time.Now().Format(time.RFC3339Nano)})
	if job != nil || err == nil {
		t.Errorf("Reserve returned %v, %v, want the context's error", job, err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Errorf("Reserve returned after %s, want it to stop with its context", waited)
	}
}

func TestStaleNotifyTokensDoNotCauseBusySpin(t *testing.T) {
	c := client(t)
	d := redisqueue.New(c, time.Second)

	if job, err := d.Reserve(t.Context(), nil); job != nil || err != nil {
		t.Errorf("Reserve(nil) returned %v, %v, want nil, nil", job, err)
	}

	name := "stale:" + time.Now().Format(time.RFC3339Nano)
	if err := c.RPush(t.Context(), "queues:{"+name+"}:notify", 1).Err(); err != nil {
		t.Fatal(err)
	}

	// Even if a stale notify token is present on an empty queue, Reserve
	// clears it rather than re-pushing it and spinning forever.
	_, _ = d.Reserve(t.Context(), []string{name})
	start := time.Now()
	if job, err := d.Reserve(t.Context(), []string{name}); job != nil || err != nil {
		t.Fatalf("Reserve returned %v, %v, want nil", job, err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Errorf("Reserve returned after %s on an empty queue, want it to wait out its block", waited)
	}
}
