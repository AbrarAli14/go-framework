// Package workflow runs durable, multi-step processes that span hours or days
// and survive sleeps, webhooks, deploys, and worker restarts.
//
// Define a workflow as a struct whose fields hold its input, with a Handle
// method that receives a [*Run]. Perform durable work through methods on
// [Run] such as [Run.Step], [Run.Do], [Run.Sleep], and [Run.WaitFor]:
//
//	func (o OnboardUser) Handle(run *workflow.Run) error {
//		if err := run.Do("send welcome email", o.sendWelcomeEmail); err != nil {
//			return err
//		}
//		if err := run.Sleep(3 * 24 * time.Hour); err != nil {
//			return err
//		}
//		projects, err := run.Step("count projects", o.countProjects)
//		if err != nil || projects > 0 {
//			return err
//		}
//
//		return run.Do("send tips", o.sendTips)
//	}
//
// Register workflow types in laravel.Options.Workflows and start runs with
// [Start] or [StartOnce]. Each advance runs as a queued job: the worker calls
// Handle from the top, returns previously recorded results from the journal
// without re-running completed operations, and executes the first unrecorded
// operation. When a run must wait for a sleep, a [Token], or a step retry,
// that operation suspends the run and ends the advance so a later job resumes
// from the same point.
package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"

	"go.laravel.com/internal/fake"
	"go.laravel.com/internal/scope"
)

// RunID uniquely identifies a workflow run as a UUIDv7 string, so IDs sort in
// creation order and can be stored in UUID or text database columns.
type RunID string

// Status represents the lifecycle state of a workflow run or a journal entry.
type Status string

const (
	// Pending indicates a run waiting for its first advance or a journal entry
	// that has not finished yet.
	Pending Status = "pending"
	// Running indicates a run currently held and advanced by a worker.
	Running Status = "running"
	// Waiting indicates a run suspended on a sleep, a token wait, or a step
	// retry backoff.
	Waiting Status = "waiting"
	// Completed indicates a run whose Handle returned nil or an entry that
	// finished.
	Completed Status = "completed"
	// Failed indicates a run that returned an error or violated a replay rule,
	// or a step that exhausted its tries.
	Failed Status = "failed"
	// Cancelled indicates a run stopped by [Cancel] or workflow:cancel.
	Cancelled Status = "cancelled"
)

// ParseStatus parses a status name such as "pending" or "failed" into a
// [Status]. It returns an error if name is not a recognized status.
func ParseStatus(name string) (Status, error) {
	status := Status(name)
	switch status {
	case Pending, Running, Waiting, Completed, Failed, Cancelled:
		return status, nil
	}

	return "", fmt.Errorf("workflow: %q isn't a status: use pending, running, waiting, completed, failed, or cancelled", name)
}

// Ended reports whether s is a terminal status ([Completed], [Failed], or
// [Cancelled]) that will not advance again.
func (s Status) Ended() bool {
	return s == Completed || s == Failed || s == Cancelled
}

// Token identifies an external signal that a run waits for and specifies the
// Go type T of the value delivered by [Resume]. Define a helper function so
// the workflow and the resuming caller share the same token format and type:
//
//	func Decision(expenseID int64) workflow.Token[Decision] {
//		return workflow.Token[Decision](fmt.Sprintf("expenses.%d.decision", expenseID))
//	}
//
// A token is an identifier, not a secret. Because its underlying type is
// string, models and workflow structs can store it directly.
type Token[T any] string

// Options configures a workflow's default behavior. Implement a
// WorkflowOptions() workflow.Options method on a workflow struct to set them:
//
//	func (Checkout) WorkflowOptions() workflow.Options {
//		return workflow.Options{Queue: "workflows"}
//	}
type Options struct {
	// Queue names the default queue for the workflow's advance jobs unless
	// overridden by [OnQueue]. An empty string uses the connection's default
	// queue.
	Queue string
}

// Config configures the [Workflows] registry built by [New].
type Config struct {
	// Workflows lists one value of each workflow type the application starts,
	// such as workflows.OnboardUser{}.
	Workflows []any
	// Store persists workflow runs and journals. Nil uses [NewMemoryStore].
	Store Store
	// Logger receives warning logs when a step fails and is scheduled for
	// retry. Nil uses [slog.Default].
	Logger *slog.Logger
}

// Workflows holds an application's registered workflow definitions and their
// backing [Store]. Retrieve the application's instance with [From].
type Workflows struct {
	store  Store
	byName map[string]*definition
	byType map[reflect.Type]*definition
	logger *slog.Logger
	starts fake.Slot[Recorder]
}

// New constructs a [Workflows] registry from cfg. It returns an error if any
// workflow value is nil, lacks a valid Handle or Failed signature, has an
// empty name, or collides with another workflow's name.
func New(cfg Config) (*Workflows, error) {
	w := &Workflows{
		store:  cfg.Store,
		byName: map[string]*definition{},
		byType: map[reflect.Type]*definition{},
		logger: cmp.Or(cfg.Logger, slog.Default()),
	}
	if w.store == nil {
		w.store = NewMemoryStore()
	}

	var errs []error
	for _, workflow := range cfg.Workflows {
		d, err := define(workflow)
		if err != nil {
			errs = append(errs, fmt.Errorf("workflow: %w", err))
			continue
		}
		if other, ok := w.byName[d.name]; ok && other.typ != d.typ {
			errs = append(errs, fmt.Errorf("workflow: %s and %s are both named %s: give one a WorkflowName method", other.typ, d.typ, d.name))
			continue
		}
		w.byName[d.name], w.byType[d.typ] = d, d
	}

	return w, errors.Join(errs...)
}

// From returns the [Workflows] registry from the application scope in ctx. Use
// it for operations not covered by package-level helpers, such as querying the
// backing [Store] directly:
//
//	runs, err := workflow.From(ctx).Store().List(ctx, workflow.Filter{Status: workflow.Failed})
//
// From panics if ctx does not carry an application scope or if the application
// has no workflows service registered.
func From(ctx context.Context) *Workflows {
	return from(ctx, "workflow.From")
}

// from returns the application's workflows, naming function in the panic.
func from(ctx context.Context, function string) *Workflows {
	for _, s := range scope.Get[interface{ Services() []any }](ctx, function).Services() {
		if w, ok := s.(*Workflows); ok {
			return w
		}
	}
	panic(function + " needs an application with workflows, but the application has none: build it with laravel.New")
}

// Store returns the backing [Store] that persists workflow runs.
func (w *Workflows) Store() Store {
	return w.store
}

// Jobs returns the internal queue job types required to advance workflow runs.
func Jobs() []any {
	return []any{advanceJob{}}
}

// A definition is a workflow type: its name, its options, and how to call
// its methods.
type definition struct {
	name    string
	typ     reflect.Type
	options Options
	// handle is a method expression: func(W, *Run) error, or
	// func(W, *Run) (T, error).
	handle reflect.Value
	output bool
	// failed is a method expression func(W, context.Context, error) error,
	// or invalid.
	failed reflect.Value
}

var (
	runType     = reflect.TypeFor[*Run]()
	contextType = reflect.TypeFor[context.Context]()
	errorType   = reflect.TypeFor[error]()
)

// define reads a workflow's methods. A workflow has Handle(run *Run) error
// or Handle(run *Run) (T, error), and may have Failed, WorkflowName, and
// WorkflowOptions.
func define(workflow any) (*definition, error) {
	if workflow == nil {
		return nil, errors.New("a workflow is nil: list a value of each workflow type, such as workflows.OnboardUser{}")
	}
	typ := reflect.TypeOf(workflow)
	d := &definition{typ: typ, name: defaultName(typ)}
	if named, ok := workflow.(interface{ WorkflowName() string }); ok {
		d.name = named.WorkflowName()
	}
	if with, ok := workflow.(interface{ WorkflowOptions() Options }); ok {
		d.options = with.WorkflowOptions()
	}
	if d.name == "" {
		return nil, fmt.Errorf("the workflow %s has an empty WorkflowName", typ)
	}

	handle, ok := typ.MethodByName("Handle")
	if !ok {
		return nil, fmt.Errorf("%s isn't a workflow: give it a method Handle(run *workflow.Run) error", typ)
	}
	ft := handle.Func.Type()
	takesRun := ft.NumIn() == 2 && ft.In(1) == runType
	switch {
	case takesRun && ft.NumOut() == 1 && ft.Out(0) == errorType:
	case takesRun && ft.NumOut() == 2 && ft.Out(1) == errorType:
		d.output = true
	default:
		return nil, fmt.Errorf("the method %s.Handle has the wrong signature: it takes (run *workflow.Run) and returns an error, or a value and an error", typ)
	}
	d.handle = handle.Func

	if failed, ok := typ.MethodByName("Failed"); ok {
		ft := failed.Func.Type()
		if ft.NumIn() != 3 || ft.In(1) != contextType || ft.In(2) != errorType || ft.NumOut() != 1 || ft.Out(0) != errorType {
			return nil, fmt.Errorf("the method %s.Failed has the wrong signature: it takes (ctx context.Context, err error) and returns an error", typ)
		}
		d.failed = failed.Func
	}

	return d, nil
}

// defaultName is the workflow's type with its package path, such as
// app/workflows.OnboardUser.
func defaultName(typ reflect.Type) string {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.PkgPath() == "" {
		return typ.String()
	}

	return typ.PkgPath() + "." + typ.Name()
}

func (w *Workflows) definitionOf(workflow any) (*definition, error) {
	d, ok := w.byType[reflect.TypeOf(workflow)]
	if !ok {
		return nil, fmt.Errorf("workflow: %T isn't a workflow the application knows: add %T{} to laravel.Options.Workflows", workflow, workflow)
	}

	return d, nil
}
