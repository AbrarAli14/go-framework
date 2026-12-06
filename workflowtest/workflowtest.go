// Package workflowtest tests durable workflows by faking starts with [Fake],
// driving runs step by step with [Start] and [Run], and verifying custom
// workflow stores with [StoreContract].
//
// Install a fake on a test client with [New] to record workflow starts without
// persisting or executing them:
//
//	func TestRegisteringStartsOnboarding(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options())
//		workflows := workflowtest.New(client)
//
//		client.Post("/register", form).AssertRedirect("/dashboard")
//
//		workflows.AssertStarted(func(w workflows.OnboardUser) bool { return w.UserID == 1 })
//	}
//
// To test a workflow's own steps, sleeps, and tokens, start it with [Start]
// and advance it with [Run.Advance] or [Run.Resume]:
//
//	func TestOnboardingCompletesAfterDelay(t *testing.T) {
//		client := laraveltest.New(t, bootstrap.Options(), laraveltest.RefreshDatabase)
//		run := workflowtest.Start(client, workflows.OnboardUser{UserID: user.ID})
//		run.AssertSleeping()
//
//		client.Travel(3 * 24 * time.Hour)
//		run.Advance().AssertCompleted()
//	}
package workflowtest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.laravel.com/internal/fake"
	"go.laravel.com/workflow"
)

// Fake records workflow runs started by an application instead of persisting
// and executing them. Create and install one with [New]. Assertions report
// failures on the test associated with the client passed to [New]. Fake is
// safe for concurrent use.
type Fake struct {
	t       testing.TB
	only    []reflect.Type
	except  []reflect.Type
	started fake.List[workflow.Recorded]
}

// Option configures which workflow types a [Fake] records.
type Option func(f *Fake)

// Only restricts a [Fake] to record only runs matching the concrete types of
// the given values, such as workflowtest.Only(workflows.OnboardUser{}). Other
// workflows start and run as usual.
func Only(workflows ...any) Option {
	return func(f *Fake) { f.only = append(f.only, types(workflows)...) }
}

// Except excludes the concrete types of the given values from being recorded.
// Excluded workflows start and run as usual, while all other workflows are
// recorded.
func Except(workflows ...any) Option {
	return func(f *Fake) { f.except = append(f.except, types(workflows)...) }
}

// New installs a [Fake] on the application that client tests and returns it.
// Inside a database transaction, a workflow start is recorded only after the
// transaction commits.
//
// Assertions on the returned fake report failures to the client's test. New
// fails the test if a workflow fake is already installed, and panics if
// client.Context does not carry a test client.
func New(client interface{ Context() context.Context }, with ...Option) *Fake {
	f := &Fake{}
	for _, option := range with {
		option(f)
	}
	ctx := client.Context()
	f.t = fake.Install(client, "workflowtest.New", "keep the fake that call returned, and assert on it", func(interface{ Services() []any }) bool {
		return workflow.From(ctx).Fake(f)
	})

	return f
}

// Records reports whether f intercepts and records runs of workflow's concrete
// type, based on any [Only] and [Except] options.
func (f *Fake) Records(workflow any) bool {
	t := reflect.TypeOf(workflow)

	return (len(f.only) == 0 || slices.Contains(f.only, t)) && !slices.Contains(f.except, t)
}

// Record stores a started workflow run in the fake.
func (f *Fake) Record(start workflow.Recorded) {
	f.started.Add(start)
}

// Starts returns a copy of every recorded workflow start, in the order they
// started.
func (f *Fake) Starts() []workflow.Recorded {
	return f.started.All()
}

// Started returns all recorded workflow values of type W in the order they
// started.
func (f *Fake) Started[W any]() []W {
	var started []W
	for _, start := range f.Starts() {
		if w, ok := start.Workflow.(W); ok {
			started = append(started, w)
		}
	}

	return started
}

// AssertStarted fails the test unless a workflow of type W was started. When
// match functions are provided, at least one started run of type W must
// satisfy every match function:
//
//	workflows.AssertStarted[workflows.OnboardUser]()
//	workflows.AssertStarted(func(w workflows.OnboardUser) bool { return w.UserID == 1 })
func (f *Fake) AssertStarted[W any](match ...func(W) bool) {
	f.t.Helper()

	started := f.Started[W]()
	if len(matching(started, match)) > 0 {
		return
	}
	if len(match) > 0 && len(started) > 0 {
		f.t.Errorf("workflowtest: expected a run of %s that matches, but none of the %d started matches", reflect.TypeFor[W](), len(started))
		return
	}
	f.t.Errorf("workflowtest: expected a run of %s to start, but none did. Started: %s", reflect.TypeFor[W](), f.names())
}

// AssertStartedTimes fails the test unless workflows of type W were started
// the exact number of times given by times.
func (f *Fake) AssertStartedTimes[W any](times int) {
	f.t.Helper()

	if started := len(f.Started[W]()); started != times {
		f.t.Errorf("workflowtest: expected %d runs of %s to start, but %d did. Started: %s", times, reflect.TypeFor[W](), started, f.names())
	}
}

// AssertNotStarted fails the test if any workflow of type W was started. When
// match functions are provided, it fails only if a started run of type W
// satisfies every match function.
func (f *Fake) AssertNotStarted[W any](match ...func(W) bool) {
	f.t.Helper()

	if found := len(matching(f.Started[W](), match)); found > 0 {
		f.t.Errorf("workflowtest: expected no run of %s to start, but %d did", reflect.TypeFor[W](), found)
	}
}

// AssertNothingStarted fails the test if any workflow was started.
func (f *Fake) AssertNothingStarted() {
	f.t.Helper()

	if len(f.Starts()) > 0 {
		f.t.Errorf("workflowtest: expected no runs to start. Started: %s", f.names())
	}
}

func (f *Fake) names() string {
	starts := f.Starts()
	if len(starts) == 0 {
		return "nothing"
	}
	names := make([]string, len(starts))
	for i, start := range starts {
		names[i] = fmt.Sprintf("%s on %s:%s", start.Name, start.Connection, start.Queue)
	}

	return strings.Join(names, ", ")
}

func matching[W any](started []W, match []func(W) bool) []W {
	return slices.DeleteFunc(started, func(w W) bool {
		return slices.ContainsFunc(match, func(m func(W) bool) bool { return !m(w) })
	})
}

func types(values []any) []reflect.Type {
	t := make([]reflect.Type, len(values))
	for i, v := range values {
		t[i] = reflect.TypeOf(v)
	}

	return t
}

// RunOption configures how [Start] executes a workflow run.
type RunOption func(r *Run)

// WithStep substitutes output for the step named name instead of running that
// step, so a test does not need to fake the external service the step calls:
//
//	run := workflowtest.Start(client, workflows.Checkout{OrderID: 1}, workflowtest.WithStep("charge card", Receipt{ID: "re_1"}))
//
// The replaced step is recorded as completed with 0 tries, which you can check
// with run.AssertStepTries("charge card", 0). WithStep fails the test if
// output cannot be encoded as JSON.
func WithStep(name string, output any) RunOption {
	return func(r *Run) {
		encoded, err := json.Marshal(output)
		if err != nil {
			r.t.Fatalf("workflowtest: the output of the step %q doesn't encode as JSON: %v", name, err)
		}
		r.replacements[name] = string(encoded)
	}
}

// ClaimToken makes the run own token from its start, as
// [workflow.PendingStart.ClaimToken] does, so the test can resume the token
// before the run reaches its wait:
//
//	run := workflowtest.Start(client, workflows.ChargeOrder{OrderID: 42}, workflowtest.ClaimToken(workflows.Charged(42)))
func ClaimToken[S ~string](token S) RunOption {
	return func(r *Run) { r.tokens = append(r.tokens, string(token)) }
}

// Run represents a workflow execution driven inside a test. Create one with
// [Start]. Assertion methods inspect the state captured by the most recent
// [Run.Advance] or [Run.Resume] call, report failures on the test, and return
// r for chaining.
type Run struct {
	t            testing.TB
	client       interface{ Context() context.Context }
	id           workflow.RunID
	replacements map[string]string
	tokens       []string
	info         workflow.RunInfo
	found        bool
}

// Start persists a new run of workflow w on the application that client tests
// and advances it until it completes, fails, or suspends, as a worker would.
// Start fails the test if saving or advancing the run returns an error, and
// panics if client.Context does not carry a test client.
func Start(client interface{ Context() context.Context }, w any, options ...RunOption) *Run {
	ctx := client.Context()
	t := fake.Test(ctx, "workflowtest.Start")
	t.Helper()

	r := &Run{t: t, client: client, replacements: map[string]string{}}
	for _, option := range options {
		option(r)
	}
	id, err := workflow.From(ctx).Save(ctx, w, r.tokens...)
	if err != nil {
		t.Fatalf("workflowtest: the run couldn't be saved: %v", err)
	}
	r.id = id

	return r.Advance()
}

// ID returns the unique identifier of the workflow run.
func (r *Run) ID() workflow.RunID {
	return r.id
}

// Info returns the [workflow.RunInfo] snapshot captured after the most recent
// advance.
func (r *Run) Info() workflow.RunInfo {
	return r.info
}

// Advance executes the next turn of the workflow run, such as after moving the
// clock past a sleep with client.Travel, and returns r for chaining. Advance
// fails the test if advancing or reloading the run returns an error.
func (r *Run) Advance() *Run {
	r.t.Helper()

	ctx := r.client.Context()
	if err := workflow.From(ctx).Advance(ctx, r.id, r.replacements); err != nil {
		r.t.Fatalf("workflowtest: the run couldn't advance: %v", err)
	}
	info, found, err := workflow.Find(ctx, r.id)
	if err != nil {
		r.t.Fatalf("workflowtest: the run couldn't be read: %v", err)
	}
	r.info, r.found = info, found

	return r
}

// Resume delivers value to token, as [workflow.Resume] does, advances the run,
// and returns r for chaining. For a workflow reading from an inbox, call
// Resume once per message in order. Resume fails the test if value cannot be
// encoded as JSON, if the run doesn't own the token, or if resuming or
// advancing the run returns an error. A run owns a token once it reaches a
// wait for it, or from its start with [ClaimToken].
func (r *Run) Resume[T any](token workflow.Token[T], value T) *Run {
	r.t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		r.t.Fatalf("workflowtest: the value for the token %q doesn't encode as JSON: %v", token, err)
	}
	ctx := r.client.Context()
	owner, _, err := workflow.From(ctx).Store().Resume(ctx, string(token), string(encoded))
	switch {
	case err != nil:
		r.t.Fatalf("workflowtest: the token %q couldn't be resumed: %v", token, err)
	case owner == "":
		r.t.Fatalf("workflowtest: the run %s doesn't own the token %q: it hasn't reached a wait for the token, so claim the token at the start with workflowtest.ClaimToken", r.id, token)
	case owner != r.id:
		r.t.Fatalf("workflowtest: the token %q is owned by the run %s, not the run %s", token, owner, r.id)
	}

	return r.Advance()
}

func (r *Run) read() workflow.RunInfo {
	r.t.Helper()

	if !r.found {
		r.t.Fatalf("workflowtest: the run %s is gone from its store", r.id)
	}

	return r.info
}

// String formats the run's status, error, and step history as shown in
// assertion failure messages.
func (r *Run) String() string {
	info := r.info
	if !r.found {
		return fmt.Sprintf("run %s is gone from its store", r.id)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "run %s of %s is %s", info.ID, info.Workflow, info.Status)
	if info.Error != "" {
		fmt.Fprintf(&b, ": %s", info.Error)
	}
	for _, step := range info.Steps {
		fmt.Fprintf(&b, "\n  %s %q %s", step.Kind, step.Name, step.Status)
		if step.Kind == workflow.KindStep {
			fmt.Fprintf(&b, " after %d tries", step.Tries)
		}
		if step.Error != "" {
			fmt.Fprintf(&b, ": %s", step.Error)
		}
	}

	return b.String()
}

// AssertCompleted fails the test unless the workflow run completed without
// error.
func (r *Run) AssertCompleted() *Run {
	r.t.Helper()
	r.is(workflow.Completed, "didn't complete")

	return r
}

// AssertCompletedWith fails the test unless the workflow run completed and its
// output matches expected when both are compared as canonical JSON. It fails
// the test immediately if expected cannot be encoded as JSON.
func (r *Run) AssertCompletedWith(expected any) *Run {
	r.t.Helper()

	if !r.is(workflow.Completed, "didn't complete") {
		return r
	}
	want, err := json.Marshal(expected)
	if err != nil {
		r.t.Fatalf("workflowtest: the expected output doesn't encode as JSON: %v", err)
	}
	if got, want := canonical(r.info.Output), canonical(want); got != want {
		r.t.Errorf("workflowtest: the run returned %s, want %s", got, want)
	}

	return r
}

func canonical(value jsontext.Value) string {
	v := slices.Clone(value)
	if err := v.Canonicalize(); err != nil {
		return string(value)
	}

	return string(v)
}

// AssertFailed fails the test unless the workflow run ended in [workflow.Failed].
func (r *Run) AssertFailed() *Run {
	r.t.Helper()
	r.is(workflow.Failed, "didn't fail")

	return r
}

// AssertFailedWith fails the test unless the workflow run failed with an error
// message containing message.
func (r *Run) AssertFailedWith(message string) *Run {
	r.t.Helper()

	if !r.is(workflow.Failed, "didn't fail") {
		return r
	}
	if !strings.Contains(r.info.Error, message) {
		r.t.Errorf("workflowtest: the run failed with %q, which doesn't contain %q", r.info.Error, message)
	}

	return r
}

// AssertCancelled fails the test unless the workflow run was cancelled.
func (r *Run) AssertCancelled() *Run {
	r.t.Helper()
	r.is(workflow.Cancelled, "wasn't cancelled")

	return r
}

// is reports whether the run has status, and fails the test with what the
// run didn't do when it hasn't.
func (r *Run) is(status workflow.Status, didnt string) bool {
	r.t.Helper()

	if r.read().Status == status {
		return true
	}
	r.t.Errorf("workflowtest: the run %s\n%s", didnt, r)

	return false
}

// AssertSleeping fails the test unless the workflow run is currently waiting
// on a pending sleep.
func (r *Run) AssertSleeping() *Run {
	r.t.Helper()

	info := r.read()
	sleeping := info.Status == workflow.Waiting && slices.ContainsFunc(info.Steps, func(s workflow.StepInfo) bool {
		return s.Kind == workflow.KindSleep && s.Status == workflow.Pending
	})
	if !sleeping {
		r.t.Errorf("workflowtest: the run isn't sleeping\n%s", r)
	}

	return r
}

// AssertWaitingFor fails the test unless the workflow run is currently waiting
// on token via a wait or an inbox. The token may be a string or a
// [workflow.Token].
func (r *Run) AssertWaitingFor[S ~string](token S) *Run {
	r.t.Helper()

	info := r.read()
	if info.Status != workflow.Waiting || !slices.Contains(info.WaitingFor(), string(token)) {
		r.t.Errorf("workflowtest: the run isn't waiting for %q\n%s", token, r)
	}

	return r
}

// AssertRetrying fails the test unless the step named name failed and is
// waiting to be retried.
func (r *Run) AssertRetrying(name string) *Run {
	r.t.Helper()

	info := r.read()
	step, ok := info.Step(workflow.KindStep, name)
	if info.Status != workflow.Waiting || !ok || step.Status != workflow.Pending {
		r.t.Errorf("workflowtest: the step %q isn't waiting to be tried again\n%s", name, r)
	}

	return r
}

// AssertStepRan fails the test unless the step named name has completed.
func (r *Run) AssertStepRan(name string) *Run {
	r.t.Helper()

	if step, ok := r.read().Step(workflow.KindStep, name); !ok || step.Status != workflow.Completed {
		r.t.Errorf("workflowtest: the step %q didn't complete\n%s", name, r)
	}

	return r
}

// AssertStepNotRan fails the test if the workflow run ever reached the step
// named name.
func (r *Run) AssertStepNotRan(name string) *Run {
	r.t.Helper()

	if _, ok := r.read().Step(workflow.KindStep, name); ok {
		r.t.Errorf("workflowtest: the step %q was tried\n%s", name, r)
	}

	return r
}

// AssertStepTries fails the test unless the step named name was attempted the
// exact number of times given by tries. A step stubbed with [WithStep] has 0
// tries.
func (r *Run) AssertStepTries(name string, tries int) *Run {
	r.t.Helper()

	step, ok := r.read().Step(workflow.KindStep, name)
	switch {
	case !ok:
		r.t.Errorf("workflowtest: the step %q wasn't tried\n%s", name, r)
	case step.Tries != tries:
		r.t.Errorf("workflowtest: the step %q was tried %d times, want %d\n%s", name, step.Tries, tries, r)
	}

	return r
}
