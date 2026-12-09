package workflow

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"runtime"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/internal/values"
)

const (
	// defaultTries is how many times a step runs before it fails for good,
	// unless it sets [Tries].
	defaultTries = 3
	// inboxReads is how many times a run may read one inbox, since every
	// read replays on every advance.
	inboxReads = 1000
)

// defaultBackoff is how long a step waits before each retry, unless it sets
// [Backoff]. The last wait repeats.
var defaultBackoff = []time.Duration{10 * time.Second, time.Minute}

// Run represents a single advance of a workflow run passed to the workflow's
// Handle method. Perform all durable operations through its methods:
// [Run.Step], [Run.Do], [Run.Go], [Run.Sleep], [Run.SleepUntil],
// [Run.WaitFor], [Run.WaitWithin], and [Run.Inbox].
//
// Each advance calls Handle from the top. Operations already recorded in the
// run's journal return their saved results immediately without re-executing,
// while the first unrecorded operation performs its work. When an operation
// must wait for a sleep, a token, or a retry backoff, it suspends the run
// without returning, runs deferred functions, and ends the advance so a later
// worker job resumes from that point.
//
// Run embeds [context.Context] with the application scope and context values
// captured when the run started, so Handle can pass run to helpers such as
// services.From(run). Perform I/O inside step functions using the context
// passed to each step.
type Run struct {
	context.Context

	id           RunID
	lease        Lease
	workflow     string
	startedAt    time.Time
	store        Store
	logger       *slog.Logger
	replacements map[string]string

	// tasks are the goroutines that [Run.Go] started.
	tasks sync.WaitGroup

	mu      sync.Mutex
	journal map[entryKey]Entry
	// reached are the operations this advance has reached, to catch a name
	// used twice.
	reached map[entryKey]bool
	// sleeps and tokens number the unnamed sleeps and the generated tokens
	// in the order the advance reaches them.
	sleeps, tokens int
	// outstanding counts the tasks that [Run.Go] started and nothing has
	// waited for, while which numbering an operation could change on a
	// replay.
	outstanding int
	// suspended is set once an operation suspended the run, and wakeAt is
	// the earliest time such an operation has something to do.
	suspended  bool
	wakeAt     time.Time
	ending     *ending
	attributes map[string]string
}

type entryKey struct {
	kind Kind
	name string
}

// An ending is why an advance ends however Handle goes on.
type ending struct {
	kind endingKind
	err  error
}

type endingKind int

const (
	// broken means the run broke a rule the runtime checks, or its journal
	// doesn't decode: it fails.
	broken endingKind = iota + 1
	// storeFailed means the store couldn't be read or written: the advance
	// fails, and the queue retries it.
	storeFailed
	// lost means the advance lost its lease, because the run was cancelled or
	// another worker claimed it.
	lost
)

func newRun(ctx context.Context, w *Workflows, record RunRecord, lease Lease, entries []Entry, replacements map[string]string) *Run {
	journal := make(map[entryKey]Entry, len(entries))
	for _, entry := range entries {
		journal[entryKey{entry.Kind, entry.Name}] = entry
	}
	attributes := maps.Clone(record.Attributes)
	if attributes == nil {
		attributes = map[string]string{}
	}

	return &Run{
		Context:      ctx,
		id:           record.ID,
		lease:        lease,
		workflow:     record.Workflow,
		startedAt:    record.CreatedAt,
		store:        w.store,
		logger:       w.logger,
		replacements: replacements,
		journal:      journal,
		reached:      map[entryKey]bool{},
		attributes:   attributes,
	}
}

// ID returns the run's stable [RunID], which stays the same across every
// advance and can be combined with a step name as an idempotency key.
func (r *Run) ID() RunID {
	return r.id
}

// StartedAt returns the timestamp when the run started, which stays the same
// across every advance.
func (r *Run) StartedAt() time.Time {
	return r.startedAt
}

// Attributes returns a copy of the run's labels from start and
// [Run.SetAttribute].
func (r *Run) Attributes() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return maps.Clone(r.attributes)
}

// SetAttribute sets a label on the run, such as its current phase, for
// filtering with workflow:list --attribute and viewing in workflow:show.
// Setting the same name again replaces the previous value:
//
//	run.SetAttribute("phase", "shipping")
//
// Changed attributes are persisted when the advance ends (whether it suspends,
// completes, or fails). Replaying the same assignments produces no extra write.
func (r *Run) SetAttribute(name, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.attributes[name] = value
}

// now returns the time on the application's clock, which journal entries
// use, so a test can move it.
func (r *Run) now() time.Time {
	return scope.Now(r.Context)
}

// StepOption configures retry and timeout behavior for [Run.Step], [Run.Do],
// and [Run.Go].
type StepOption func(o *stepOptions)

type stepOptions struct {
	tries   int
	backoff []time.Duration
	timeout time.Duration
}

// Tries sets the maximum number of attempts for a step (at least 1, defaulting
// to 3).
func Tries(tries int) StepOption {
	return func(o *stepOptions) { o.tries = max(tries, 1) }
}

// Backoff sets the delay before each retry attempt in order, repeating the
// final duration once the slice is exhausted. The default is 10 seconds, then
// 1 minute.
func Backoff(waits ...time.Duration) StepOption {
	return func(o *stepOptions) { o.backoff = waits }
}

// Timeout caps how long a single attempt of a step may run before its context
// is canceled and the attempt fails.
func Timeout(timeout time.Duration) StepOption {
	return func(o *stepOptions) { o.timeout = timeout }
}

// Step executes work once and records its return value under name, which must
// be unique within the run. On subsequent advances, Step returns the recorded
// value without running work again:
//
//	receipt, err := run.Step("charge card", o.chargeCard, workflow.Tries(5), workflow.Timeout(30*time.Second))
//
// Values round-trip through JSON on every advance, including the first, so T
// must encode and decode cleanly with encoding/json/v2.
//
// Failed attempts retry up to three times by default (10 seconds, then 1
// minute apart, unless overridden by [RetryAfter], [RetryAt], [Tries], or
// [Backoff]). The run suspends between retries without holding a worker. A
// panic in work counts as a failed attempt. Returning a [Fatal] error or
// exhausting tries records a [*StepFailedError] that is replayed on later
// advances so error-handling branches stay deterministic.
func (r *Run) Step[T any](name string, work func(ctx context.Context) (T, error), options ...StepOption) (T, error) {
	recorded, found, err := r.reach(KindStep, name)
	if err != nil {
		var value T
		return value, err
	}

	return runStep(r, name, recorded, found, work, options)
}

// runStep runs a step that the run has reached, and decodes its value.
func runStep[T any](r *Run, name string, recorded Entry, found bool, work func(ctx context.Context) (T, error), options []StepOption) (T, error) {
	var value T
	output, err := r.step(name, recorded, found, func(ctx context.Context) (any, error) { return work(ctx) }, options)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal([]byte(output), &value); err != nil {
		return value, r.end(broken, fmt.Errorf("the step `%s` of the workflow %s recorded a value that doesn't decode as %s: %w", name, r.workflow, reflect.TypeFor[T](), err))
	}

	return value, nil
}

// Do runs work once like [Run.Step] for a step that returns only an error:
//
//	if err := run.Do("send welcome email", o.sendWelcomeEmail); err != nil {
//		return err
//	}
func (r *Run) Do(name string, work func(ctx context.Context) error, options ...StepOption) error {
	recorded, found, err := r.reach(KindStep, name)
	if err != nil {
		return err
	}
	_, err = r.step(name, recorded, found, func(ctx context.Context) (any, error) { return nil, work(ctx) }, options)

	return err
}

// step runs a step that the run has reached, with what the journal holds
// for it, and returns its value, as JSON.
func (r *Run) step(name string, recorded Entry, found bool, work func(ctx context.Context) (any, error), options []StepOption) (string, error) {
	o := stepOptions{tries: defaultTries, backoff: defaultBackoff}
	for _, option := range options {
		option(&o)
	}

	tried, startedAt := 0, r.now()
	if found {
		switch recorded.Status {
		case Completed:
			return cmp.Or(recorded.Output, "null"), nil
		case Failed:
			return "", &StepFailedError{Step: name, Err: recorded.Error}
		}
		if recorded.WakeAt.After(startedAt) {
			r.suspend(recorded.WakeAt)
		}
		tried, startedAt = recorded.Tries, recorded.StartedAt
	}

	entry := Entry{Kind: KindStep, Name: name, Status: Completed, Tries: tried + 1, StartedAt: startedAt}
	var output string
	var failure error
	if replacement, ok := r.replacements[name]; ok {
		output, entry.Tries = replacement, tried
	} else {
		output, failure = r.attempt(name, entry.Tries, o.timeout, work)
	}
	if failure == nil {
		entry.Output, entry.FinishedAt = output, r.now()
		r.record(entry)

		return output, nil
	}

	entry.Error = failure.Error()
	if _, fatal := errors.AsType[*fatalError](failure); fatal || entry.Tries >= o.tries {
		entry.Status, entry.FinishedAt = Failed, r.now()
		r.record(entry)

		return "", &StepFailedError{Step: name, Err: entry.Error}
	}

	entry.Status, entry.WakeAt = Pending, nextTry(failure, o.backoff, entry.Tries, r.now())
	r.record(entry)
	r.logger.WarnContext(r, "a workflow step failed and will be tried again", "step", name, "attempt", entry.Tries, "error", failure)
	r.suspend(entry.WakeAt)

	return "", nil
}

// nextTry returns when a step that failed its tries-th try with failure
// tries again: when [RetryAfter] or [RetryAt] says, or else after its
// backoff, whose last wait repeats once the list runs out.
func nextTry(failure error, backoff []time.Duration, tries int, now time.Time) time.Time {
	if retry, ok := errors.AsType[*retryError](failure); ok {
		if !retry.at.IsZero() {
			return retry.at
		}
		return now.Add(retry.after)
	}
	if len(backoff) == 0 {
		return now
	}

	return now.Add(backoff[min(tries-1, len(backoff)-1)])
}

// errStepTimeout marks a step context canceled by its own Timeout option,
// distinguishing it from a parent context deadline.
var errStepTimeout = errors.New("workflow: step timeout")

// attempt tries a step's work once, within its timeout, and returns its
// value as JSON. A panic in the work counts as a failed try.
func (r *Run) attempt(name string, number int, timeout time.Duration, work func(ctx context.Context) (any, error)) (output string, err error) {
	ctx := values.WithEntry(r.Context, slog.String("step", name), slog.Int("attempt", number))
	ctx = context.WithValue(ctx, attemptKey{}, Attempt{Key: string(r.id) + ":" + name, Step: name, Number: number})
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeoutCause(ctx, timeout, errStepTimeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	if tracer := telemetry.Child(ctx); tracer != nil {
		var span trace.Span
		ctx, span = tracer.Start(ctx, "step "+name, trace.WithAttributes(
			attribute.String("workflow.run", string(r.id)),
			attribute.String("workflow.name", r.workflow),
			attribute.String("workflow.step", name),
			attribute.Int("workflow.attempt", number),
		))
		defer func() { telemetry.End(span, err) }()
	}

	type result struct {
		value any
		err   error
	}
	done := make(chan result, 1)
	go func() {
		returned := false
		defer func() {
			if returned {
				return
			}
			if p := recover(); p != nil {
				done <- result{err: fmt.Errorf("the step panicked: %v", p)}
				return
			}
			done <- result{err: errors.New("the step's work exited without returning")}
		}()
		value, err := work(ctx)
		returned = true
		done <- result{value, err}
	}()

	var expired <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	var res result
	select {
	case res = <-done:
	case <-expired:
		return "", fmt.Errorf("the step ran longer than its timeout of %s", timeout)
	}
	if res.err != nil {
		if errors.Is(context.Cause(ctx), errStepTimeout) && (errors.Is(res.err, context.DeadlineExceeded) || errors.Is(res.err, errStepTimeout)) {
			return "", fmt.Errorf("the step ran longer than its timeout of %s", timeout)
		}
		return "", res.err
	}

	encoded, encodeErr := json.Marshal(res.value)
	if encodeErr != nil {
		return "", Fatal(fmt.Errorf("the step returned a value that doesn't encode as JSON: %w", encodeErr))
	}

	return string(encoded), nil
}

// Attempt describes the currently executing attempt of a workflow step, as
// returned by [CurrentStep].
type Attempt struct {
	// Key uniquely identifies this step within this run ("<runID>:<stepName>")
	// and stays identical across retries. Pass it as an API idempotency key so
	// retries after a crash do not duplicate side effects.
	Key string
	// Step is the step's name.
	Step string
	// Number is the 1-based attempt number.
	Number int
}

type attemptKey struct{}

// CurrentStep returns the [Attempt] metadata for the running step, including
// a stable idempotency key:
//
//	func (o Checkout) chargeCard(ctx context.Context) (Receipt, error) {
//		return payments.Charge(ctx, o.OrderID, workflow.CurrentStep(ctx).Key)
//	}
//
// CurrentStep panics if ctx is not the context passed to a step function (for
// example, if called directly with *Run inside Handle).
func CurrentStep(ctx context.Context) Attempt {
	attempt, ok := ctx.Value(attemptKey{}).(Attempt)
	if !ok {
		panic("workflow.CurrentStep needs the ctx that a step's work receives, but ctx isn't one: call it inside the work of run.Step")
	}

	return attempt
}

// Fatal wraps err to mark a step failure as permanent so the step fails
// immediately without retrying, such as for a declined card:
//
//	receipt, err := gateway.Charge(ctx, o.OrderID)
//	if errors.Is(err, gateway.ErrDeclined) {
//		return Receipt{}, workflow.Fatal(err)
//	}
func Fatal(err error) error {
	return &fatalError{err}
}

type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }
func (e *fatalError) Unwrap() error { return e.err }

// RetryAfter wraps err to schedule the step's next attempt after wait instead
// of the configured [Backoff], such as when honoring an API rate-limit header.
// The failed attempt still counts toward [Tries]:
//
//	if response.Status() == http.StatusTooManyRequests {
//		return workflow.RetryAfter(time.Minute, errors.New("the CRM is busy"))
//	}
func RetryAfter(wait time.Duration, err error) error {
	return &retryError{err: err, after: wait}
}

// RetryAt wraps err to schedule the step's next attempt at time at instead of
// the configured [Backoff]. The failed attempt still counts toward [Tries].
func RetryAt(at time.Time, err error) error {
	return &retryError{err: err, at: at}
}

type retryError struct {
	err   error
	at    time.Time
	after time.Duration
}

func (e *retryError) Error() string { return e.err.Error() }
func (e *retryError) Unwrap() error { return e.err }

// StepFailedError reports that a step failed permanently after exhausting its
// [Tries] or returning a [Fatal] error. The step returns the same error on
// subsequent replays so compensation logic runs deterministically:
//
//	flight, err := run.Step("book flight", o.bookFlight)
//	if err != nil {
//		return err
//	}
//	if err := run.Do("book hotel", o.bookHotel); err != nil {
//		if err := run.Do("cancel flight", o.cancelFlight(flight)); err != nil {
//			return err
//		}
//
//		return err
//	}
type StepFailedError struct {
	// Step is the name of the failed step.
	Step string
	// Err is the error message from the step's final attempt.
	Err string
}

// Error returns a formatted message naming the failed step and its error.
func (e *StepFailedError) Error() string {
	return fmt.Sprintf("the step `%s` failed: %s", e.Step, e.Err)
}

// Task represents a concurrent step started with [Run.Go]. Call [Task.Wait] to
// retrieve its result.
type Task[T any] struct {
	run       *Run
	done      chan struct{}
	waited    sync.Once
	value     T
	err       error
	suspended bool
}

// Go starts a durable step in its own goroutine so multiple steps can execute
// concurrently. Call [Task.Wait] to collect each result:
//
//	projects := run.Go("count projects", o.countProjects)
//	teammates := run.Go("count teammates", o.countTeammates)
//
//	p, err := projects.Wait()
//	if err != nil {
//		return err
//	}
//	t, err := teammates.Wait()
//
// If one concurrent step suspends for a retry, sibling tasks finish their
// current attempts first and keep their recorded results for the next advance.
// Wait for all tasks before calling an unnamed [Run.Sleep] or [Run.NewToken],
// because doing so while a task is outstanding fails the run.
func (r *Run) Go[T any](name string, work func(ctx context.Context) (T, error), options ...StepOption) *Task[T] {
	task := &Task[T]{run: r, done: make(chan struct{})}
	// Reach the step before its goroutine starts, so a sibling that
	// suspends the run first doesn't stop it from running.
	recorded, found, err := r.reach(KindStep, name)
	r.mu.Lock()
	r.outstanding++
	r.mu.Unlock()
	if err != nil {
		task.err = err
		close(task.done)
		return task
	}

	r.tasks.Add(1)
	go func() {
		defer r.tasks.Done()
		finished := false
		defer func() {
			task.suspended = !finished
			close(task.done)
		}()
		task.value, task.err = runStep(r, name, recorded, found, work, options)
		finished = true
	}()

	return task
}

// Wait blocks until the task's step completes and returns its value and error.
// If the step suspended the run, Wait suspends the caller without returning.
func (t *Task[T]) Wait() (T, error) {
	<-t.done
	t.waited.Do(func() {
		t.run.mu.Lock()
		t.run.outstanding--
		t.run.mu.Unlock()
	})
	if t.suspended {
		runtime.Goexit()
	}

	return t.value, t.err
}

// SleepOption configures [Run.Sleep] and [Run.SleepUntil].
type SleepOption func(name *string)

// Named assigns a custom journal name to a sleep so workflow:show displays
// that name instead of an automatic number such as "sleep 2":
//
//	err := run.Sleep(time.Hour, workflow.Named("trial grace period"))
func Named(name string) SleepOption {
	return func(n *string) { *n = name }
}

// Sleep suspends the run for duration d without holding a worker. Unnamed
// sleeps are numbered in the order reached; pass [Named] to assign a stable
// name.
func (r *Run) Sleep(d time.Duration, options ...SleepOption) error {
	return r.sleep(func(now time.Time) time.Time { return now.Add(d) }, options)
}

// SleepUntil suspends the run until time t without holding a worker.
func (r *Run) SleepUntil(t time.Time, options ...SleepOption) error {
	return r.sleep(func(time.Time) time.Time { return t }, options)
}

func (r *Run) sleep(until func(now time.Time) time.Time, options []SleepOption) error {
	var name string
	for _, option := range options {
		option(&name)
	}
	if name == "" {
		r.mu.Lock()
		if r.outstanding > 0 {
			err := r.endLocked(broken, fmt.Errorf("the workflow %s sleeps without a name while a task is outstanding: name the sleep, as in run.Sleep(d, workflow.Named(\"..\")), or wait for the task first", r.workflow))
			r.mu.Unlock()
			return err
		}
		r.sleeps++
		name = fmt.Sprintf("sleep %d", r.sleeps)
		r.mu.Unlock()
	}

	recorded, found, err := r.reach(KindSleep, name)
	if err != nil {
		return err
	}
	if found && recorded.Status == Completed {
		return nil
	}

	now := r.now()
	entry := Entry{Kind: KindSleep, Name: name, Status: Pending, StartedAt: now, WakeAt: until(now)}
	if found {
		entry.StartedAt, entry.WakeAt = recorded.StartedAt, recorded.WakeAt
	} else {
		r.record(entry)
	}
	if entry.WakeAt.After(now) {
		r.suspend(entry.WakeAt)
	}

	entry.Status, entry.FinishedAt = Completed, r.now()
	r.record(entry)

	return nil
}

// WaitFor suspends the run until [Resume] delivers a value for token, then
// returns that value:
//
//	decision, err := run.WaitFor(Decision(o.ExpenseID))
//
// Each run can wait on a given token once. Reaching the wait claims the token,
// so the run owns it until it completes, fails, or is cancelled, and [Resume]
// gives its values only to this run. If another unfinished run owns the token,
// the run fails with an error naming the owner. To keep the values resumed
// before the run reaches the wait, claim the token at the start with
// [PendingStart.ClaimToken].
func (r *Run) WaitFor[T any](token Token[T]) (T, error) {
	value, ok, err := receive[T](r, KindWait, string(token), string(token), 1, false, 0)
	if err == nil && !ok {
		err = r.end(broken, fmt.Errorf("the wait for `%s` of the workflow %s has no timeout, but timed out: give it the timeout it had, with run.WaitWithin", token, r.workflow))
	}

	return value, err
}

// WaitWithin waits for token like [Run.WaitFor], timing out after timeout and
// returning false if no resume arrives in time:
//
//	decision, decided, err := run.WaitWithin(Decision(o.ExpenseID), 3*24*time.Hour)
func (r *Run) WaitWithin[T any](token Token[T], timeout time.Duration) (T, bool, error) {
	return receive[T](r, KindWait, string(token), string(token), 1, true, timeout)
}

// NewToken generates a deterministic [Token] scoped to run r, useful when only
// [ResumeURL] or [WebhookURL] needs the token:
//
//	decision := run.NewToken[Decision]()
//
// Generated tokens combine the run ID with a sequence number, so every replay
// produces the same tokens in the same order. Inserting a new wait ahead of an
// existing one shifts later numbers and invalidates URLs already sent out; use
// an explicit domain token when workflow code may change mid-flight. Calling
// NewToken while a [Run.Go] task is outstanding fails the run.
func (r *Run) NewToken[T any]() Token[T] {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.outstanding > 0 {
		_ = r.endLocked(broken, fmt.Errorf("the workflow %s generates a token while a task is outstanding: wait for the task first", r.workflow))
	}
	r.tokens++

	return Token[T](fmt.Sprintf("%s.%d", r.id, r.tokens))
}

// wait waits for the number-th value of the token, as JSON, and reports
// false once timeout has passed when timed is true.
func (r *Run) wait(kind Kind, name, token string, number int, timed bool, timeout time.Duration) (string, bool, error) {
	recorded, found, err := r.reach(kind, name)
	if err != nil {
		return "", false, err
	}
	if found && recorded.Status == Completed {
		return recorded.Output, recorded.Output != "", nil
	}

	now := r.now()
	entry := Entry{Kind: kind, Name: name, Status: Pending, StartedAt: now}
	if timed {
		entry.WakeAt = now.Add(max(timeout, 0))
	}
	if found {
		entry.StartedAt, entry.WakeAt = recorded.StartedAt, recorded.WakeAt
	} else {
		r.record(entry)
	}

	value, ok, err := r.store.Wait(r, r.id, r.lease, token, number)
	if owned, isOwned := errors.AsType[*TokenOwnedError](err); isOwned {
		return "", false, r.end(broken, fmt.Errorf("the workflow %s waits for the token `%s`, which the unfinished run %s owns: give each run its own token, such as one with the record's ID", r.workflow, token, owned.Owner))
	}
	if err != nil {
		r.halt(err)
	}
	if !ok {
		if entry.WakeAt.IsZero() || entry.WakeAt.After(r.now()) {
			r.suspend(entry.WakeAt)
		}
		if err := r.store.StopWaiting(r, r.id, r.lease, token); err != nil {
			r.halt(err)
		}
	}

	entry.Status, entry.Output, entry.FinishedAt = Completed, value, r.now()
	r.record(entry)

	return value, ok, nil
}

// receive waits as wait does, and decodes the value as T.
func receive[T any](r *Run, kind Kind, name, token string, number int, timed bool, timeout time.Duration) (T, bool, error) {
	var value T
	output, ok, err := r.wait(kind, name, token, number, timed, timeout)
	if err != nil || !ok {
		return value, false, err
	}
	if err := json.Unmarshal([]byte(output), &value); err != nil {
		return value, true, fmt.Errorf("the value resumed for the token `%s` of the workflow %s doesn't decode as %s: %w", token, r.workflow, reflect.TypeFor[T](), err)
	}

	return value, true, nil
}

// Inbox receives an ordered stream of values delivered to a [Token] by
// [Resume]. Open one with [Run.Inbox] and read values with [Inbox.Next] or
// [Inbox.NextWithin].
type Inbox[T any] struct {
	run   *Run
	token Token[T]
	// reads counts the reads, and received those that returned a value
	// rather than timing out.
	reads, received int
}

// Inbox opens a multi-value [Inbox] for token to receive repeated signals such
// as votes, replies, or webhook events sent via [Resume]:
//
//	votes := run.Inbox(Votes(o.ExpenseID))
//	for {
//		vote, ok, err := votes.NextWithin(5 * 24 * time.Hour)
//		if err != nil || !ok {
//			return Expired, err
//		}
//		// ...
//	}
//
// The first read claims the token for the run, as [Run.WaitFor] does, and the
// inbox then returns every value sent to the token in order, including values
// that arrive while the run is busy with a step. To keep values sent before
// the first read, claim the token at the start with [PendingStart.ClaimToken].
// A run may read an inbox at most 1,000 times.
func (r *Run) Inbox[T any](token Token[T]) *Inbox[T] {
	return &Inbox[T]{run: r, token: token}
}

// Next suspends the run until the inbox's next value arrives and returns it.
// Each read is recorded in the journal under "<token> #<read>", such as
// "expenses.7.votes #2".
func (i *Inbox[T]) Next() (T, error) {
	name, number := i.next()
	value, ok, err := receive[T](i.run, KindInbox, name, string(i.token), number, false, 0)
	if err == nil && !ok {
		err = i.run.end(broken, fmt.Errorf("the inbox read `%s` of the workflow %s has no timeout, but timed out: give it the timeout it had, with NextWithin", name, i.run.workflow))
	}

	return value, err
}

// NextWithin waits up to timeout for the inbox's next value, returning false
// if no value arrives in time. A value that arrives after a timeout is
// delivered to the next read.
func (i *Inbox[T]) NextWithin(timeout time.Duration) (T, bool, error) {
	name, number := i.next()

	return receive[T](i.run, KindInbox, name, string(i.token), number, true, timeout)
}

// next returns the journal name of the next read, and the number of the
// token's value it reads.
func (i *Inbox[T]) next() (string, int) {
	r := i.run
	r.mu.Lock()
	defer r.mu.Unlock()

	if i.reads > 0 {
		previous := r.journal[entryKey{KindInbox, readName(string(i.token), i.reads)}]
		if previous.Status == Completed && previous.Output != "" {
			i.received++
		}
	}
	i.reads++
	if i.reads > inboxReads {
		_ = r.endLocked(broken, fmt.Errorf("the workflow %s reads the inbox `%s` more than %d times: hand a long conversation to a new run", r.workflow, i.token, inboxReads))
	}

	return readName(string(i.token), i.reads), i.received + 1
}

// readName is the journal name of an inbox's read-th read.
func readName(token string, read int) string {
	return fmt.Sprintf("%s #%d", token, read)
}

// reach checks an operation's name and returns what the journal holds for
// it. It fails the run when the name was already used. Once the run has
// suspended or its advance must end, no operation starts: reach ends the
// goroutine.
func (r *Run) reach(kind Kind, name string) (Entry, bool, error) {
	r.mu.Lock()
	if r.ending != nil || r.suspended {
		r.mu.Unlock()
		runtime.Goexit()
	}
	key := entryKey{kind, name}
	if r.reached[key] {
		var what string
		switch kind {
		case KindStep:
			what = fmt.Sprintf("the step `%s` runs twice: give each step its own name", name)
		case KindSleep:
			what = fmt.Sprintf("the sleep `%s` is reached twice: give each sleep its own name", name)
		case KindWait:
			what = fmt.Sprintf("the token `%s` is waited for twice: give each wait its own token", name)
		default:
			what = fmt.Sprintf("the inbox read `%s` is reached twice: read each token's inbox once", name)
		}
		err := r.endLocked(broken, fmt.Errorf("the workflow %s %s", r.workflow, what))
		r.mu.Unlock()
		return Entry{}, false, err
	}
	r.reached[key] = true
	entry, found := r.journal[key]
	r.mu.Unlock()

	return entry, found, nil
}

// record saves an entry, halting the goroutine when the store fails or the
// advance lost its lease.
func (r *Run) record(entry Entry) {
	if r.isLost() {
		runtime.Goexit()
	}
	if err := r.store.Record(r, r.id, r.lease, entry); err != nil {
		r.halt(err)
	}

	r.mu.Lock()
	r.journal[entryKey{entry.Kind, entry.Name}] = entry
	halted := r.ending != nil && (r.ending.kind == lost || r.ending.kind == storeFailed)
	r.mu.Unlock()
	if halted {
		runtime.Goexit()
	}
}

// suspend suspends the run until wakeAt, or until a resume when it's the
// zero time, and ends the goroutine.
func (r *Run) suspend(wakeAt time.Time) {
	r.mu.Lock()
	r.suspended = true
	if !wakeAt.IsZero() && (r.wakeAt.IsZero() || wakeAt.Before(r.wakeAt)) {
		r.wakeAt = wakeAt
	}
	r.mu.Unlock()

	runtime.Goexit()
}

// halt records a lease loss or store error and ends the goroutine without
// returning a synthetic error to Handle.
func (r *Run) halt(err error) {
	if errors.Is(err, ErrLeaseLost) {
		_ = r.end(lost, ErrLeaseLost)
	} else {
		_ = r.end(storeFailed, err)
	}

	runtime.Goexit()
}

// end ends the advance as kind says, unless it already ends, and returns
// err for Handle to see.
func (r *Run) end(kind endingKind, err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.endLocked(kind, err)
}

func (r *Run) endLocked(kind endingKind, err error) error {
	if r.ending == nil {
		r.ending = &ending{kind, err}
	}

	return err
}

func (r *Run) isLost() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.ending != nil && r.ending.kind == lost
}
