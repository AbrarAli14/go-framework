package workflowtest

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"go.laravel.com/workflow"
)

// StoreContract verifies that store implements the full [workflow.Store]
// contract: exclusive run leases, token ownership by one unfinished run,
// resumes that reach only the token's owner, ordered inbox numbering, unique
// keys for active runs, filtering, retries, cancellation,
// pruning, and purging sensitive run data. Pass an empty store to test a
// custom implementation:
//
//	func TestDynamoStore(t *testing.T) {
//		workflowtest.StoreContract(t, t.Context(), dynamo.NewStore(testTable(t)))
//	}
//
// Every store method receives ctx, such as a test client context bound to a
// test database.
func StoreContract(t testing.TB, ctx context.Context, store workflow.Store) {
	t.Helper()

	c := contract{t: t, ctx: ctx, store: store, now: time.UnixMilli(1_800_000_000_000)}
	c.leasesAndJournal()
	c.tokenOwnership()
	c.uniqueKeys()
	c.purging()
	c.leaseFencing()
}

type contract struct {
	t     testing.TB
	ctx   context.Context
	store workflow.Store
	now   time.Time
}

func (c contract) newRun(id workflow.RunID) workflow.NewRun {
	return workflow.NewRun{
		ID:         id,
		Workflow:   "orders.checkout",
		Input:      `{"order_id":1}`,
		Context:    "{}",
		Connection: "sync",
		Queue:      "default",
		CreatedAt:  c.now,
		WakeAt:     c.now,
		Attributes: map[string]string{"tenant": "acme"},
	}
}

func (c contract) check(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c contract) must[T any](value T, err error) T {
	c.t.Helper()
	c.check(err)

	return value
}

func (c contract) ids(runs []workflow.RunRecord) []workflow.RunID {
	ids := make([]workflow.RunID, len(runs))
	for i, run := range runs {
		ids[i] = run.ID
	}

	return ids
}

func (c contract) expect(ok bool, format string, args ...any) {
	c.t.Helper()
	if !ok {
		c.t.Fatalf("workflowtest: the store breaks the contract: "+format, args...)
	}
}

func (c contract) claimed(id workflow.RunID) workflow.Claim {
	c.t.Helper()
	claim := c.must(c.store.Claim(c.ctx, id, 0))
	c.expect(claim.State == workflow.Claimed, "a run whose lease ran out is claimed, but the claim is %v", claim.State)
	c.expect(claim.Lease != "", "a claimed run must receive a non-empty lease token")

	return claim
}

func (c contract) wait(id workflow.RunID, lease workflow.Lease, token string, number int) (string, bool) {
	c.t.Helper()
	value, ok, err := c.store.Wait(c.ctx, id, lease, token, number)
	c.check(err)

	return value, ok
}

func (c contract) expectLeaseLost(err error, what string) {
	c.t.Helper()
	c.expect(errors.Is(err, workflow.ErrLeaseLost), "%s must return ErrLeaseLost, got %v", what, err)
}

func (c contract) resume(token, value string) (workflow.RunID, bool) {
	c.t.Helper()
	owner, due, err := c.store.Resume(c.ctx, token, value)
	c.check(err)

	return owner, due
}

func (c contract) owned(err error, token string, owner workflow.RunID, what string) {
	c.t.Helper()
	owned, ok := errors.AsType[*workflow.TokenOwnedError](err)
	c.expect(ok && owned.Token == token && owned.Owner == owner, "%s fails with the token's owner, but it returned %v", what, err)
}

func (c contract) find(id workflow.RunID) workflow.RunRecord {
	c.t.Helper()
	run, found := c.must2(c.store.Find(c.ctx, id))
	c.expect(found, "run %s was not found", id)

	return run
}

func (c contract) leasesAndJournal() {
	c.t.Helper()
	ctx, store := c.ctx, c.store
	id := workflow.RunID("0190a000-0000-7000-8000-000000000001")

	existing := c.must(store.Create(ctx, c.newRun(id)))
	c.expect(existing == "", "a run without a unique key is created, but Create returned %q", existing)

	claim := c.must(store.Claim(ctx, id, time.Minute))
	c.expect(claim.State == workflow.Claimed, "the first claim takes the lease")
	c.expect(claim.Lease != "", "the first claim returns a non-empty lease token")
	c.expect(claim.Run.Status == workflow.Running && claim.Run.Input == `{"order_id":1}` && len(claim.Entries) == 0, "a claimed run is running with its input and no entries, but it's %+v", claim)
	c.expect(claim.Run.Attributes["tenant"] == "acme", "a run keeps the attributes it started with")
	c.expect(c.must(store.Claim(ctx, id, time.Minute)).State == workflow.Held, "a second claim finds the lease held")
	lease := claim.Lease

	entry := workflow.Entry{Kind: workflow.KindStep, Name: "charge card", Status: workflow.Pending, Tries: 1, Error: "declined", WakeAt: c.now, StartedAt: c.now}
	c.check(store.Record(ctx, id, lease, entry))
	completed := entry
	completed.Status, completed.Tries, completed.Output, completed.Error, completed.FinishedAt = workflow.Completed, 2, `"re_1"`, "", c.now
	c.check(store.Record(ctx, id, lease, completed))
	entries := c.must(store.Entries(ctx, id))
	c.expect(len(entries) == 1 && entries[0].Status == workflow.Completed && entries[0].Tries == 2 && entries[0].Output == `"re_1"` && entries[0].Error == "", "an entry replaces its namesake, but the entries are %+v", entries)

	// A resume for a token that no run owns keeps nothing, and a wait claims
	// the token.
	owner, _ := c.resume("late", "1")
	c.expect(owner == "", "a resume for a token no run owns finds no run, but it found %q", owner)
	_, ok := c.wait(id, lease, "late", 1)
	c.expect(!ok, "a wait gets none of the values sent before the run owned the token")
	waiting, ok := c.must2(store.Waiting(ctx, "late"))
	c.expect(ok && waiting == id, "the run waits for late")
	owner, due := c.resume("late", "2")
	c.expect(owner == id && due, "a resume returns the owner that waits, due")
	value, ok := c.wait(id, lease, "late", 1)
	c.expect(ok && value == "2", "the wait gets the value")
	_, ok = c.must2(store.Waiting(ctx, "late"))
	c.expect(!ok, "a run that took its value doesn't wait")

	// The run still owns the token, so a value that arrives while it
	// doesn't wait queues on it, and an inbox reads on by number.
	owner, due = c.resume("late", "3")
	c.expect(owner == id && !due, "a value for an owner that doesn't wait is queued")
	value, ok = c.wait(id, lease, "late", 2)
	c.expect(ok && value == "3", "an inbox reads the second value")
	_, ok = c.wait(id, lease, "late", 3)
	c.expect(!ok, "the third value hasn't arrived")
	owner, due = c.resume("late", "4")
	c.expect(owner == id && due, "a resume returns the owner that waits for its number, due")
	_, ok = c.wait(id, lease, "timeout", 1)
	c.expect(!ok, "no value has arrived for timeout")
	c.check(store.StopWaiting(ctx, id, lease, "timeout"))
	owner, due = c.resume("timeout", "5")
	c.expect(owner == id && !due, "a run that stopped waiting still owns the token, but isn't due")

	c.check(store.Release(ctx, id, lease, workflow.Outcome{Status: workflow.Waiting}, c.now))
	c.expectLeaseLost(store.Release(ctx, id, lease, workflow.Outcome{Status: workflow.Waiting}, c.now), "releasing an already released run")
	overdue := c.ids(c.must(store.Overdue(ctx, c.now)))
	c.expect(slices.Equal(overdue, []workflow.RunID{id}), "a value the run waits for and hasn't read is due, but the overdue runs are %v", overdue)

	// Reading the value ends the wait, so the run is no longer due.
	lease = c.claimed(id).Lease
	value, ok = c.wait(id, lease, "late", 3)
	c.expect(ok && value == "4", "the wait gets the fourth value")
	c.check(store.Release(ctx, id, lease, workflow.Outcome{Status: workflow.Waiting}, c.now))
	c.expect(len(c.must(store.Overdue(ctx, c.now))) == 0, "taken values aren't due")
	lease = c.claimed(id).Lease
	c.check(store.SetAttributes(ctx, id, lease, map[string]string{"tenant": "acme", "phase": "billing"}))
	c.check(store.Release(ctx, id, lease, workflow.Outcome{Status: workflow.Failed, Error: "the step `charge card` failed"}, c.now))
	c.expect(c.must(store.Claim(ctx, id, time.Minute)).State == workflow.Ended, "a failed run can't be claimed")
	owner, _ = c.resume("late", "6")
	c.expect(owner == "", "a failed run gives up its tokens")

	filter := workflow.Filter{Status: workflow.Failed, Attributes: map[string]string{"phase": "billing"}, Limit: 10}
	listed := c.must(store.List(ctx, filter))
	c.expect(slices.Equal(c.ids(listed), []workflow.RunID{id}) && len(listed[0].Attributes) == 2, "a filter selects runs by status and attributes, but it selected %+v", listed)
	filter.Attributes = maps.Clone(filter.Attributes)
	filter.Attributes["tenant"] = "other"
	c.expect(len(c.must(store.List(ctx, filter))) == 0, "every attribute must match")

	c.expect(c.must(store.Retry(ctx, id, c.now)), "a failed run is retried")
	found := c.find(id)
	c.expect(found.Status == workflow.Pending && found.Error == "", "a retried run is pending without its error")
	c.expect(len(c.must(store.Overdue(ctx, c.now))) == 1, "a retried run is due")
	lease = c.claimed(id).Lease
	value, ok = c.wait(id, lease, "late", 1)
	c.expect(ok && value == "2", "a retried run claims its token again and reads its values again")

	c.expect(c.must(store.Cancel(ctx, id, "closed", c.now)), "an unfinished run is cancelled")
	c.expect(!c.must(store.Cancel(ctx, id, "", c.now)), "a cancelled run isn't cancelled again")
	c.expectLeaseLost(store.Renew(ctx, id, lease, time.Minute), "renewing after cancellation")
	found = c.find(id)
	c.expect(found.Status == workflow.Cancelled && found.Error == "closed", "a cancelled run keeps its reason")
	owner, _ = c.resume("late", "7")
	c.expect(owner == "", "a cancelled run gives up its tokens")

	c.expect(c.must(store.Prune(ctx, c.now)) == 0, "a run that finished at now isn't before it")
	c.expect(c.must(store.Prune(ctx, c.now.Add(time.Second))) == 1, "a finished run is pruned")
	_, exists := c.must2(store.Find(ctx, id))
	c.expect(!exists, "a pruned run is gone")
}

func (c contract) tokenOwnership() {
	c.t.Helper()
	ctx, store := c.ctx, c.store
	const token = "expenses.5.decision"
	owner, rival, later := workflow.RunID("0190a000-0000-7000-8000-000000000006"), workflow.RunID("0190a000-0000-7000-8000-000000000007"), workflow.RunID("0190a000-0000-7000-8000-000000000008")
	claiming := func(id workflow.RunID) workflow.NewRun {
		run := c.newRun(id)
		run.Tokens = []string{token}
		return run
	}

	// One unfinished run owns a token at a time, from its start when it
	// claims the token there.
	_ = c.must(store.Create(ctx, claiming(owner)))
	got, due := c.resume(token, `"early"`)
	c.expect(got == owner && !due, "a run that claims a token at its start keeps the values sent before it waits")
	_, err := store.Create(ctx, claiming(rival))
	c.owned(err, token, owner, "creating a run that claims an owned token")
	_, exists := c.must2(store.Find(ctx, rival))
	c.expect(!exists, "a run whose token was owned isn't saved")
	_ = c.must(store.Create(ctx, c.newRun(later)))
	laterLease := c.must(store.Claim(ctx, later, time.Minute)).Lease
	_, _, err = store.Wait(ctx, later, laterLease, token, 1)
	c.owned(err, token, owner, "waiting for an owned token")
	ownerLease := c.claimed(owner).Lease
	value, ok := c.wait(owner, ownerLease, token, 1)
	c.expect(ok && value == `"early"`, "the owner reads the value sent before it waited")
	c.check(store.Release(ctx, owner, ownerLease, workflow.Outcome{Status: workflow.Completed, Output: "null"}, c.now))

	// A finished run gives the token up, so a stale value reaches no later
	// run.
	got, _ = c.resume(token, `"stale"`)
	c.expect(got == "", "a resume after the owner finished finds no run, but it found %q", got)
	_, ok = c.wait(later, laterLease, token, 1)
	c.expect(!ok, "a later run claims the token and reads none of the old values")
	waiting, ok := c.must2(store.Waiting(ctx, token))
	c.expect(ok && waiting == later, "the later run waits for the token")
	c.expect(c.must(store.Cancel(ctx, later, "", c.now)), "the later run is cancelled")
}

func (c contract) must2[T any](value T, ok bool, err error) (T, bool) {
	c.t.Helper()
	c.check(err)

	return value, ok
}

func (c contract) uniqueKeys() {
	c.t.Helper()
	ctx, store := c.ctx, c.store
	first, second, third := workflow.RunID("0190a000-0000-7000-8000-000000000002"), workflow.RunID("0190a000-0000-7000-8000-000000000003"), workflow.RunID("0190a000-0000-7000-8000-000000000004")
	unique := func(id workflow.RunID) workflow.NewRun {
		run := c.newRun(id)
		run.Unique = "orders.42"
		return run
	}

	c.expect(c.must(store.Create(ctx, unique(first))) == "", "the first run with a key is created")
	c.expect(c.must(store.Create(ctx, unique(second))) == first, "a second run with the key returns the first")
	_, exists := c.must2(store.Find(ctx, second))
	c.expect(!exists, "a run whose key was held isn't saved")
	c.expect(c.must(store.Cancel(ctx, first, "", c.now)), "the run holding the key is cancelled")
	c.expect(c.must(store.Create(ctx, unique(third))) == "", "a finished run gives up its key")
}

func (c contract) purging() {
	c.t.Helper()
	ctx, store := c.ctx, c.store
	id := workflow.RunID("0190a000-0000-7000-8000-000000000005")
	run := c.newRun(id)
	run.Purge = true

	_ = c.must(store.Create(ctx, run))
	lease := c.claimed(id).Lease
	step := workflow.Entry{Kind: workflow.KindStep, Name: "read bank details", Status: workflow.Completed, Tries: 1, Output: `"DE89"`, StartedAt: c.now, FinishedAt: c.now}
	c.check(store.Record(ctx, id, lease, step))
	c.check(store.Release(ctx, id, lease, workflow.Outcome{Status: workflow.Failed, Error: "secret"}, c.now))

	record := c.find(id)
	c.expect(record.Status == workflow.Failed && record.Input == workflow.PurgedInput && record.Error == "" && len(record.Attributes) == 1, "a purged run loses its data but keeps its attributes, but it's %+v", record)
	entries := c.must(store.Entries(ctx, id))
	c.expect(len(entries) == 1 && entries[0].Name == "read bank details" && entries[0].Output == "", "a purged run's entries lose their outputs, but they're %+v", entries)
	c.expect(!c.must(store.Retry(ctx, id, c.now)), "a purged run can't be retried")
}

func (c contract) leaseFencing() {
	c.t.Helper()
	ctx, store := c.ctx, c.store
	id := workflow.RunID("0190a000-0000-7000-8000-000000000009")

	_ = c.must(store.Create(ctx, c.newRun(id)))
	stale := c.claimed(id).Lease
	currentClaim := c.must(store.Claim(ctx, id, time.Minute))
	c.expect(currentClaim.State == workflow.Claimed, "a second worker reclaims an expired lease")
	current := currentClaim.Lease
	c.expect(stale != current, "each claim must issue a distinct lease token")

	currentStep := workflow.Entry{Kind: workflow.KindStep, Name: "charge", Status: workflow.Completed, Tries: 1, Output: `"current"`, StartedAt: c.now, FinishedAt: c.now}
	staleStep := currentStep
	staleStep.Output = `"stale"`
	c.check(store.Record(ctx, id, current, currentStep))
	c.check(store.SetAttributes(ctx, id, current, map[string]string{"owner": "current"}))
	_, ok := c.wait(id, current, "fenced.active", 1)
	c.expect(!ok, "current worker waits on fenced.active")

	c.expectLeaseLost(store.Record(ctx, id, stale, staleStep), "stale Record")
	c.expectLeaseLost(store.Record(ctx, id, "", staleStep), "empty-lease Record")
	entries := c.must(store.Entries(ctx, id))
	c.expect(len(entries) == 1 && entries[0].Output == `"current"`, "stale Record must not overwrite entries, got %+v", entries)

	_, _, err := store.Wait(ctx, id, stale, "fenced.stale", 1)
	c.expectLeaseLost(err, "stale Wait")
	_, waiting := c.must2(store.Waiting(ctx, "fenced.stale"))
	c.expect(!waiting, "stale Wait must not claim a token")

	c.expectLeaseLost(store.StopWaiting(ctx, id, stale, "fenced.active"), "stale StopWaiting")
	owner, waiting := c.must2(store.Waiting(ctx, "fenced.active"))
	c.expect(waiting && owner == id, "stale StopWaiting must not clear the active wait")

	c.expectLeaseLost(store.SetAttributes(ctx, id, stale, map[string]string{"owner": "stale"}), "stale SetAttributes")
	found := c.find(id)
	c.expect(found.Attributes["owner"] == "current", "stale SetAttributes must not overwrite attributes, got %+v", found.Attributes)

	c.expectLeaseLost(store.Renew(ctx, id, stale, time.Minute), "stale Renew")
	c.expectLeaseLost(store.Release(ctx, id, stale, workflow.Outcome{Status: workflow.Completed, Output: `"stale"`}, c.now), "stale Release(Completed)")
	c.expectLeaseLost(store.Release(ctx, id, stale, workflow.Outcome{Status: workflow.Waiting}, c.now), "stale Release(Waiting)")
	c.expectLeaseLost(store.Release(ctx, id, "", workflow.Outcome{Status: workflow.Completed, Output: `"empty"`}, c.now), "empty-lease Release")
	c.expect(c.find(id).Status == workflow.Running, "stale Release must leave run Running")

	c.check(store.Renew(ctx, id, current, time.Minute))
	c.check(store.Release(ctx, id, current, workflow.Outcome{Status: workflow.Completed, Output: `"current"`}, c.now))
	finished := c.find(id)
	c.expect(finished.Status == workflow.Completed && finished.Output == `"current"`, "current worker completes the run, got %+v", finished)

	c.expectLeaseLost(store.Renew(ctx, id, current, time.Minute), "Renew after Release")
	c.expectLeaseLost(store.StopWaiting(ctx, id, current, "fenced.active"), "StopWaiting after Release")
	_, _, err = store.Wait(ctx, id, current, "fenced.after", 1)
	c.expectLeaseLost(err, "Wait after Release")
	c.expectLeaseLost(store.SetAttributes(ctx, id, current, map[string]string{}), "SetAttributes after Release")
}
