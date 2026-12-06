package laravel_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/queuetest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// receiptJob is the job of a queued listener of orderPlaced. Names that
// start with "Skip" aren't queued, and those that start with "Fail" fail.
type receiptJob struct {
	Key     string
	OrderID int
	Name    string
}

func (j receiptJob) ShouldQueue() bool { return !strings.HasPrefix(j.Name, "Skip") }

func (receiptJob) JobOptions() queue.Options { return queue.Options{Queue: "emails"} }

func (j receiptJob) Handle(ctx context.Context) error {
	note(j.Key, fmt.Sprintf("receipt %d for %s", j.OrderID, j.Name))
	if strings.HasPrefix(j.Name, "Fail") {
		return errors.New("the mail server is down")
	}

	return nil
}

func (j receiptJob) Failed(ctx context.Context, err error) error {
	note(j.Key, "failed: "+err.Error())
	return nil
}

func queueReceipt(key string) func(e orderPlaced) receiptJob {
	return func(e orderPlaced) receiptJob { return receiptJob{Key: key, OrderID: e.OrderID, Name: e.Name} }
}

func TestAQueuedListenerRunsItsJobOnTheQueue(t *testing.T) {
	key := noteKey(t)
	app, err := laravel.New(laravel.Options{
		Config:    laraveltest.Config(),
		Env:       config.NewEnv(nil),
		Listeners: []laravel.Listener{laravel.ListenQueued(queueReceipt(key))},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	for _, name := range []string{"Taylor", "Skipped", "Failing"} {
		err := event.Dispatch(app.Context(t.Context()), orderPlaced{OrderID: 42, Name: name})
		if name == "Failing" && err == nil {
			t.Error("on the sync connection, the failed job's dispatch succeeded, want its error")
		} else if name != "Failing" && err != nil {
			t.Fatal(err)
		}
	}

	want := []string{"receipt 42 for Taylor", "receipt 42 for Failing", "failed: the mail server is down"}
	if diff := cmp.Diff(want, noted(key)); diff != "" {
		t.Errorf("noted (-want +got):\n%s", diff)
	}
}

func TestAQueuedListenerPushesToItsConnectionWithItsDelay(t *testing.T) {
	options := laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Listeners: []laravel.Listener{
			laravel.ListenQueued(queueReceipt(t.Name())).Connection("discard").Delay(10 * time.Minute),
		},
	}
	// Tests send every job to the default connection, so the listener's
	// own connection shows outside the testing environment.
	options.Config.App.Env = config.Local
	client := laraveltest.New(t, options)
	fake := queuetest.New(client)

	if err := event.Dispatch(client.Context(), orderPlaced{OrderID: 7, Name: "Abigail"}); err != nil {
		t.Fatal(err)
	}

	fake.AssertPushed(func(job queuetest.Job[receiptJob]) bool {
		return job.Job.OrderID == 7 && job.Connection == "discard" && job.Queue == "emails" && job.Delay == 10*time.Minute
	})
	fake.AssertPushedTimes[receiptJob](1)
}

func TestAQueuedListenersMissingConnectionStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Listeners: []laravel.Listener{
			laravel.ListenQueued(queueReceipt(t.Name())).Connection("reports"),
		},
	})

	want := `laravel: the queued listener laravel_test.receiptJob can't push to the queue connection "reports": queue: there is no queue connection named "reports"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("New returned %v, want an error that contains %q", err, want)
	}
}

func TestJobsDispatchedThroughATransactionWaitForItsCommit(t *testing.T) {
	var recorder *queuetest.Fake
	options := laravel.Options{
		Drivers:   []db.Driver{sqlite.Driver},
		Config:    laraveltest.Config(),
		Jobs:      []any{noteJob{}},
		Listeners: []laravel.Listener{laravel.ListenQueued(queueReceipt(t.Name()))},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/orders", func(r *web.Request) *web.Response {
				var body struct {
					Name string `json:"name"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				name := body.Name
				err := db.Transaction(r, func(ctx context.Context) error {
					if err := event.Dispatch(ctx, orderPlaced{OrderID: 1, Name: name}); err != nil {
						return err
					}
					if _, err := queue.Dispatch(ctx, noteJob{Note: name}); err != nil {
						return err
					}
					if _, err := queue.Bulk(ctx, noteJob{Note: name + " in bulk"}); err != nil {
						return err
					}
					if _, err := queue.NewChain(noteJob{Note: name + " chained"}).Dispatch(ctx); err != nil {
						return err
					}
					if _, err := queue.NewBatch(noteJob{Note: name + " batched"}).Name(name).Dispatch(ctx); err != nil {
						return err
					}
					if len(recorder.Pushed[noteJob]()) > 0 || len(recorder.Pushed[receiptJob]()) > 0 || len(recorder.Batches()) > 0 {
						return errors.New("a job was pushed before the commit")
					}
					if name == "Rolled back" {
						return errors.New("payment declined")
					}
					return nil
				})
				if err != nil {
					return web.Abort(402)
				}
				return web.NoContent()
			})
		}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	recorder = queuetest.New(client)

	client.PostJSON("/api/orders", map[string]string{"name": "Taylor"}).AssertNoContent()
	client.PostJSON("/api/orders", map[string]string{"name": "Rolled back"}).AssertStatus(402)

	var notes []string
	for _, job := range recorder.Pushed[noteJob]() {
		notes = append(notes, job.Job.Note)
	}
	for _, job := range recorder.Pushed[receiptJob]() {
		notes = append(notes, "receipt for "+job.Job.Name)
	}
	for _, batch := range recorder.Batches() {
		notes = append(notes, "batch "+batch.Name)
	}
	want := []string{"Taylor", "Taylor in bulk", "Taylor chained", "receipt for Taylor", "batch Taylor"}
	if diff := cmp.Diff(want, notes); diff != "" {
		t.Errorf("pushed (-want +got):\n%s", diff)
	}
}

func TestTheWorkersQueueEventsReachTheApplicationsListeners(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		useQueueTables(t, cfg, conn)
		key := noteKey(t)
		options := laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Listeners: []laravel.Listener{
				laravel.ListenQueued(queueReceipt(key)),
				laravel.Listen(func(_ context.Context, e queue.JobProcessed) error {
					note(key, fmt.Sprintf("processed %s on %s: %s", e.Job.Name, e.Job.Queue, e.Outcome))
					return nil
				}),
				laravel.Listen(func(_ context.Context, e queue.JobFailed) error {
					note(key, fmt.Sprintf("job failed: %v", e.Err))
					return nil
				}),
			},
		}
		client := laraveltest.New(t, options)

		for _, name := range []string{"Taylor", "Failing"} {
			if err := event.Dispatch(client.Context(), orderPlaced{OrderID: 3, Name: name}); err != nil {
				t.Fatal(err)
			}
		}
		if got := noted(key); len(got) > 0 {
			t.Fatalf("the jobs ran at dispatch: %q", got)
		}
		client.Command("queue:work --queue=emails --stop-when-empty").AssertSuccessful()

		name := "go.laravel.com_test.receiptJob"
		want := []string{
			"receipt 3 for Taylor", "processed " + name + " on emails: " + queue.Succeeded.String(),
			"receipt 3 for Failing", "failed: the mail server is down", "job failed: the mail server is down", "processed " + name + " on emails: " + queue.Failed.String(),
		}
		if diff := cmp.Diff(want, noted(key)); diff != "" {
			t.Errorf("noted (-want +got):\n%s", diff)
		}
	})
}

func TestDispatchSyncInATransactionRunsTheJobAtOnce(t *testing.T) {
	key := noteKey(t)
	options := laravel.Options{Drivers: []db.Driver{sqlite.Driver}, Config: laraveltest.Config(), Jobs: []any{noteJob{}}}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)

	err := db.Transaction(client.Context(), func(ctx context.Context) error {
		err := queue.DispatchSync(ctx, noteJob{Key: key, Note: "now", Fail: 1})
		if err == nil || err.Error() != "now failed" {
			t.Errorf("DispatchSync returned %v, want the job's own error", err)
		}
		if diff := cmp.Diff([]string{"now", "failed: now failed"}, noted(key)); diff != "" {
			t.Errorf("before the commit, noted (-want +got):\n%s", diff)
		}
		return nil
	})
	if err != nil {
		t.Errorf("the transaction returned %v, want nil", err)
	}
}
