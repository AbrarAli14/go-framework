package workflow

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.laravel.com/event"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/internal/values"
	"go.laravel.com/queue"
)

const (
	// leaseDuration is how long an advance holds its run before another may
	// take it, unless the advance renews it.
	leaseDuration = 60 * time.Second
	// heldRetry is how long a wake-up waits before it tries again when
	// another advance holds the run.
	heldRetry = 10 * time.Second
)

// An advanced is how one advance of a run ended.
type advanced struct {
	// held reports that another advance holds the run, so this one did
	// nothing.
	held bool
	// wakeAt is when the run's next advance must be queued, on the queue
	// of record, or the zero time when none must be: the run ended, waits
	// only for a resume, or has its wake-up queued already.
	wakeAt time.Time
	record RunRecord
	// failure is the error the run failed with for good, or nil.
	failure error
}

// Advance executes a single advance of run id in the current process without
// enqueueing its next wake-up. Any step name present in replacements records
// the given JSON string directly instead of calling the step function.
//
// Advance is used by workflowtest to drive runs synchronously in tests. It
// returns an error only if the backing [Store] fails.
func (w *Workflows) Advance(ctx context.Context, id RunID, replacements map[string]string) error {
	_, err := w.advance(ctx, id, time.Time{}, replacements)

	return err
}

func (w *Workflows) advance(ctx context.Context, id RunID, scheduledFor time.Time, replacements map[string]string) (result advanced, err error) {
	claim, err := w.store.Claim(ctx, id, leaseDuration)
	if err != nil {
		return advanced{}, err
	}
	switch claim.State {
	case Held:
		return advanced{held: true}, nil
	case Ended:
		return advanced{}, nil
	}
	record := claim.Run

	// Every advance runs with the context values the run started with, tagged
	// with the workflow's name and run ID for log lines.
	ctx = restoreContext(ctx, record.Context)
	ctx = values.WithEntry(ctx, slog.String("workflow", record.Workflow), slog.String("workflow_run", string(id)))
	if tracer := telemetry.Child(ctx); tracer != nil {
		var span trace.Span
		ctx, span = tracer.Start(ctx, "workflow "+record.Workflow, trace.WithAttributes(
			attribute.String("workflow.run", string(id)),
			attribute.String("workflow.name", record.Workflow),
		))
		defer func() { telemetry.End(span, cmp.Or(err, result.failure)) }()
	}

	return w.advanceClaimed(ctx, record, claim.Lease, claim.Entries, scheduledFor, replacements)
}

func (w *Workflows) advanceClaimed(ctx context.Context, record RunRecord, lease Lease, entries []Entry, scheduledFor time.Time, replacements map[string]string) (advanced, error) {
	d, ok := w.byName[record.Workflow]
	if !ok {
		return w.fail(ctx, record, lease, nil, fmt.Errorf("the workflow %s isn't one the application knows: add a value of its type to laravel.Options.Workflows", record.Workflow))
	}
	input, err := d.decode(record.Input)
	if err != nil {
		return w.fail(ctx, record, lease, nil, err)
	}

	runCtx, cancelLease := context.WithCancelCause(ctx)
	defer cancelLease(nil)

	run := newRun(runCtx, w, record, lease, entries, replacements)
	stop := w.renewing(ctx, record.ID, lease, func(cancelled bool) {
		run.end(lost, ErrLeaseLost)
		if !cancelled {
			cancelLease(ErrLeaseLost)
		}
	})
	output, returned, handled := drive(run, d, input)
	stop()

	run.mu.Lock()
	ending, suspended, wakeAt, attributes := run.ending, run.suspended, run.wakeAt, maps.Clone(run.attributes)
	run.mu.Unlock()
	now := scope.Now(ctx)
	// retryLater gives up the lease, so the queue's retry of this advance
	// can take the run.
	retryLater := func(err error) (advanced, error) {
		_ = w.store.Release(ctx, record.ID, lease, Outcome{Status: Waiting, WakeAt: now}, now)
		return advanced{}, err
	}
	if !maps.Equal(attributes, record.Attributes) && (ending == nil || ending.kind == broken) {
		if err := w.store.SetAttributes(ctx, record.ID, lease, attributes); err != nil {
			if errors.Is(err, ErrLeaseLost) {
				return advanced{}, nil
			}
			return retryLater(err)
		}
	}

	switch {
	case ending != nil && ending.kind == storeFailed:
		return retryLater(ending.err)
	case ending != nil && ending.kind == lost:
		return advanced{}, nil
	case ending != nil:
		return w.fail(ctx, record, lease, d, ending.err)
	case !returned && suspended:
		if err := w.store.Release(ctx, record.ID, lease, Outcome{Status: Waiting, WakeAt: wakeAt}, now); err != nil {
			return advanced{}, unlessLost(err)
		}
		// A wake-up is already queued when an earlier advance suspended until the
		// same time, unless this job is that wake-up arriving early (Before
		// accounts for stores truncating wakeAt to TimePrecision).
		if record.WakeAt.Equal(wakeAt) && record.WakeAt.After(now) && scheduledFor.Before(wakeAt) {
			return advanced{}, nil
		}

		return advanced{wakeAt: wakeAt, record: record}, nil
	case !returned:
		return w.fail(ctx, record, lease, d, fmt.Errorf("the Handle of the workflow %s exited without returning, such as with runtime.Goexit", record.Workflow))
	case handled != nil:
		return w.fail(ctx, record, lease, d, handled)
	}

	if err := w.store.Release(ctx, record.ID, lease, Outcome{Status: Completed, Output: output}, now); err != nil {
		return advanced{}, unlessLost(err)
	}
	emit(ctx, RunCompleted{RunID: record.ID, Workflow: record.Workflow})

	return advanced{}, nil
}

// unlessLost returns err, or nil when the advance lost its lease, because
// the run was cancelled or another advance took it over.
func unlessLost(err error) error {
	if errors.Is(err, ErrLeaseLost) {
		return nil
	}

	return err
}

// drive calls the workflow's Handle in a goroutine of its own, so an
// operation that suspends the run can end it, and waits for it and for the
// tasks it started. It returns Handle's output as JSON, whether Handle
// returned, and its error.
func drive(run *Run, d *definition, input reflect.Value) (output string, returned bool, err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				err, returned = fmt.Errorf("the workflow panicked: %v", p), true
			}
		}()

		results := d.handle.Call([]reflect.Value{input, reflect.ValueOf(run)})
		if failed := results[len(results)-1]; !failed.IsNil() {
			err = failed.Interface().(error)
		}
		output = "null"
		if d.output && err == nil {
			encoded, encodeErr := json.Marshal(results[0].Interface())
			if encodeErr != nil {
				err = fmt.Errorf("the workflow %s returned a value that doesn't encode as JSON: %w", d.name, encodeErr)
			}
			output = string(encoded)
		}
		returned = true
	}()
	<-done
	run.tasks.Wait()

	return output, returned, err
}

// renewing renews the run's lease until stop is called and waits for any
// renewal in flight to finish before stop returns. When the store reports
// [ErrLeaseLost], it checks whether the run was cancelled, invokes onLost,
// and stops renewing.
func (w *Workflows) renewing(ctx context.Context, id RunID, lease Lease, onLost func(cancelled bool)) (stop func()) {
	renewCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	ticker := time.NewTicker(leaseDuration / 3)
	go func() {
		defer close(stopped)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				err := w.store.Renew(renewCtx, id, lease, leaseDuration)
				if err == nil {
					continue
				}
				if errors.Is(err, ErrLeaseLost) {
					record, found, findErr := w.store.Find(renewCtx, id)
					if findErr != nil {
						if renewCtx.Err() != nil {
							return
						}
						report(ctx, fmt.Errorf("workflow: the status of the run %s couldn't be read after losing its lease: %w", id, findErr))
					}
					onLost(findErr == nil && found && record.Status == Cancelled)
					return
				}
				if renewCtx.Err() != nil {
					return
				}
				report(ctx, fmt.Errorf("workflow: the lease of the run %s couldn't be renewed: %w", id, err))
			}
		}
	}()

	return func() {
		cancel()
		<-stopped
	}
}

// fail fails the run for good, then runs the workflow's Failed method and
// dispatches [RunFailed]. A nil d is a run whose workflow can't be read.
func (w *Workflows) fail(ctx context.Context, record RunRecord, lease Lease, d *definition, err error) (advanced, error) {
	if releaseErr := w.store.Release(ctx, record.ID, lease, Outcome{Status: Failed, Error: err.Error()}, scope.Now(ctx)); releaseErr != nil {
		return advanced{}, unlessLost(releaseErr)
	}

	report(ctx, err)
	if d != nil && d.failed.IsValid() {
		if failedErr := d.callFailed(ctx, record.Input, err); failedErr != nil {
			report(ctx, failedErr)
		}
	}
	emit(ctx, RunFailed{RunID: record.ID, Workflow: record.Workflow, Err: err})

	return advanced{failure: err}, nil
}

// decode returns the workflow value that input holds.
func (d *definition) decode(input string) (reflect.Value, error) {
	value := reflect.New(d.typ)
	if err := json.Unmarshal([]byte(input), value.Interface()); err != nil {
		return reflect.Value{}, fmt.Errorf("the input of the workflow %s doesn't decode as %s: %w", d.name, d.typ, err)
	}

	return value.Elem(), nil
}

// callFailed calls the workflow's Failed method, and returns its error,
// counting a panic as one.
func (d *definition) callFailed(ctx context.Context, input string, cause error) (err error) {
	value, err := d.decode(input)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("the Failed method of the workflow %s panicked: %v", d.name, p)
		}
	}()
	results := d.failed.Call([]reflect.Value{value, reflect.ValueOf(ctx), reflect.ValueOf(&cause).Elem()})
	if !results[0].IsNil() {
		return results[0].Interface().(error)
	}

	return nil
}

// Retry resets a failed run to [Pending] so it resumes from the failed step
// while keeping all previously completed steps, then enqueues its next
// advance. Retry returns false if the run does not exist, is not in [Failed]
// status, or had its data purged.
func (w *Workflows) Retry(ctx context.Context, id RunID) (bool, error) {
	record, found, err := w.store.Find(ctx, id)
	if err != nil || !found {
		return false, err
	}
	retried, err := w.store.Retry(ctx, id, scope.Now(ctx))
	if err != nil || !retried {
		return false, err
	}

	return true, w.schedule(ctx, id, record.Connection, record.Queue, time.Time{})
}

// Recover enqueues an advance job for every overdue run whose sleep, timeout,
// retry, resume, or expired lease was missed, such as after a worker crash or
// cleared queue. It returns the number of runs scheduled.
func (w *Workflows) Recover(ctx context.Context) (int, error) {
	overdue, err := w.store.Overdue(ctx, scope.Now(ctx))
	if err != nil {
		return 0, err
	}
	for _, run := range overdue {
		if err := w.schedule(ctx, run.ID, run.Connection, run.Queue, time.Time{}); err != nil {
			return 0, err
		}
	}

	return len(overdue), nil
}

// schedule queues an advance of the run, at at, or straight away when at
// has passed. A connection that runs jobs as they're dispatched can't delay
// one, so a later advance waits for a test or workflow:recover.
func (w *Workflows) schedule(ctx context.Context, id RunID, connection, queueName string, at time.Time) error {
	return w.enqueue(ctx, id, connection, queueName, at, at)
}

func (w *Workflows) enqueue(ctx context.Context, id RunID, connection, queueName string, at, wakeAt time.Time) error {
	now := scope.Now(ctx)
	due := at.After(now)
	if due && !queue.From(ctx).Delays(connection) {
		return nil
	}
	q := queue.From(ctx).Connection(connection).OnQueue(queueName)
	if due {
		q = q.Delay(at.Sub(now))
	}
	_, err := q.Dispatch(ctx, advanceJob{RunID: id, WakeAt: wakeAt})

	return err
}

// wake advances the run once, as a queued job does, and queues its next
// wake-up.
func (w *Workflows) wake(ctx context.Context, id RunID, scheduledFor time.Time) error {
	result, err := w.advance(ctx, id, scheduledFor, nil)
	if err != nil {
		return err
	}
	switch {
	case result.held:
		record, found, err := w.store.Find(ctx, id)
		if err != nil || !found {
			return err
		}
		return w.enqueue(ctx, id, record.Connection, record.Queue, scope.Now(ctx).Add(heldRetry), scheduledFor)
	case !result.wakeAt.IsZero():
		return w.schedule(ctx, id, result.record.Connection, result.record.Queue, result.wakeAt)
	}

	// A failed run reported its failure, and workflow:retry retries it, so
	// the queue doesn't.
	return nil
}

// advanceJob is the queued job that advances a run once.
type advanceJob struct {
	RunID  RunID     `json:"run_id"`
	WakeAt time.Time `json:"wake_at,omitzero"`
}

func (advanceJob) JobName() string { return "laravel.workflow.advance" }

func (advanceJob) JobOptions() queue.Options {
	// A step may run as long as its own timeout allows, and the lease
	// keeps other advances out.
	return queue.Options{Tries: 10, Timeout: time.Hour, Backoff: []time.Duration{time.Second, 10 * time.Second, time.Minute}}
}

func (j advanceJob) Handle(ctx context.Context) error {
	return from(ctx, "the workflow advance job").wake(ctx, j.RunID, j.WakeAt)
}

type storedContext struct {
	Logged jsontext.Value `json:"logged,omitempty"`
	Hidden jsontext.Value `json:"hidden,omitempty"`
}

// encodeContext returns the context values a run starts with, as its store
// keeps them.
func encodeContext(ctx context.Context) (string, error) {
	logged, hidden, err := values.Encode(ctx)
	if err != nil {
		return "", fmt.Errorf("workflow: the run couldn't carry its context: %w", err)
	}
	encoded, err := json.Marshal(storedContext{Logged: logged, Hidden: hidden})

	return string(encoded), err
}

// restoreContext returns ctx with the context values a run started with in
// place of its own.
func restoreContext(ctx context.Context, encoded string) context.Context {
	var stored storedContext
	if err := json.Unmarshal([]byte(encoded), &stored); err != nil {
		return ctx
	}
	restored, err := values.Restore(ctx, stored.Logged, stored.Hidden)
	if err != nil {
		report(ctx, fmt.Errorf("workflow: the run's context values couldn't be read: %w", err))
		return ctx
	}

	return restored
}

// emit dispatches a workflow event, and reports a listener's error.
func emit(ctx context.Context, e any) {
	defer func() {
		if p := recover(); p != nil {
			report(ctx, fmt.Errorf("workflow: a listener of %T panicked: %v", e, p))
		}
	}()
	if err := event.Dispatch(ctx, e); err != nil {
		report(ctx, err)
	}
}

// report reports err to the application that ctx carries.
func report(ctx context.Context, err error) {
	if app, ok := scope.Find[interface{ Report(context.Context, error) }](ctx); ok {
		app.Report(ctx, err)
	}
}
