package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"go.laravel.com/str"
)

// Store persists workflow runs, their journal entries, and the resume values
// they wait on. Laravel handles replay, retries, JSON encoding, and job
// scheduling, so a Store only stores opaque JSON strings and enforces lease,
// token, and resume atomicity.
//
// A token belongs to one unfinished run at a time. A run claims a token when
// it starts with the token in [NewRun.Tokens], or when it first waits for the
// token with [Store.Wait], and gives up its tokens when it completes, fails,
// or is cancelled. [Store.Resume] adds its value to the list the token's
// owner keeps for that token, numbered from 1 in the order the values
// arrived. When no unfinished run owns the token, the store keeps nothing. A
// single wait reads value 1, while an inbox reads values 1, 2, 3, and so on.
// Reading does not remove values, so crashed advances can replay safely.
//
// Implementations must guarantee four atomic invariants, and fence every
// in-advance write with the [Lease] returned by [Store.Claim]:
//
//   - Of two concurrent [Store.Claim] calls for one run, only one obtains the
//     lease, with a distinct [Lease] token.
//   - Of two unfinished runs that claim one token, with [Store.Create] or
//     [Store.Wait], only one owns it. The other gets a [*TokenOwnedError]
//     naming the owner.
//   - Concurrent [Store.Resume] calls for one token assign distinct sequence
//     numbers to their values.
//   - A concurrent [Store.Wait] and [Store.Resume] for one token cannot miss
//     each other: either Resume reports the owner due or Wait returns the
//     value.
//
// Leases use the system clock rather than the application's testable clock so
// time travel in tests does not prematurely expire an active lease. Verify
// custom implementations with workflowtest.StoreContract.
type Store interface {
	// Create saves a new run as [Pending], as [NewRecord] builds it, owning
	// run.Tokens. When run.Unique is set and an unfinished run already holds
	// that key, it saves nothing and returns that run's ID. Of two calls with
	// one key, only one may save its run. A run holds its key until it
	// completes, fails, or is cancelled. When an unfinished run owns one of
	// run.Tokens, Create saves nothing and returns a [*TokenOwnedError].
	Create(ctx context.Context, run NewRun) (existing RunID, err error)
	// Claim takes the run's lease for lease, marks the run [Running], mints a
	// distinct [Lease] fencing token, and returns it with the run and its
	// entries. A lease that has run out counts as given up. Of two calls for
	// one run, only one may claim it.
	Claim(ctx context.Context, id RunID, lease time.Duration) (Claim, error)
	// Record saves an entry, in place of the run's entry of the same kind
	// and name. It returns [ErrLeaseLost], and saves nothing, when the run
	// isn't [Running] or lease is no longer the run's active lease, such as
	// after a cancel or another worker claiming an expired lease.
	Record(ctx context.Context, id RunID, lease Lease, entry Entry) error
	// Wait claims the token for the run, notes that the run waits for the
	// value numbered number that it keeps for the token, and returns that
	// value when it has arrived. It returns [ErrLeaseLost], and changes
	// nothing, when the run isn't [Running] or lease is no longer active. When
	// another unfinished run owns the token, Wait changes nothing and returns
	// a [*TokenOwnedError]. A run that gets its value no longer waits for the
	// token, but still owns it. A run waits for one value of a token at a
	// time, so a later Wait for the same token replaces the number it waits
	// for.
	Wait(ctx context.Context, id RunID, lease Lease, token string, number int) (value string, ok bool, err error)
	// StopWaiting notes that the run no longer waits for token, because its
	// wait timed out. The run still owns the token. It returns [ErrLeaseLost],
	// and changes nothing, when the run isn't [Running] or lease is no longer
	// active.
	StopWaiting(ctx context.Context, id RunID, lease Lease, token string) error
	// Resume adds value to the end of the list that the token's owner keeps
	// for the token, numbered one past the last, and returns the owner. It
	// reports due when the owner waits for a number up to the value's, so
	// the owner should advance. When no unfinished run owns the token,
	// Resume keeps nothing and returns an empty owner.
	Resume(ctx context.Context, token, value string) (owner RunID, due bool, err error)
	// Waiting returns the run that owns token and waits for a value of it
	// now, and false when no run does.
	Waiting(ctx context.Context, token string) (RunID, bool, error)
	// SetAttributes replaces the run's attributes. It returns [ErrLeaseLost],
	// and saves nothing, when the run isn't [Running] or lease is no longer
	// active.
	SetAttributes(ctx context.Context, id RunID, lease Lease, attributes map[string]string) error
	// Renew extends the run's lease to duration from now, while an advance is
	// still running. It returns [ErrLeaseLost], and changes nothing, when the
	// run isn't [Running] or lease is no longer active.
	Renew(ctx context.Context, id RunID, lease Lease, duration time.Duration) error
	// Release saves how an advance ended at now, as [RunRecord.End] applies
	// it, and gives up the lease. A run that ends no longer waits, and gives
	// up its unique key and its tokens. A completed run loses its values. A
	// failed run keeps them, so a retry continues reading where it stopped
	// once it claims each token again. A run with Purge set loses its data
	// when it completes or fails, its entries lose their outputs and errors,
	// and it loses its values even when it failed, since it can't be
	// retried.
	// Release returns [ErrLeaseLost], and saves nothing, when the run isn't
	// [Running] or lease is no longer active.
	Release(ctx context.Context, id RunID, lease Lease, outcome Outcome, now time.Time) error
	// Find returns the run with the ID, and false when no run has it.
	Find(ctx context.Context, id RunID) (RunRecord, bool, error)
	// Entries returns the run's entries, in the order the run first reached
	// them.
	Entries(ctx context.Context, id RunID) ([]Entry, error)
	// List returns the runs that filter selects, newest first.
	List(ctx context.Context, filter Filter) ([]RunRecord, error)
	// Cancel marks an unfinished run [Cancelled] with the reason, finished
	// at now, as [RunRecord.Cancel] applies it, and gives up its unique key.
	// The run gives up its tokens and loses its values, and loses its data
	// when Purge is set. It reports false when the run doesn't exist or has
	// ended.
	Cancel(ctx context.Context, id RunID, reason string, now time.Time) (bool, error)
	// Retry marks a failed run [Pending] again, due at now, without its
	// error and without its failed entries. It reports false when the run
	// hasn't failed or has lost its data.
	Retry(ctx context.Context, id RunID, now time.Time) (bool, error)
	// Overdue returns the runs that should have advanced by now and
	// haven't: pending and waiting runs whose WakeAt has passed, waiting
	// runs whose wait a resume has answered, and running runs whose lease
	// has run out.
	Overdue(ctx context.Context, now time.Time) ([]RunRecord, error)
	// Prune deletes the runs that finished before before, with their
	// entries and values, and returns how many runs it deleted.
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// TokenOwnedError reports that a run can't claim a token, because another
// unfinished run owns it. [Store.Create] and [Store.Wait] return it, and
// [Start] returns it wrapped when a token passed to [ClaimToken] is taken.
type TokenOwnedError struct {
	// Token is the token the run tried to claim.
	Token string
	// Owner is the unfinished run that owns the token.
	Owner RunID
}

func (e *TokenOwnedError) Error() string {
	return fmt.Sprintf("the unfinished run %s owns the token `%s`", e.Owner, e.Token)
}

// NewRun holds the initial fields of a workflow run passed to [Store.Create].
type NewRun struct {
	// ID is the run's unique identifier.
	ID RunID
	// Workflow is the workflow's registered name.
	Workflow string
	// Input holds the JSON-encoded workflow struct.
	Input string
	// Context holds the JSON-encoded context values captured at start and
	// restored on every advance.
	Context string
	// Connection is the queue connection for the run's advance jobs.
	Connection string
	// Queue is the queue name for the run's advance jobs.
	Queue string
	// CreatedAt is when the run started.
	CreatedAt time.Time
	// WakeAt is when the run is eligible for its first advance.
	WakeAt time.Time
	// Attributes holds the initial labels set on the run.
	Attributes map[string]string
	// Unique is an optional deduplication key held until the run ends.
	Unique string
	// Purge deletes payload data when the run finishes.
	Purge bool
	// Tokens are the tokens the run owns from its start, set with
	// [ClaimToken], so the values resumed before the run waits for them are
	// kept for it.
	Tokens []string
}

// RunRecord holds a persisted workflow run without its journal entries.
type RunRecord struct {
	// ID is the run's unique identifier.
	ID RunID
	// Workflow is the workflow's registered name.
	Workflow string
	// Input holds the JSON-encoded workflow struct, or [PurgedInput] once
	// purged.
	Input string
	// Context holds the JSON-encoded context values restored on each advance.
	Context string
	// Connection is the queue connection for the run's advance jobs.
	Connection string
	// Queue is the queue name for the run's advance jobs.
	Queue string
	// Status is the run's current [Status].
	Status Status
	// Output holds the workflow's JSON-encoded return value once [Completed],
	// or empty.
	Output string
	// Error holds the failure message once [Failed] or the cancellation reason
	// once [Cancelled], or empty.
	Error string
	// WakeAt is the next scheduled wake-up time, or the zero time if the run
	// waits only for a resume or has ended.
	WakeAt time.Time
	// CreatedAt is when the run started.
	CreatedAt time.Time
	// FinishedAt is when the run reached a terminal status, or the zero time.
	FinishedAt time.Time
	// Attributes holds the run's labels.
	Attributes map[string]string
	// Purge deletes the run's input, context, output, error, and entry
	// payloads once the run finishes.
	Purge bool
}

// PurgedInput is the placeholder JSON stored in [RunRecord.Input] after a
// run's data has been purged.
const PurgedInput = "null"

// purgedContext is what a purged run's context reads as.
const purgedContext = "{}"

// NewRecord initializes a [Pending] [RunRecord] from run for [Store.Create].
func NewRecord(run NewRun) RunRecord {
	return RunRecord{
		ID:         run.ID,
		Workflow:   run.Workflow,
		Input:      run.Input,
		Context:    run.Context,
		Connection: run.Connection,
		Queue:      run.Queue,
		Status:     Pending,
		WakeAt:     run.WakeAt,
		CreatedAt:  run.CreatedAt,
		Attributes: maps.Clone(run.Attributes),
		Purge:      run.Purge,
	}
}

// End applies outcome at time now for [Store.Release]. If r.Purge is true and
// outcome ends the run, End clears the run's payload data.
func (r *RunRecord) End(outcome Outcome, now time.Time) {
	switch outcome.Status {
	case Completed:
		r.Status, r.Output, r.WakeAt, r.FinishedAt = Completed, outcome.Output, time.Time{}, now
	case Failed:
		r.Status, r.Error, r.WakeAt, r.FinishedAt = Failed, outcome.Error, time.Time{}, now
	default:
		r.Status, r.WakeAt = Waiting, outcome.WakeAt
	}
	if r.Purge && r.Status.Ended() {
		r.forgetData()
	}
}

// Cancel marks r as [Cancelled] at time now with reason for [Store.Cancel]. If
// r.Purge is true, Cancel clears payload data while keeping reason in Error.
func (r *RunRecord) Cancel(reason string, now time.Time) {
	r.Status, r.WakeAt, r.FinishedAt = Cancelled, time.Time{}, now
	if r.Purge {
		r.forgetData()
	}
	r.Error = reason
}

func (r *RunRecord) forgetData() {
	r.Input, r.Context, r.Output, r.Error = PurgedInput, purgedContext, "", ""
}

// Kind identifies the type of operation recorded in a journal [Entry].
type Kind string

const (
	// KindStep records a step from [Run.Step], [Run.Do], or [Run.Go].
	KindStep Kind = "step"
	// KindSleep records a sleep from [Run.Sleep] or [Run.SleepUntil].
	KindSleep Kind = "sleep"
	// KindWait records a token wait from [Run.WaitFor] or [Run.WaitWithin].
	KindWait Kind = "wait"
	// KindInbox records a single read of an [Inbox], named "<token> #<read>"
	// such as "expenses.7.votes #2".
	KindInbox Kind = "inbox"
)

// Entry represents a single line in a run's journal: a step, sleep, wait, or
// inbox read, uniquely identified within the run by Kind and Name.
type Entry struct {
	// Kind identifies the entry type.
	Kind Kind
	// Name is the step or sleep name, the wait token, or the inbox token and
	// read number.
	Name string
	// Status is [Pending], [Completed], or [Failed].
	Status Status
	// Tries is the number of attempts made for a step entry.
	Tries int
	// Output holds the JSON-encoded step return value or resume payload, or
	// empty for a timed-out wait or incomplete entry.
	Output string
	// Error holds the error message from the step's last failed attempt.
	Error string
	// WakeAt is when the sleep ends, the wait times out, or the next retry is
	// scheduled, or the zero time.
	WakeAt time.Time
	// StartedAt is when the run first reached this entry.
	StartedAt time.Time
	// FinishedAt is when the entry completed or failed, or the zero time.
	FinishedAt time.Time
}

// ErrLeaseLost is returned by fenced [Store] write methods ([Store.Record],
// [Store.Wait], [Store.StopWaiting], [Store.SetAttributes], [Store.Renew], and
// [Store.Release]) when the run is no longer [Running] or the caller's [Lease]
// token no longer matches the active lease.
var ErrLeaseLost = errors.New("workflow: advance lost its lease")

// Lease identifies one advance's lease on a workflow run.
//
// [Store.Claim] returns a distinct non-empty Lease per claim, and every
// in-advance [Store] write carries it back so a stalled advance whose lease
// expired cannot overwrite a newer advance's work.
type Lease string

// NewLease generates a unique time-ordered UUIDv7 fencing token for a new
// lease.
func NewLease() Lease {
	return Lease(str.UUID7())
}

// ClaimState reports the outcome of a [Store.Claim] attempt.
type ClaimState int

const (
	// Claimed indicates that the caller acquired the lease and the run is now
	// [Running].
	Claimed ClaimState = iota + 1
	// Held indicates that another worker currently holds the run's lease.
	Held
	// Ended indicates that the run does not exist or has already ended.
	Ended
)

// Claim is the result of [Store.Claim], containing the run record, journal
// entries, and fencing [Lease] when State is [Claimed].
type Claim struct {
	// State reports whether the run was claimed, held, or already ended.
	State ClaimState
	// Run is the claimed run record when State is [Claimed].
	Run RunRecord
	// Entries holds the run's journal entries when State is [Claimed].
	Entries []Entry
	// Lease is the fencing token for this claim when State is [Claimed].
	Lease Lease
}

// Outcome describes how a single advance ended, passed to [Store.Release].
type Outcome struct {
	// Status is [Waiting] when suspended, [Completed] when Handle returned
	// nil, or [Failed] when the run failed permanently.
	Status Status
	// WakeAt is the next scheduled wake-up time for a [Waiting] run, or the
	// zero time when waiting only on a resume.
	WakeAt time.Time
	// Output holds the JSON-encoded return value of a [Completed] workflow.
	Output string
	// Error holds the error message of a [Failed] workflow.
	Error string
}

// Filter selects which runs [Store.List] returns.
type Filter struct {
	// Status matches runs with this status, or all statuses when empty.
	Status Status
	// Workflow matches runs with this registered workflow name, or all
	// workflows when empty.
	Workflow string
	// Attributes matches runs that contain every key-value pair in this map.
	Attributes map[string]string
	// Limit caps the number of returned runs. Zero means no limit.
	Limit int
}

// Matches reports whether run satisfies f's Status, Workflow, and Attributes
// criteria.
func (f Filter) Matches(run RunRecord) bool {
	if f.Status != "" && run.Status != f.Status || f.Workflow != "" && run.Workflow != f.Workflow {
		return false
	}
	for name, value := range f.Attributes {
		if got, ok := run.Attributes[name]; !ok || got != value {
			return false
		}
	}

	return true
}
