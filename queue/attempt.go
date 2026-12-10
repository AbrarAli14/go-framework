package queue

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.laravel.com/internal/callsite"
)

// Release returns a control error that tells the worker to put the job back on
// its queue after delay. Return it from a job's Handle method or [Middleware]:
//
//	if !podcast.Uploaded {
//		return queue.Release(30 * time.Second)
//	}
//
// Each release counts toward [Options.Tries], so jobs that release themselves
// repeatedly should configure [Options.RetryFor] instead.
func Release(delay time.Duration) error {
	return &released{delay: max(delay, 0)}
}

// Delete returns a control error that removes the job from the queue without
// retrying or recording it as failed. Return it from a job's Handle method or
// [Middleware] when the work is no longer needed.
func Delete() error {
	return errDeleted
}

// Fail returns a control error that fails the job permanently with err without
// retrying it. If err is nil, a generic failure error is used.
func Fail(err error) error {
	if err == nil {
		err = errJobFailed{}
	}

	return &failed{err: err}
}

// errJobFailed fails a job that [Fail] gave no error.
type errJobFailed struct{}

func (errJobFailed) Error() string { return "queue: the job failed" }

// TraceSummary describes the failure for the job's span.
func (errJobFailed) TraceSummary() (string, string) { return "_OTHER", "the job failed" }

type released struct{ delay time.Duration }

func (r *released) Error() string {
	return fmt.Sprintf("queue: the job released itself for %s", r.delay)
}

var errDeleted = errors.New("queue: the job deleted itself")

type failed struct{ err error }

func (f *failed) Error() string { return f.err.Error() }

func (f *failed) Unwrap() error { return f.err }

// TimeoutError reports that a job attempt exceeded its configured
// [Options.Timeout]. The worker cancels the attempt's context with this error
// as the cause so context-aware operations stop promptly.
type TimeoutError struct {
	// Job is the name of the job that ran too long.
	Job string
	// Timeout is the duration limit that the attempt exceeded.
	Timeout time.Duration
}

// Error returns a message naming the job and the timeout it exceeded, so a
// report of the failure says which job ran too long.
func (e *TimeoutError) Error() string {
	return fmt.Sprintf("queue: %s ran longer than its %s timeout", e.Job, e.Timeout)
}

// PanicError reports that a job, middleware, or callback panicked during
// execution. The worker treats it as a retryable failure unless the job has
// exhausted its retry limits.
type PanicError struct {
	// Value is the recovered panic value.
	Value any
	// Stack is the stack trace of the goroutine that panicked.
	Stack []byte
}

func newPanicError(value any) *PanicError {
	return &PanicError{Value: value, Stack: callsite.Stack()}
}

// Error returns a message containing the recovered panic value.
func (e *PanicError) Error() string {
	return fmt.Sprintf("queue: the job panicked: %v", e.Value)
}

// Attempt describes the currently executing attempt of a job. Retrieve it from
// the job's context with [AttemptOf] to inspect attempt metadata or modify the
// job's chain or batch.
type Attempt struct {
	id         JobID
	name       string
	connection string
	queue      string
	number     int
	batch      BatchID

	mu        sync.Mutex
	prepended []link
	appended  []link
	added     []link
	cancel    bool
	q         *Queue
	// errs are the jobs that couldn't be added.
	errs []error
}

type attemptKey struct{}

// AttemptOf returns the [*Attempt] associated with ctx. It panics if ctx does
// not belong to an active job attempt, because only a job's Handle method, its
// middleware, and its Failed method receive an attempt context.
func AttemptOf(ctx context.Context) *Attempt {
	attempt, ok := ctx.Value(attemptKey{}).(*Attempt)
	if !ok {
		panic("queue: AttemptOf needs the context of a job's run, which Handle, its middleware, and Failed receive")
	}

	return attempt
}

// ID returns the [JobID] assigned when the job was dispatched.
func (a *Attempt) ID() JobID { return a.id }

// Name returns the registered job name, such as "app/jobs.ProcessPodcast".
func (a *Attempt) Name() string { return a.name }

// Connection returns the name of the queue connection the job was reserved
// from.
func (a *Attempt) Connection() string { return a.connection }

// Queue returns the name of the queue the job was reserved from.
func (a *Attempt) Queue() string { return a.queue }

// Number returns the 1-based attempt number for this execution.
func (a *Attempt) Number() int { return a.number }

// Batch returns the [BatchID] the job belongs to, or an empty string if the
// job is not part of a batch.
func (a *Attempt) Batch() BatchID { return a.batch }

// PrependToChain schedules jobs to run next, ahead of any remaining jobs in
// the current chain. If the job is not in a chain, this starts one. The
// prepended jobs are dispatched only if this attempt succeeds or returns
// [Delete].
func (a *Attempt) PrependToChain(jobs ...any) {
	a.add(&a.prepended, jobs)
}

// AppendToChain schedules jobs to run at the end of the current chain. If the
// job is not in a chain, this starts one. The appended jobs are dispatched
// only if this attempt succeeds or returns [Delete].
func (a *Attempt) AppendToChain(jobs ...any) {
	a.add(&a.appended, jobs)
}

// AddToBatch adds jobs to the job's batch so the batch waits for them before
// finishing. It panics if the job is not part of a batch.
func (a *Attempt) AddToBatch(jobs ...any) {
	if a.batch == "" {
		panic("queue: AddToBatch needs a job of a batch")
	}
	a.add(&a.added, jobs)
}

// CancelBatch cancels the job's batch once this attempt returns. Remaining
// jobs in the batch are skipped when reserved, and the batch's Then callbacks
// do not run. It panics if the job is not part of a batch.
func (a *Attempt) CancelBatch() {
	if a.batch == "" {
		panic("queue: CancelBatch needs a job of a batch")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancel = true
}

func (a *Attempt) add(into *[]link, jobs []any) {
	links, err := a.q.links(jobs)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.errs = append(a.errs, err)
		return
	}
	*into = append(*into, links...)
}

// Outcome describes how a single job attempt ended.
type Outcome int

const (
	// Succeeded indicates that the job's Handle method returned nil.
	Succeeded Outcome = iota
	// Released indicates that the job released itself to run again later.
	Released
	// Deleted indicates that the job deleted itself or was skipped because its
	// batch was canceled.
	Deleted
	// Debounced indicates that the job was discarded because a newer dispatch
	// with the same DebounceID replaced it.
	Debounced
	// MissingModels indicates that the job was deleted without running because
	// a referenced model row no longer existed, ending its chain.
	MissingModels
	// Retrying indicates that the attempt failed and was released back to the
	// queue for another try after its backoff delay.
	Retrying
	// Failed indicates that the job failed permanently and will not be retried.
	Failed
)

// String returns the lowercase label used in worker output for o.
func (o Outcome) String() string {
	return [...]string{"succeeded", "released", "deleted", "debounced", "missing models", "retrying", "failed"}[o]
}

// resultKind is how a run ended, before the worker settles it.
type resultKind int

const (
	ranSucceeded resultKind = iota
	ranReleased
	ranDeleted
	ranFailed
	// ranSkipped is a job that didn't run, because its batch was cancelled.
	ranSkipped
	// ranDebounced is a job that a later dispatch replaced.
	ranDebounced
	// ranMissingModels is a job that didn't run, because its models' rows
	// are gone.
	ranMissingModels
)

// result is how a run ended: its kind, a release's delay, and a failure's
// error and whether it may be retried.
type result struct {
	kind  resultKind
	delay time.Duration
	err   error
	retry bool
}

// outcome is how the worker reports a run that ended as k, unless it
// failed and is retried.
func (k resultKind) outcome() Outcome {
	return [...]Outcome{ranSucceeded: Succeeded, ranReleased: Released, ranDeleted: Deleted, ranFailed: Failed, ranSkipped: Deleted, ranDebounced: Debounced, ranMissingModels: MissingModels}[k]
}

// waitForLimit turns a rate limit's refusal into a release until the limit
// allows the job, as [Release] would, or into a failure for good when that
// wait runs past the job's RetryFor.
func (r result) waitForLimit(ctx context.Context, p *payload, options Options) result {
	delay, limited := rateLimited(r.err)
	switch {
	case r.kind != ranFailed || !r.retry || !limited:
		return r
	case expiresWithin(ctx, p, options, delay):
		return r.outlived(p)
	}

	return result{kind: ranReleased, delay: delay}
}

// withinRetryFor turns a failure that may be retried into a failure for
// good when the job's RetryFor ends before the backoff after its attempts
// would let it run again.
func (r result) withinRetryFor(ctx context.Context, p *payload, options Options, attempts int) result {
	if r.kind != ranFailed || !r.retry || !expiresWithin(ctx, p, options, options.backoff(attempts)) {
		return r
	}

	return r.outlived(p)
}

// outlived is the failure for good of a job whose RetryFor ends before it
// could run again, keeping its attempt's error as the cause.
func (r result) outlived(p *payload) result {
	return failure(fmt.Errorf("queue: %s has run out of its RetryFor, so it won't be retried: %w", p.Job, r.err), false)
}

func failure(err error, retry bool) result {
	return result{kind: ranFailed, err: err, retry: retry}
}

// ended reads what a job's error asks for: success, a release, a deletion,
// or a failure, and whether a failure may be retried.
func ended(err error) result {
	if err == nil {
		return result{kind: ranSucceeded}
	}
	if r, ok := errors.AsType[*released](err); ok {
		return result{kind: ranReleased, delay: r.delay}
	}
	if errors.Is(err, errDeleted) {
		return result{kind: ranDeleted}
	}
	if f, ok := errors.AsType[*failed](err); ok {
		return failure(f.err, false)
	}
	if _, ok := errors.AsType[*UndecodableError](err); ok {
		return failure(err, false)
	}

	return failure(err, true)
}

// rateLimited reports how long a job must wait when err is a rate limit's
// refusal, such as a *rate.TooManyAttemptsError: an error that responds with 429
// Too Many Requests and a Retry-After header in seconds.
func rateLimited(err error) (time.Duration, bool) {
	limited, ok := errors.AsType[interface {
		error
		StatusCode() int
		Header() http.Header
	}](err)
	if !ok || limited.StatusCode() != http.StatusTooManyRequests {
		return 0, false
	}
	seconds, parseErr := strconv.Atoi(limited.Header().Get("Retry-After"))
	if parseErr != nil || seconds < 0 {
		return 0, false
	}

	return time.Duration(seconds) * time.Second, true
}
