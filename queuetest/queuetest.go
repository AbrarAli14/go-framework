// Package queuetest replaces an application's queue with a [Fake], runs single
// job attempts with [Attempt], and verifies custom queue drivers with
// [TestDriver].
//
// Install a fake on a test client with [New] to record dispatched jobs and
// batches without pushing or running them:
//
//	func TestUploadingAPodcastDispatchesProcessing(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		jobs := queuetest.New(client)
//
//		client.Post("/podcasts", form).AssertRedirect("/podcasts")
//
//		jobs.AssertPushed(func(job queuetest.Job[jobs.ProcessPodcast]) bool {
//			return job.Queue == "podcasts"
//		})
//	}
package queuetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.laravel.com/internal/fake"
	"go.laravel.com/queue"
)

// Fake records dispatched jobs and batches instead of pushing or running them.
// Create and install one with [New]. Assertions report failures on the test
// associated with the client passed to [New]. Fake is safe for concurrent use.
type Fake struct {
	t      testing.TB
	only   []reflect.Type
	except []reflect.Type

	pushed  fake.List[queue.Pushed]
	batches fake.List[queue.Batched]
}

// Option configures which job types a [Fake] records.
type Option func(r *Fake)

// Only restricts a [Fake] to record only jobs matching the concrete types of
// the given values, such as queuetest.Only(jobs.ProcessPodcast{}). Jobs of
// other types dispatch as usual.
func Only(jobs ...any) Option {
	return func(r *Fake) { r.only = append(r.only, types(jobs)...) }
}

// Except excludes the concrete types of the given values from being recorded.
// Excluded jobs dispatch as usual, while all other jobs are recorded.
func Except(jobs ...any) Option {
	return func(r *Fake) { r.except = append(r.except, types(jobs)...) }
}

// New installs a [Fake] on the application that client tests and returns it.
// Recorded jobs are serialized and decoded just as a real queue driver would,
// so a job that cannot be encoded fails the test, and recorded jobs do not
// run. Inside a database transaction, a job is recorded only after the
// transaction commits. Every batch is recorded without running its jobs.
//
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a queue fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }, with ...Option) *Fake {
	r := &Fake{}
	for _, option := range with {
		option(r)
	}
	r.t = fake.Install(client, "queuetest.New", "keep the fake that call returned, and assert on it", func(app interface{ Queue() *queue.Queue }) bool {
		return app.Queue().Fake(r)
	})

	return r
}

// Records reports whether the fake intercepts and records jobs of job's
// concrete type, based on any [Only] and [Except] options.
func (r *Fake) Records(job any) bool {
	t := reflect.TypeOf(job)

	return (len(r.only) == 0 || slices.Contains(r.only, t)) && !slices.Contains(r.except, t)
}

// Record stores a dispatched job in the fake.
func (r *Fake) Record(job queue.Pushed) {
	r.pushed.Add(job)
}

// RecordBatch stores a dispatched batch in the fake.
func (r *Fake) RecordBatch(batch queue.Batched) {
	r.batches.Add(batch)
}

// Job holds a dispatched job of type T recorded by a [Fake], along with its
// routing and batch metadata.
type Job[T any] struct {
	// Job is the job value as decoded from the queue payload.
	Job T
	// ID is the unique identifier assigned to the dispatched job.
	ID queue.JobID
	// Connection is the queue connection name the dispatch targeted.
	Connection string
	// Queue is the queue name the job was dispatched to.
	Queue string
	// Delay is how long the job was configured to wait before running.
	Delay time.Duration
	// Chain holds the jobs chained to run after this job, in order.
	Chain []any
	// Batch is the identifier of the batch this job belongs to, if any.
	Batch queue.BatchID
}

// Pushed returns all recorded jobs of type T in the order they were
// dispatched.
func (r *Fake) Pushed[T any]() []Job[T] {
	var jobs []Job[T]
	for _, pushed := range r.pushed.All() {
		if job, ok := pushed.Job.(T); ok {
			jobs = append(jobs, Job[T]{Job: job, ID: pushed.ID, Connection: pushed.Connection, Queue: pushed.Queue, Delay: pushed.Delay, Chain: pushed.Chain, Batch: pushed.Batch})
		}
	}

	return jobs
}

// AssertPushed fails the test unless a job of type T was dispatched. When
// match functions are provided, at least one dispatched job of type T must
// satisfy every match function.
func (r *Fake) AssertPushed[T any](match ...func(Job[T]) bool) {
	r.t.Helper()

	pushed := r.Pushed[T]()
	switch {
	case len(matching(pushed, match)) > 0:
	case len(match) > 0 && len(pushed) > 0:
		r.t.Errorf("queuetest: expected a %s that matches, but none of the %d dispatched matches", name[T](), len(pushed))
	default:
		r.t.Errorf("queuetest: expected a %s to be dispatched, but it wasn't. Dispatched: %s", name[T](), r.names())
	}
}

// AssertPushedTimes fails the test unless jobs of type T were dispatched the
// exact number of times given by times.
func (r *Fake) AssertPushedTimes[T any](times int) {
	r.t.Helper()

	if pushed := len(r.Pushed[T]()); pushed != times {
		r.t.Errorf("queuetest: expected %s to be dispatched %d times, but it was dispatched %d", name[T](), times, pushed)
	}
}

// AssertNotPushed fails the test if any job of type T was dispatched. When
// match functions are provided, it fails only if a dispatched job of type T
// satisfies every match function.
func (r *Fake) AssertNotPushed[T any](match ...func(Job[T]) bool) {
	r.t.Helper()

	if found := len(matching(r.Pushed[T](), match)); found > 0 {
		r.t.Errorf("queuetest: expected no %s to be dispatched, but %d were", name[T](), found)
	}
}

// AssertNothingPushed fails the test if any job was dispatched.
func (r *Fake) AssertNothingPushed() {
	r.t.Helper()

	if len(r.pushed.All()) > 0 {
		r.t.Errorf("queuetest: expected no jobs to be dispatched. Dispatched: %s", r.names())
	}
}

// AssertChained fails the test unless a job of type T was dispatched with a
// chain whose job types match next in order:
//
//	jobs.AssertChained[jobs.ShipOrder](jobs.RecordShipment{}, jobs.UpdateInventory{})
func (r *Fake) AssertChained[T any](next ...any) {
	r.t.Helper()

	want := types(next)
	pushed := r.Pushed[T]()
	for _, job := range pushed {
		if slices.Equal(types(job.Chain), want) {
			return
		}
	}
	if len(pushed) == 0 {
		r.t.Errorf("queuetest: expected a %s to be dispatched, but it wasn't. Dispatched: %s", name[T](), r.names())
		return
	}
	r.t.Errorf("queuetest: expected a %s with the chain %v, but it was dispatched with %v", name[T](), want, types(pushed[0].Chain))
}

// AssertPushedWithoutChain fails the test unless a job of type T was
// dispatched with no chained jobs after it.
func (r *Fake) AssertPushedWithoutChain[T any]() {
	r.t.Helper()

	pushed := r.Pushed[T]()
	if len(pushed) == 0 {
		r.t.Errorf("queuetest: expected a %s to be dispatched, but it wasn't. Dispatched: %s", name[T](), r.names())
		return
	}
	if !slices.ContainsFunc(pushed, func(job Job[T]) bool { return len(job.Chain) == 0 }) {
		r.t.Errorf("queuetest: expected a %s without a chain, but it was dispatched with %v", name[T](), types(pushed[0].Chain))
	}
}

// Batches returns a copy of every recorded batch, in the order they were
// dispatched.
func (r *Fake) Batches() []queue.Batched {
	return r.batches.All()
}

// AssertBatched fails the test unless at least one recorded batch satisfies
// match.
func (r *Fake) AssertBatched(match func(batch queue.Batched) bool) {
	r.t.Helper()

	batches := r.Batches()
	if !slices.ContainsFunc(batches, match) {
		r.t.Errorf("queuetest: expected a batch that matches, but none of the %d dispatched matches", len(batches))
	}
}

// AssertBatchCount fails the test unless exactly n batches were dispatched.
func (r *Fake) AssertBatchCount(n int) {
	r.t.Helper()

	if batches := len(r.Batches()); batches != n {
		r.t.Errorf("queuetest: expected %d batches to be dispatched, but %d were", n, batches)
	}
}

// AssertNothingBatched fails the test if any batch was dispatched.
func (r *Fake) AssertNothingBatched() {
	r.t.Helper()

	if batches := r.Batches(); len(batches) > 0 {
		r.t.Errorf("queuetest: expected no batches to be dispatched, but %d were", len(batches))
	}
}

func (r *Fake) names() string {
	pushed := r.pushed.All()
	if len(pushed) == 0 {
		return "nothing"
	}
	names := make([]string, len(pushed))
	for i, job := range pushed {
		names[i] = fmt.Sprintf("%T", job.Job)
		if named, ok := job.Job.(interface{ JobName() string }); ok {
			names[i] = named.JobName()
		}
	}

	return fmt.Sprint(names)
}

func matching[T any](jobs []Job[T], match []func(Job[T]) bool) []Job[T] {
	return slices.DeleteFunc(jobs, func(job Job[T]) bool {
		return slices.ContainsFunc(match, func(m func(Job[T]) bool) bool { return !m(job) })
	})
}

func name[T any]() string {
	return reflect.TypeFor[T]().String()
}

func types(values []any) []reflect.Type {
	t := make([]reflect.Type, len(values))
	for i, value := range values {
		t[i] = reflect.TypeOf(value)
	}

	return t
}

// AttemptOption configures how [Attempt] executes a job.
type AttemptOption func(a *attemptOptions)

type attemptOptions struct {
	number int
	batch  queue.BatchID
}

// Number sets the attempt number reported by [queue.Attempt.Number].
func Number(n int) AttemptOption {
	return func(a *attemptOptions) { a.number = n }
}

// InBatch runs the job inside a test batch so it can add sibling jobs to its
// batch or cancel the batch.
func InBatch() AttemptOption {
	return func(a *attemptOptions) { a.batch = "queuetest-batch" }
}

// Result holds the outcome of a single job execution returned by [Attempt].
// Assertion methods report failures on the test and return r for chaining.
type Result struct {
	t testing.TB
	queue.Attempted
}

// Attempt runs one attempt of job on the application carried by ctx, passing
// through the job's middleware as a worker would, and returns its [Result].
// It does not retry the job, call its Failed method, or dispatch chained jobs.
// The job runs without ctx's authenticated user or database transaction, and
// its context is cancelled when t finishes:
//
//	queuetest.Attempt(t, ctx, jobs.ProcessPodcast{PodcastID: podcast.ID}).
//		AssertReleasedAfter(30 * time.Second)
//
// In an application test, prefer laraveltest's client.Attempt, which supplies
// t and the client's context for you. Attempt panics if ctx does not carry an
// application scope.
func Attempt(t testing.TB, ctx context.Context, job any, options ...AttemptOption) *Result {
	t.Helper()

	o := attemptOptions{number: 1}
	for _, option := range options {
		option(&o)
	}

	return &Result{t: t, Attempted: queue.From(ctx).Attempt(t.Context(), job, o.number, o.batch)}
}

func (r *Result) expect(outcome queue.Outcome) bool {
	r.t.Helper()

	if r.Outcome != outcome {
		detail := ""
		if r.Err != nil {
			detail = ": " + r.Err.Error()
		}
		r.t.Errorf("queuetest: expected the job to have %s, but it %s%s", outcome, r.Outcome, detail)

		return false
	}

	return true
}

// AssertSucceeded fails the test unless the job completed without returning an
// error.
func (r *Result) AssertSucceeded() *Result {
	r.t.Helper()
	r.expect(queue.Succeeded)

	return r
}

// AssertReleased fails the test unless the job released itself back to the
// queue.
func (r *Result) AssertReleased() *Result {
	r.t.Helper()
	r.expect(queue.Released)

	return r
}

// AssertReleasedAfter fails the test unless the job released itself with the
// exact delay given.
func (r *Result) AssertReleasedAfter(delay time.Duration) *Result {
	r.t.Helper()
	if r.expect(queue.Released) && r.Delay != delay {
		r.t.Errorf("queuetest: expected the job to be released for %s, but it was released for %s", delay, r.Delay)
	}

	return r
}

// AssertDeleted fails the test unless the job deleted itself from the queue.
func (r *Result) AssertDeleted() *Result {
	r.t.Helper()
	r.expect(queue.Deleted)

	return r
}

// AssertFailed fails the test unless the job failed.
func (r *Result) AssertFailed() *Result {
	r.t.Helper()
	r.expect(queue.Failed)

	return r
}

// AssertFailedWith fails the test unless the job failed with an error matching
// target according to [errors.Is].
func (r *Result) AssertFailedWith(target error) *Result {
	r.t.Helper()
	if r.expect(queue.Failed) && !errors.Is(r.Err, target) {
		r.t.Errorf("queuetest: expected the job to fail with %v, but it failed with %v", target, r.Err)
	}

	return r
}

// AssertChained fails the test unless the job appended jobs matching the
// concrete types of next to its chain, in order:
//
//	client.Attempt(jobs.ProcessPodcast{PodcastID: 42}).
//		AssertSucceeded().
//		AssertChained(jobs.TranscribePodcast{})
//
// Inspect r.Chained directly to assert on the chained jobs' fields.
func (r *Result) AssertChained(next ...any) *Result {
	r.t.Helper()
	if got, want := types(r.Chained), types(next); !slices.Equal(got, want) {
		r.t.Errorf("queuetest: expected the job to chain %v, but it chained %v", want, got)
	}

	return r
}

// AssertBatchCancelled fails the test unless the job cancelled its batch.
func (r *Result) AssertBatchCancelled() *Result {
	r.t.Helper()
	if !r.CancelledBatch {
		r.t.Errorf("queuetest: expected the job to cancel its batch, but it didn't")
	}

	return r
}
