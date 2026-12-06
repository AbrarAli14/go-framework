package laravel

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/terminal"
	"go.laravel.com/str"
	"go.laravel.com/workflow"
)

// Workflows registers the package's workflow types alongside
// [Options.Workflows].
func (r *Registrar) Workflows(workflows ...any) {
	r.workflows = append(r.workflows, workflows...)
}

// WorkflowStore registers a named [workflow.Store] that WORKFLOW_STORE can
// select. The built-in store names (database and memory) are reserved and
// cause [New] to return an error.
func (r *Registrar) WorkflowStore(name string, store workflow.Store) {
	r.workflowStores = addStore(r, "workflow", r.workflowStores, name, store, "database", "memory")
}

// newWorkflows returns the application's workflows, kept in its own store,
// or else in the store that WORKFLOW_STORE names. A database store on an
// application without a database fails on its first use.
func newWorkflows(b base, packages *Registrar, options Options) (*workflow.Workflows, error) {
	cfg := b.cfg
	store := options.WorkflowStore
	var storeErr error
	switch name := cfg.Workflow.Store; {
	case store != nil:
	case packages.workflowStores[name] != nil:
		store = packages.workflowStores[name]
	case name == "memory" || name == "" && cfg.App.Env == config.Testing:
		store = workflow.NewMemoryStore()
	case name == "database" || name == "":
		workflowDB, err := b.connection("DB_WORKFLOW_CONNECTION", cfg.Workflow.Connection)
		store, storeErr = workflow.NewDatabaseStore(workflowDB), err
	default:
		storeErr = fmt.Errorf("laravel: WORKFLOW_STORE is set to %q, which isn't a workflow store: use %s, or set Options.WorkflowStore to a store of your own", name, storeNames([]string{"database", "memory"}, packages.workflowStores))
	}

	workflows, err := workflow.New(workflow.Config{
		Workflows: slices.Concat(packages.workflows, options.Workflows),
		Store:     store,
		Logger:    b.logger,
	})

	return workflows, errors.Join(storeErr, err)
}

func workflowCommands() []Command {
	return []Command{
		&workflowListCommand{},
		&workflowShowCommand{},
		&workflowRetryCommand{},
		&workflowCancelCommand{},
		&workflowRecoverCommand{},
		&workflowPruneCommand{},
	}
}

// workflowSelection is which runs workflow:list and workflow:cancel select.
type workflowSelection struct {
	status     workflow.Status
	name       string
	attributes map[string]string
	limit      int
}

func (s *workflowSelection) flags(flags *flag.FlagSet) {
	flags.Func("status", "Only runs with this `status`: pending, running, waiting, completed, failed, or cancelled", func(value string) error {
		status, err := workflow.ParseStatus(value)
		if err != nil {
			return errors.New("expected pending, running, waiting, completed, failed, or cancelled")
		}
		s.status = status

		return nil
	})
	flags.StringVar(&s.name, "name", "", "Only runs of the workflow with this registered `name`")
	flags.Func("attribute", "Only runs with this attribute, as `name=value`; repeat it to require several", func(value string) error {
		name, v, ok := strings.Cut(value, "=")
		if !ok {
			return errors.New("expected `name=value`")
		}
		if s.attributes == nil {
			s.attributes = map[string]string{}
		}
		s.attributes[name] = v

		return nil
	})
	flags.IntVar(&s.limit, "limit", 50, "Select at most this `count` of runs")
}

func (s *workflowSelection) empty() bool {
	return s.status == "" && s.name == "" && len(s.attributes) == 0
}

func (s *workflowSelection) filter() workflow.Filter {
	return workflow.Filter{Status: s.status, Workflow: s.name, Attributes: s.attributes, Limit: max(s.limit, 1)}
}

func noWorkflowRun(id string) error {
	return fmt.Errorf("no workflow run has the ID `%s`", id)
}

type workflowListCommand struct {
	selection workflowSelection
	asJSON    bool
}

func (*workflowListCommand) Name() string        { return "workflow:list" }
func (*workflowListCommand) Description() string { return "List workflow runs, newest first" }

func (l *workflowListCommand) Flags(flags *flag.FlagSet) {
	l.selection.flags(flags)
	flags.BoolVar(&l.asJSON, "json", false, "Print the runs as JSON")
}

// listedRun is a run as workflow:list --json prints it.
type listedRun struct {
	ID         workflow.RunID    `json:"id"`
	Workflow   string            `json:"workflow"`
	Status     workflow.Status   `json:"status"`
	Attributes map[string]string `json:"attributes"`
	WakeAt     time.Time         `json:"wake_at,omitzero"`
	CreatedAt  time.Time         `json:"created_at"`
	FinishedAt time.Time         `json:"finished_at,omitzero"`
}

func (l *workflowListCommand) Run(ctx context.Context, c *console.Console) error {
	runs, err := workflow.From(ctx).Store().List(ctx, l.selection.filter())
	if err != nil {
		return err
	}
	if l.asJSON {
		listed := make([]listedRun, len(runs))
		for i, run := range runs {
			listed[i] = listedRun{ID: run.ID, Workflow: run.Workflow, Status: run.Status, Attributes: run.Attributes, CreatedAt: run.CreatedAt, FinishedAt: run.FinishedAt}
			if !run.Status.Ended() {
				listed[i].WakeAt = run.WakeAt
			}
		}
		encoded, err := json.Marshal(listed)
		if err != nil {
			return err
		}
		c.Line(string(encoded))

		return nil
	}
	if len(runs) == 0 {
		c.Info("No workflow runs found.")
		return nil
	}

	rows := make([][]string, len(runs))
	for i, run := range runs {
		rows[i] = []string{string(run.ID), jobLabel(run.Workflow), paintStatus(c, run.Status), localTime(run.CreatedAt)}
	}
	table(c, []string{"ID", "Workflow", "Status", "Started at"}, rows)

	return nil
}

// paintStatus colors a run's or a step's status: green when it completed,
// red when it failed or was cancelled, and yellow while it isn't done.
func paintStatus(c *console.Console, status workflow.Status) string {
	tone := console.Warning
	switch status {
	case workflow.Completed:
		tone = console.Success
	case workflow.Failed, workflow.Cancelled:
		tone = console.Error
	}

	return c.Paint(tone, string(status))
}

func localTime(t time.Time) string {
	return t.Local().Format(time.DateTime)
}

type workflowShowCommand struct {
	asJSON bool
}

func (*workflowShowCommand) Name() string        { return "workflow:show" }
func (*workflowShowCommand) Description() string { return "Show a workflow run with its steps" }

func (*workflowShowCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The run's ID", Required: true}}
}

func (s *workflowShowCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&s.asJSON, "json", false, "Print the run as JSON")
}

func (s *workflowShowCommand) Run(ctx context.Context, c *console.Console) error {
	id := workflow.RunID(c.Args[0])
	store := workflow.From(ctx).Store()
	run, found, err := store.Find(ctx, id)
	if err != nil {
		return err
	}
	if !found {
		return noWorkflowRun(c.Args[0])
	}
	entries, err := store.Entries(ctx, id)
	if err != nil {
		return err
	}
	if s.asJSON {
		encoded, err := json.Marshal(workflow.NewRunInfo(run, entries))
		if err != nil {
			return err
		}
		c.Line(string(encoded))

		return nil
	}
	showRun(c, run)
	if len(entries) > 0 {
		c.NewLine()
		showEntries(c, entries)
	}

	return nil
}

func showRun(c *console.Console, run workflow.RunRecord) {
	c.Line("Run       " + string(run.ID))
	c.Line("Workflow  " + jobLabel(run.Workflow))
	c.Line("Status    " + paintStatus(c, run.Status))
	c.Line("Queue     " + run.Connection + ":" + run.Queue)
	if run.Purge && run.Status.Ended() {
		c.Line("Input     " + c.Paint(console.Muted, "<data deleted>"))
	} else {
		c.Line("Input     " + run.Input)
	}
	for _, name := range slices.Sorted(maps.Keys(run.Attributes)) {
		c.Line("Attribute " + name + "=" + run.Attributes[name])
	}
	c.Line("Started   " + localTime(run.CreatedAt))
	if !run.FinishedAt.IsZero() {
		c.Line("Finished  " + localTime(run.FinishedAt))
	}
	if !run.WakeAt.IsZero() && !run.Status.Ended() {
		c.Line("Wakes     " + localTime(run.WakeAt))
	}
	if run.Output != "" {
		c.Line("Output    " + run.Output)
	}
	if run.Error != "" {
		label := "Error     "
		if run.Status == workflow.Cancelled {
			label = "Reason    "
		}
		c.Line(label + run.Error)
	}
}

func showEntries(c *console.Console, entries []workflow.Entry) {
	rows := make([][]string, len(entries))
	for i, entry := range entries {
		tries, took := "", ""
		if entry.Kind == workflow.KindStep {
			tries = fmt.Sprint(entry.Tries)
		}
		if !entry.FinishedAt.IsZero() {
			took = c.Paint(console.Muted, terminal.Elapsed(entry.FinishedAt.Sub(entry.StartedAt)))
		}
		rows[i] = []string{string(entry.Kind), entry.Name, paintStatus(c, entry.Status), tries, took, entry.Error}
	}
	table(c, []string{"Kind", "Name", "Status", "Tries", "Took", "Error"}, rows)
}

type workflowRetryCommand struct{}

func (*workflowRetryCommand) Name() string { return "workflow:retry" }
func (*workflowRetryCommand) Description() string {
	return "Continue failed workflow runs from the step that failed"
}

func (*workflowRetryCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The IDs of the failed runs", Required: true, Many: true}}
}

func (*workflowRetryCommand) Run(ctx context.Context, c *console.Console) error {
	workflows := workflow.From(ctx)
	failing := false
	for _, given := range c.Args {
		id := workflow.RunID(given)
		_, found, err := workflows.Store().Find(ctx, id)
		if err != nil {
			return err
		}
		if !found {
			c.Error(noWorkflowRun(given).Error())
			failing = true
			continue
		}
		retried, err := workflows.Retry(ctx, id)
		if err != nil {
			return err
		}
		if !retried {
			c.Errorf("workflow run `%s` hasn't failed, or its data was deleted", id)
			failing = true
			continue
		}
		c.Successf("Workflow run `%s` retried.", id)
	}
	if failing {
		return console.Exit(1)
	}

	return nil
}

type workflowCancelCommand struct {
	selection workflowSelection
	reason    string
	force     bool
}

func (*workflowCancelCommand) Name() string { return "workflow:cancel" }
func (*workflowCancelCommand) Description() string {
	return "Cancel workflow runs, by ID or by a filter"
}

func (*workflowCancelCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The IDs of the runs; omit them to cancel the unfinished runs the filters select", Many: true}}
}

func (k *workflowCancelCommand) Flags(flags *flag.FlagSet) {
	k.selection.flags(flags)
	flags.StringVar(&k.reason, "reason", "", "The `reason` the runs are cancelled, which workflow:show shows")
	flags.BoolVar(&k.force, "force", false, "Cancel the runs a filter selects without asking")
}

func (k *workflowCancelCommand) Run(ctx context.Context, c *console.Console) error {
	workflows := workflow.From(ctx)
	var ids []workflow.RunID
	switch {
	case len(c.Args) > 0 && !k.selection.empty():
		return console.Usagef("give either the IDs of the runs to cancel or filters, not both")
	case len(c.Args) > 0:
		for _, given := range c.Args {
			ids = append(ids, workflow.RunID(given))
		}
	case k.selection.empty():
		return console.Usagef("give the IDs of the runs to cancel, or select them with `--status`, `--name`, or `--attribute`")
	case k.selection.status.Ended():
		return console.Usagef("a run that has completed, failed, or been cancelled can't be cancelled")
	default:
		runs, err := workflows.Store().List(ctx, k.selection.filter())
		if err != nil {
			return err
		}
		for _, run := range runs {
			if !run.Status.Ended() {
				ids = append(ids, run.ID)
			}
		}
		if len(ids) == 0 {
			c.Info("No unfinished workflow runs found.")
			return nil
		}
		if !k.force {
			question := fmt.Sprintf("Cancel %d workflow %s?", len(ids), str.Plural("run", len(ids)))
			confirmed, err := c.Confirm(ctx, question, false)
			if err != nil {
				return err
			}
			if !confirmed {
				c.Info("Command cancelled.")
				return console.Exit(1)
			}
		}
	}

	failing := false
	for _, id := range ids {
		cancelled, err := workflow.Cancel(ctx, id, k.reason)
		if err != nil {
			return err
		}
		if cancelled {
			c.Successf("Workflow run `%s` cancelled.", id)
			continue
		}
		failing = true
		if _, found, err := workflows.Store().Find(ctx, id); err != nil {
			return err
		} else if found {
			c.Errorf("workflow run `%s` has already ended", id)
		} else {
			c.Error(noWorkflowRun(string(id)).Error())
		}
	}
	if failing {
		return console.Exit(1)
	}

	return nil
}

type workflowRecoverCommand struct{}

func (*workflowRecoverCommand) Name() string        { return "workflow:recover" }
func (*workflowRecoverCommand) Description() string { return "Wake overdue workflow runs" }

func (*workflowRecoverCommand) Run(ctx context.Context, c *console.Console) error {
	woken, err := workflow.From(ctx).Recover(ctx)
	if err != nil {
		return err
	}
	if woken == 0 {
		c.Info("No overdue workflow runs found.")
		return nil
	}
	c.Successf("%d workflow %s woken.", woken, str.Plural("run", woken))

	return nil
}

type workflowPruneCommand struct {
	hours int
}

func (*workflowPruneCommand) Name() string        { return "workflow:prune" }
func (*workflowPruneCommand) Description() string { return "Delete old workflow runs" }

func (p *workflowPruneCommand) Flags(flags *flag.FlagSet) {
	flags.IntVar(&p.hours, "hours", 24, "Delete runs that finished more than this many `hours` ago")
}

func (p *workflowPruneCommand) Run(ctx context.Context, c *console.Console) error {
	deleted, err := workflow.From(ctx).Store().Prune(ctx, scope.Now(ctx).Add(-time.Duration(p.hours)*time.Hour))
	if err != nil {
		return err
	}
	if deleted == 0 {
		c.Info("No finished workflow runs found.")
		return nil
	}
	c.Successf("%d workflow %s deleted.", deleted, str.Plural("run", int(deleted)))

	return nil
}
