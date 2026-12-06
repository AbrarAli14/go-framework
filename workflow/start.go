package workflow

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
	"go.laravel.com/queue"
	"go.laravel.com/str"
)

// PendingStart configures queue placement, initial delay, attributes, claimed
// tokens, and purge behavior before starting a workflow run with [PendingStart.Start] or
// [PendingStart.StartOnce]. Each builder method returns a modified copy so a
// PendingStart can be shared safely:
//
//	id, err := workflow.OnConnection("redis").OnQueue("workflows").Delay(time.Hour).Start(ctx, workflows.OnboardUser{UserID: user.ID})
//
// The chosen connection and queue apply to every advance of the run.
type PendingStart struct {
	connection string
	queue      string
	delay      time.Duration
	at         time.Time
	attributes map[string]string
	tokens     []string
	purge      bool
}

// OnConnection returns a [PendingStart] whose advance jobs use the queue
// connection named name instead of the default connection.
func OnConnection(name string) *PendingStart { return new(PendingStart).OnConnection(name) }

// OnQueue returns a [PendingStart] whose advance jobs use the queue named
// name.
func OnQueue(name string) *PendingStart { return new(PendingStart).OnQueue(name) }

// Delay returns a [PendingStart] that delays the run's first advance by d.
func Delay(d time.Duration) *PendingStart { return new(PendingStart).Delay(d) }

// DelayUntil returns a [PendingStart] that schedules the run's first advance
// at time t.
func DelayUntil(t time.Time) *PendingStart { return new(PendingStart).DelayUntil(t) }

// Attribute returns a [PendingStart] with the given initial label, as
// [PendingStart.Attribute] does.
func Attribute(name, value string) *PendingStart { return new(PendingStart).Attribute(name, value) }

// PurgeWhenFinished returns a [PendingStart] that deletes the run's payload
// data upon completion, as [PendingStart.PurgeWhenFinished] does.
func PurgeWhenFinished() *PendingStart { return new(PendingStart).PurgeWhenFinished() }

// ClaimToken returns a [PendingStart] whose run owns token from its start, as
// [PendingStart.ClaimToken] does.
func ClaimToken[S ~string](token S) *PendingStart { return new(PendingStart).ClaimToken(token) }

func (p *PendingStart) copy() *PendingStart {
	c := *p
	c.attributes = maps.Clone(p.attributes)
	c.tokens = slices.Clone(p.tokens)

	return &c
}

// OnConnection returns a copy of p whose advance jobs use the queue connection
// named name instead of the default connection.
func (p *PendingStart) OnConnection(name string) *PendingStart {
	c := p.copy()
	c.connection = name

	return c
}

// OnQueue returns a copy of p whose advance jobs use the queue named name
// instead of the workflow's or connection's default queue.
func (p *PendingStart) OnQueue(name string) *PendingStart {
	c := p.copy()
	c.queue = name

	return c
}

// Delay returns a copy of p that delays the run's first advance by d.
func (p *PendingStart) Delay(d time.Duration) *PendingStart {
	c := p.copy()
	c.delay, c.at = d, time.Time{}

	return c
}

// DelayUntil returns a copy of p that schedules the run's first advance at t.
func (p *PendingStart) DelayUntil(t time.Time) *PendingStart {
	c := p.copy()
	c.delay, c.at = 0, t

	return c
}

// Attribute returns a copy of p with the label name set to value so
// workflow:list --attribute can find the run. Workflows can update labels
// later with [Run.SetAttribute]. Keep attribute values short and free of
// secrets because they persist for the lifetime of the run.
func (p *PendingStart) Attribute(name, value string) *PendingStart {
	c := p.copy()
	if c.attributes == nil {
		c.attributes = map[string]string{}
	}
	c.attributes[name] = value

	return c
}

// ClaimToken returns a copy of p whose run owns token from its start, so the
// values that [Resume] gives the token before the run reaches its wait are
// kept for the run. For example, a step might ask a payment gateway to charge
// a card, and the gateway's webhook might arrive before the step returns.
// Without the claim, no run owns the token until the run reaches
// [Run.WaitFor], so the webhook's resume finds no run:
//
//	id, err := workflow.ClaimToken(workflows.Charged(order.ID)).Start(r, workflows.ChargeOrder{OrderID: order.ID})
//
// Starting fails with a wrapped [*TokenOwnedError] if an unfinished run
// already owns the token. Call ClaimToken once for each token.
func (p *PendingStart) ClaimToken[S ~string](token S) *PendingStart {
	c := p.copy()
	c.tokens = append(c.tokens, string(token))

	return c
}

// PurgeWhenFinished returns a copy of p that deletes the run's input, context,
// output, and step outputs and errors once the run completes, fails, or is
// cancelled. The run keeps its ID, status, attributes, and step names and
// timestamps for auditing, but a purged failed run cannot be retried. Use it
// for workflows handling sensitive data that must not remain in storage.
func (p *PendingStart) PurgeWhenFinished() *PendingStart {
	c := p.copy()
	c.purge = true

	return c
}

// Start saves a new run of workflow, enqueues its first advance, and returns
// its [RunID], as [Start] does. It panics if ctx does not carry an application
// scope.
func (p *PendingStart) Start(ctx context.Context, workflow any) (RunID, error) {
	started, err := p.start(ctx, "", workflow)

	return started.ID, err
}

// StartOnce starts a run of workflow unless an unfinished run already holds
// key, as [StartOnce] does. It returns an error if key is empty and panics if
// ctx does not carry an application scope.
func (p *PendingStart) StartOnce(ctx context.Context, key string, workflow any) (Started, error) {
	if key == "" {
		return Started{}, errors.New("workflow: StartOnce needs a key, such as expenses.42")
	}

	return p.start(ctx, key, workflow)
}

// Start saves a new run of workflow, enqueues its first advance job, and
// returns its [RunID]:
//
//	id, err := workflow.Start(r, workflows.OnboardUser{UserID: user.ID})
//
// The run captures context values from ctx (such as the active tenant) and
// restores them on every advance. Inside a database transaction, the run
// starts after the transaction commits and is discarded if it rolls back.
// Start panics if ctx does not carry an application scope.
func Start(ctx context.Context, workflow any) (RunID, error) {
	return new(PendingStart).Start(ctx, workflow)
}

// StartOnce starts a run of workflow unless an unfinished run already holds
// key, preventing duplicate runs from double submissions. A run holds key
// until it completes, fails, or is cancelled:
//
//	started, err := workflow.StartOnce(r, fmt.Sprintf("expenses.%d", id), workflows.ApproveExpense{ExpenseID: id})
//	if started.Outcome == workflow.StartedExisting {
//		// The expense is already waiting for approval...
//	}
//
// Inside a database transaction, StartOnce defers creation until commit and
// returns [StartedOnCommit]. StartOnce panics if ctx does not carry an
// application scope.
func StartOnce(ctx context.Context, key string, workflow any) (Started, error) {
	return new(PendingStart).StartOnce(ctx, key, workflow)
}

// Started reports the [RunID] and [StartOutcome] of a [StartOnce] call.
type Started struct {
	// ID is the new run's ID, the existing run's ID holding the key, or the
	// pending run's ID when deferred until transaction commit.
	ID RunID `json:"id"`
	// Outcome indicates whether the run was created, deduplicated, or deferred.
	Outcome StartOutcome `json:"outcome"`
}

// StartOutcome describes what [StartOnce] did with a start request. Its string
// values serialize directly to logs and JSON.
type StartOutcome string

const (
	// StartedNew indicates that a new run was saved and its first advance was
	// enqueued.
	StartedNew StartOutcome = "new"
	// StartedExisting indicates that an unfinished run already held the unique
	// key, so no new run was created.
	StartedExisting StartOutcome = "existing"
	// StartedOnCommit indicates that creation waits for the active database
	// transaction on ctx to commit.
	StartedOnCommit StartOutcome = "on_commit"
)

func (p *PendingStart) start(ctx context.Context, key string, workflow any) (Started, error) {
	w := from(ctx, "workflow.Start")
	run, err := w.newRun(ctx, workflow, p)
	if err != nil {
		return Started{}, err
	}
	run.Unique = key
	f, ok := w.starts.Get()
	faked := ok && f.Records(workflow)
	var started Started
	err = db.AfterCommit(ctx, func(ctx context.Context) error {
		if faked {
			f.Record(Recorded{Workflow: workflow, Name: run.Workflow, Connection: run.Connection, Queue: run.Queue, Attributes: run.Attributes, Unique: key, WakeAt: run.WakeAt})
			started = Started{ID: run.ID, Outcome: StartedNew}
			return nil
		}
		existing, err := w.store.Create(ctx, run)
		switch {
		case err != nil:
			if owned, ok := errors.AsType[*TokenOwnedError](err); ok {
				return fmt.Errorf("workflow: the workflow %s can't claim the token `%s`, which the unfinished run %s owns: %w", run.Workflow, owned.Token, owned.Owner, err)
			}
			return err
		case existing != "":
			started = Started{ID: existing, Outcome: StartedExisting}
			return nil
		}
		started = Started{ID: run.ID, Outcome: StartedNew}

		return w.schedule(ctx, run.ID, run.Connection, run.Queue, run.WakeAt)
	})
	if started.Outcome == "" && err == nil {
		return Started{ID: run.ID, Outcome: StartedOnCommit}, nil
	}

	return started, err
}

// newRun returns the run that starting workflow saves.
func (w *Workflows) newRun(ctx context.Context, workflow any, p *PendingStart) (NewRun, error) {
	d, err := w.definitionOf(workflow)
	if err != nil {
		return NewRun{}, err
	}
	input, err := json.Marshal(workflow)
	if err != nil {
		return NewRun{}, fmt.Errorf("workflow: the workflow %s couldn't be encoded: %w", d.name, err)
	}
	encodedContext, err := encodeContext(ctx)
	if err != nil {
		return NewRun{}, err
	}

	q := queue.From(ctx)
	connection := cmp.Or(p.connection, q.DefaultConnection())
	own, ok := q.QueueOf(connection)
	if !ok {
		return NewRun{}, fmt.Errorf("workflow: the queue connection `%s` isn't defined", connection)
	}
	now := scope.Now(ctx)
	wakeAt := now
	switch {
	case !p.at.IsZero() && p.at.After(now):
		wakeAt = p.at
	case p.delay > 0:
		wakeAt = now.Add(p.delay)
	}

	return NewRun{
		ID:         RunID(str.UUID7()),
		Workflow:   d.name,
		Input:      string(input),
		Context:    encodedContext,
		Connection: connection,
		Queue:      cmp.Or(p.queue, d.options.Queue, own, "default"),
		CreatedAt:  now,
		WakeAt:     wakeAt,
		Attributes: maps.Clone(p.attributes),
		Purge:      p.purge,
		Tokens:     slices.Clone(p.tokens),
	}, nil
}

// Save stores a new run of workflow without enqueueing its first advance and
// returns its [RunID]. The run owns tokens from its start, as
// [PendingStart.ClaimToken] makes it. Tests such as workflowtest use Save
// together with [Workflows.Advance] to step through a run manually.
func (w *Workflows) Save(ctx context.Context, workflow any, tokens ...string) (RunID, error) {
	run, err := w.newRun(ctx, workflow, &PendingStart{tokens: tokens})
	if err != nil {
		return "", err
	}
	if _, err := w.store.Create(ctx, run); err != nil {
		return "", err
	}

	return run.ID, nil
}

// Resume gives value to the run that owns token and enqueues its next advance
// if it waits for the value:
//
//	resumed, err := workflow.Resume(r, workflows.Decision(expenseID), workflows.Approved)
//
// A run owns a token from when it first waits for the token with
// [Run.WaitFor], [Run.WaitWithin], or [Run.Inbox], or from its start when the
// start claims the token with [PendingStart.ClaimToken], until it completes,
// fails, or is cancelled. The run keeps the values it's given in the order
// they arrived: a wait takes the first, and an inbox reads them all. When no
// unfinished run owns the token, such as after the run moved on and finished,
// Resume keeps nothing and returns [ResumeNotFound], so a value never reaches
// a run it wasn't sent to. Inside a database transaction, Resume defers
// delivery until commit and returns [ResumeOnCommit].
//
// A token is an identifier, not a secret. Authorize the caller or use a signed
// URL before calling Resume. Resume panics if ctx does not carry an
// application scope.
func Resume[T any](ctx context.Context, token Token[T], value T) (Resumed, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("workflow: the value for the token `%s` couldn't be encoded: %w", token, err)
	}

	return from(ctx, "workflow.Resume").resume(ctx, string(token), string(encoded))
}

// Resumed reports the outcome of a [Resume] call. Its string values serialize
// directly to logs and JSON.
type Resumed string

const (
	// ResumeDelivered indicates that the run owning the token keeps the
	// value, and its next advance was enqueued if it was waiting for it.
	ResumeDelivered Resumed = "delivered"
	// ResumeNotFound indicates that no unfinished run owns the token, so the
	// value went nowhere.
	ResumeNotFound Resumed = "not_found"
	// ResumeOnCommit indicates that delivery waits for the active database
	// transaction on ctx to commit.
	ResumeOnCommit Resumed = "on_commit"
)

func (w *Workflows) resume(ctx context.Context, token, value string) (Resumed, error) {
	resumed := ResumeOnCommit
	err := db.AfterCommit(ctx, func(ctx context.Context) error {
		owner, due, err := w.store.Resume(ctx, token, value)
		if err != nil {
			return err
		}
		if owner == "" {
			resumed = ResumeNotFound
			return nil
		}
		resumed = ResumeDelivered
		if !due {
			return nil
		}
		record, found, err := w.store.Find(ctx, owner)
		if err != nil || !found {
			return err
		}

		return w.schedule(ctx, owner, record.Connection, record.Queue, time.Time{})
	})

	return resumed, err
}

// Find loads the [RunInfo] for run id along with its recorded steps, returning
// false if no run matches id. [RunInfo] encodes directly to JSON for progress
// endpoints:
//
//	run, found, err := workflow.Find(r, id)
//	if err != nil {
//		return web.Fail(err)
//	}
//	if !found {
//		return web.Abort(http.StatusNotFound)
//	}
//
//	return web.JSON(run)
//
// Find panics if ctx does not carry an application scope.
func Find(ctx context.Context, id RunID) (RunInfo, bool, error) {
	return from(ctx, "workflow.Find").find(ctx, id)
}

func (w *Workflows) find(ctx context.Context, id RunID) (RunInfo, bool, error) {
	record, found, err := w.store.Find(ctx, id)
	if err != nil || !found {
		return RunInfo{}, false, err
	}
	entries, err := w.store.Entries(ctx, id)
	if err != nil {
		return RunInfo{}, false, err
	}

	return NewRunInfo(record, entries), true, nil
}

// WaitingFor returns the run that's waiting for a value of token now via a
// wait or inbox, and false when none is. A run that owns the token but hasn't
// reached its wait yet isn't returned. A route may check the run before it
// resumes the token, such as to confirm that the signed-in user may decide on
// the expense the run is for:
//
//	run, found, err := workflow.WaitingFor(r, workflows.Decision(expenseID))
//	if err != nil {
//		return web.Fail(err)
//	}
//	if !found {
//		return web.Abort(http.StatusNotFound)
//	}
//
// WaitingFor panics if ctx does not carry an application scope.
func WaitingFor[S ~string](ctx context.Context, token S) (RunInfo, bool, error) {
	w := from(ctx, "workflow.WaitingFor")
	id, found, err := w.store.Waiting(ctx, string(token))
	if err != nil || !found {
		return RunInfo{}, false, err
	}

	return w.find(ctx, id)
}

// Cancel marks run id as [Cancelled] so it will not advance again, and
// dispatches [RunCancelled]. Any step currently running finishes, but no later
// step starts. The optional reason is stored on [RunInfo.Error] and included
// in [RunCancelled]:
//
//	cancelled, err := workflow.Cancel(ctx, id, "the customer closed their account")
//
// Cancel returns false if the run does not exist or has already ended. It
// panics if ctx does not carry an application scope.
func Cancel(ctx context.Context, id RunID, reason string) (bool, error) {
	w := from(ctx, "workflow.Cancel")
	record, found, err := w.store.Find(ctx, id)
	if err != nil || !found || record.Status.Ended() {
		return false, err
	}
	cancelled, err := w.store.Cancel(ctx, id, reason, scope.Now(ctx))
	if err != nil || !cancelled {
		return false, err
	}
	emit(restoreContext(ctx, record.Context), RunCancelled{RunID: id, Workflow: record.Workflow, Reason: reason})

	return true, nil
}

// Recorder captures workflow starts in tests instead of persisting and
// executing them, such as workflowtest.Fake.
type Recorder interface {
	// Records reports whether this recorder should intercept starts of
	// workflow.
	Records(workflow any) bool
	// Record stores a captured start.
	Record(start Recorded)
}

// Recorded holds the metadata of a workflow start captured by a [Recorder].
type Recorded struct {
	// Workflow is the workflow struct value passed to [Start] or [StartOnce].
	Workflow any
	// Name is the workflow's registered name.
	Name string
	// Connection is the queue connection chosen for the run.
	Connection string
	// Queue is the queue name chosen for the run.
	Queue string
	// Attributes holds the initial labels set on the run.
	Attributes map[string]string
	// Unique is the [StartOnce] deduplication key, or empty for [Start].
	Unique string
	// WakeAt is the scheduled time of the run's first advance.
	WakeAt time.Time
}

// Fake installs r to capture workflow starts instead of persisting and running
// them. It returns false without making changes if a fake is already
// installed.
func (w *Workflows) Fake(r Recorder) bool {
	return w.starts.Set(r)
}
