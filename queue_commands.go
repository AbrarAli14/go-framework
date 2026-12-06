package laravel

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/console"
	"go.laravel.com/internal/querylog"
	"go.laravel.com/internal/scope"
	"go.laravel.com/internal/terminal"
	"go.laravel.com/queue"
	"go.laravel.com/queue/sqsqueue"
	"go.laravel.com/str"
)

func (a *App) queueCommands() []Command {
	return []Command{
		&queueWorkCommand{app: a},
		&queueClearCommand{},
		&queueRestartCommand{app: a},
		&queuePauseCommand{app: a},
		&queuePauseCommand{app: a, resume: true},
		&queueFailedCommand{},
		&queueRetryCommand{app: a},
		&queueForgetCommand{},
		&queueFlushCommand{},
		&queueRetryBatchCommand{},
		&queuePruneBatchesCommand{},
	}
}

const (
	restartKey    = "laravel:queue-restart"
	allPausedKey  = "laravel:queues-paused"
	signalsKeptOn = 10 * 365 * 24 * time.Hour
	maxErrorWait  = time.Minute
)

func pausedKey(connection, queue string) string {
	return "laravel:queue-paused:" + connection + ":" + queue
}

type queueWorkCommand struct {
	app *App

	queues        string
	concurrency   int
	sleep         int
	maxJobs       int
	maxTime       int
	stopWhenEmpty bool
}

func (*queueWorkCommand) Name() string        { return "queue:work" }
func (*queueWorkCommand) Description() string { return "Process jobs on the queue" }

func (*queueWorkCommand) LongRunning() bool { return true }

func (*queueWorkCommand) Arguments() []Argument {
	return []Argument{{Name: "CONNECTION", Description: "The connection to work; omit it for the default connection"}}
}

func (w *queueWorkCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&w.queues, "queue", "", "The `queues` to work, in priority order, such as high,default")
	flags.IntVar(&w.concurrency, "concurrency", 1, "The `count` of jobs to run at the same time")
	flags.IntVar(&w.sleep, "sleep", 3, "How many `seconds` to wait before checking again when no job is available")
	flags.IntVar(&w.maxJobs, "max-jobs", 0, "Stop after taking this `count` of jobs, once they finish")
	flags.IntVar(&w.maxTime, "max-time", 0, "Stop after this many `seconds`, once running jobs finish")
	flags.BoolVar(&w.stopWhenEmpty, "stop-when-empty", false, "Stop once the queues are empty")
}

func (w *queueWorkCommand) Run(ctx context.Context, c *console.Console) error {
	if w.concurrency < 1 || w.concurrency > 65535 {
		return usage(usageError{message: fmt.Sprintf("invalid value `%d` for `--concurrency`\nexpected a number from 1 to 65535", w.concurrency)})
	}
	worker, connection, queues, err := w.worker(ctx, c.Args)
	if err != nil {
		return err
	}
	named := make([]string, len(queues))
	for i, name := range queues {
		named[i] = fmt.Sprintf("`%s:%s`", connection, name)
	}
	c.Infof("Processing jobs from %s. Press Ctrl+C to stop.", strings.Join(named, ", "))

	host := Host{Kind: HostWorker, Connection: connection, Queues: slices.Clone(queues)}
	ctx = withHost(ctx, host)
	stopTicks := make(chan struct{})
	ticking := w.app.startTicks(stopTicks, host)
	defer func() {
		close(stopTicks)
		w.app.finishTicks(ctx, ticking, host, c.Warnf)
	}()

	var deadline time.Time
	if w.maxTime > 0 {
		deadline = time.Now().Add(time.Duration(w.maxTime) * time.Second)
	}
	signals := newWorkerSignals(querylog.Quiet(ctx), w.app.cache, connection, queues)
	sleep := time.Duration(w.sleep) * time.Second
	slots := make(chan struct{}, w.concurrency)
	var running sync.WaitGroup
	var printing sync.Mutex
	errorWait := time.Duration(0)
	taken := 0
	// jobs run to the end when the worker is told to stop.
	jobCtx := context.WithoutCancel(ctx)

	wait := func(d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
loop:
	for {
		if ctx.Err() != nil || (w.maxJobs > 0 && taken >= w.maxJobs) || (!deadline.IsZero() && !time.Now().Before(deadline)) {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			continue
		}

		restart, unpaused := signals.check(querylog.Quiet(ctx), c, &printing)
		if restart {
			<-slots
			printing.Lock()
			c.Info("Restart signal received.")
			printing.Unlock()
			break
		}
		var job queue.Reserved
		err = nil
		if len(unpaused) > 0 {
			job, err = worker.Reserve(ctx, unpaused)
		}
		switch {
		// A job reserved as the worker was told to stop already has an
		// attempt counted, so it runs like the jobs in flight.
		case ctx.Err() != nil && job == nil:
			<-slots
		case err != nil:
			<-slots
			if w.stopWhenEmpty {
				running.Wait()
				return err
			}
			errorWait = min(max(cmp.Or(errorWait*2, sleep), time.Second), maxErrorWait)
			printing.Lock()
			c.Errorf("couldn't reserve a job, trying again in %s: %v", terminal.Elapsed(errorWait), err)
			printing.Unlock()
			wait(errorWait)
		case job == nil:
			<-slots
			errorWait = 0
			if w.stopWhenEmpty {
				if len(slots) == 0 {
					break loop
				}
				// A running job may dispatch more, so look again once it's done.
				running.Wait()
				continue
			}
			wait(sleep)
		default:
			errorWait = 0
			taken++
			running.Go(func() { w.process(jobCtx, worker, job, c, &printing, slots) })
		}
	}

	if n := len(slots); n > 0 {
		printing.Lock()
		c.Infof("Waiting for %d running %s to finish.", n, str.Plural("job", n))
		printing.Unlock()
	}
	running.Wait()

	return nil
}

// worker returns the worker for the connection that args name, or else
// the default one, with the connection's name and the queues it works.
func (w *queueWorkCommand) worker(ctx context.Context, args []string) (*queue.Worker, string, []string, error) {
	q := queue.From(ctx)
	connection := q.DefaultConnection()
	if len(args) > 0 {
		connection = args[0]
	}
	own, ok := q.QueueOf(connection)
	if !ok {
		return nil, "", nil, fmt.Errorf("queue connection `%s` isn't defined", connection)
	}
	if err := q.CheckConnection(connection); err != nil {
		return nil, "", nil, err
	}
	worker, err := q.Worker(connection)
	if err != nil {
		return nil, "", nil, err
	}
	queues := []string{own}
	if w.queues != "" {
		queues = strings.Split(w.queues, ",")
	}

	return worker, connection, queues, nil
}

func (w *queueWorkCommand) process(ctx context.Context, worker *queue.Worker, job queue.Reserved, c *console.Console, printing *sync.Mutex, slots chan struct{}) {
	defer func() { <-slots }()
	processed, err := worker.Process(ctx, job)
	printing.Lock()
	defer printing.Unlock()
	if errors.Is(err, queue.ErrReservationLost) {
		if c.Verbosity != console.Quiet {
			c.Warn("another worker took over a job after its reservation lapsed")
		}
		return
	}
	if err != nil {
		c.Errorf("a job couldn't be settled: %v", err)
		return
	}
	// Failures are reported to the logs, so --quiet hides every job line.
	if c.Verbosity == console.Quiet {
		return
	}

	line := jobLabel(processed.Name)
	if processed.Outcome != queue.Succeeded {
		line += " " + processed.Outcome.String()
	}
	line += "  " + terminal.Muted.Paint(terminal.Elapsed(processed.Duration), terminal.Detect(c.Stderr()))
	if processed.Err != nil {
		line += "\n" + processed.Err.Error()
	}
	switch processed.Outcome {
	case queue.Succeeded:
		c.Success(line)
	case queue.Retrying:
		c.Warn(line)
	case queue.Failed:
		c.Error(line)
	default:
		c.Info(line)
	}
}

// jobLabel is a job's name without the application's module, as the worker
// prints it.
func jobLabel(name string) string {
	return strings.TrimPrefix(name, "app/")
}

// workerSignals reads queue:restart's and queue:pause's signals from the
// cache before each job.
type workerSignals struct {
	cache       *cache.Cache
	connection  string
	queues      []string
	startedWith string
	paused      []bool
}

func newWorkerSignals(ctx context.Context, c *cache.Cache, connection string, queues []string) *workerSignals {
	s := &workerSignals{cache: c, connection: connection, queues: queues, paused: make([]bool, len(queues))}
	s.startedWith, _, _ = c.Get[string](ctx, restartKey)

	return s
}

// check reports whether a restart was signalled since the worker started,
// and which of its queues aren't paused.
func (s *workerSignals) check(ctx context.Context, c *console.Console, printing *sync.Mutex) (bool, []string) {
	restart, _, err := s.cache.Get[string](ctx, restartKey)
	if err == nil && restart != s.startedWith {
		return true, nil
	}
	all, _ := s.cache.Has(ctx, allPausedKey)
	var unpaused []string
	for i, name := range s.queues {
		paused, _ := s.cache.Has(ctx, pausedKey(s.connection, name))
		paused = paused || all
		if paused != s.paused[i] {
			s.paused[i] = paused
			printing.Lock()
			if paused {
				c.Infof("Queue `%s` paused.", name)
			} else {
				c.Infof("Queue `%s` resumed.", name)
			}
			printing.Unlock()
		}
		if !paused {
			unpaused = append(unpaused, name)
		}
	}

	return false, unpaused
}

type queueClearCommand struct {
	queue string
}

func (*queueClearCommand) Name() string        { return "queue:clear" }
func (*queueClearCommand) Description() string { return "Delete all jobs on a queue" }

func (*queueClearCommand) Arguments() []Argument {
	return []Argument{{Name: "CONNECTION", Description: "The connection; omit it for the default connection"}}
}

func (q *queueClearCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&q.queue, "queue", "", "The `queue` to clear; omit it for the connection's queue")
}

func (q *queueClearCommand) Run(ctx context.Context, c *console.Console) error {
	jobs := queue.From(ctx)
	connection := jobs.DefaultConnection()
	if len(c.Args) > 0 {
		connection = c.Args[0]
	}
	own, ok := jobs.QueueOf(connection)
	if !ok {
		return fmt.Errorf("queue connection `%s` isn't defined", connection)
	}
	name := cmp.Or(q.queue, own)
	deleted, err := jobs.Clear(ctx, connection, name)
	switch {
	case err != nil:
		return err
	case deleted == 0:
		c.Infof("No jobs found on `%s:%s`.", connection, name)
	default:
		c.Successf("%d %s cleared from `%s:%s`.", deleted, str.Plural("job", int(deleted)), connection, name)
	}

	return nil
}

// sharedCache returns the cache that reaches every worker, failing for one
// that keeps nothing and warning for one that reaches only this process.
func sharedCache(app *App, c *console.Console) (*cache.Cache, error) {
	switch app.cache.Store().(type) {
	case cache.DiscardStore, *cache.DiscardStore:
		return nil, fmt.Errorf("cache store `%s` keeps nothing, so no worker would see this; set `CACHE_STORE` to a shared store, such as `database`", app.Config().Cache.Store)
	case *cache.MemoryStore:
		c.Warnf("Cache store `%s` only reaches this process. Set `CACHE_STORE` to a shared store, such as `database`.", app.Config().Cache.Store)
	}

	return app.cache, nil
}

type queueRestartCommand struct{ app *App }

func (*queueRestartCommand) Name() string        { return "queue:restart" }
func (*queueRestartCommand) Description() string { return "Restart the queue workers" }

func (q *queueRestartCommand) Run(ctx context.Context, c *console.Console) error {
	shared, err := sharedCache(q.app, c)
	if err != nil {
		return err
	}
	if err := shared.Put(ctx, restartKey, time.Now().Format(time.RFC3339Nano), signalsKeptOn); err != nil {
		return err
	}
	c.Success("Restart signal sent.")

	return nil
}

type queuePauseCommand struct {
	app *App

	resume bool
	all    bool
}

func (p *queuePauseCommand) Name() string {
	if p.resume {
		return "queue:continue"
	}

	return "queue:pause"
}

func (p *queuePauseCommand) Description() string {
	if p.resume {
		return "Continue a paused queue"
	}

	return "Pause a queue"
}

func (*queuePauseCommand) Arguments() []Argument {
	return []Argument{{Name: "QUEUE", Description: "The queue, as connection:queue, or a queue on the default connection"}}
}

func (p *queuePauseCommand) Flags(flags *flag.FlagSet) {
	if p.resume {
		flags.BoolVar(&p.all, "all", false, "Continue every queue that queue:pause --all paused")
	} else {
		flags.BoolVar(&p.all, "all", false, "Pause every queue on every connection")
	}
}

func (p *queuePauseCommand) Run(ctx context.Context, c *console.Console) error {
	key, label := allPausedKey, "All queues"
	switch {
	case p.all && len(c.Args) > 0:
		return console.Usagef("give a queue or `--all`, not both")
	case !p.all && len(c.Args) == 0:
		return console.Usagef("missing required argument `<QUEUE>`")
	case !p.all:
		connection, name, ok := strings.Cut(c.Args[0], ":")
		if !ok {
			connection, name = queue.From(ctx).DefaultConnection(), c.Args[0]
		}
		own, defined := queue.From(ctx).QueueOf(connection)
		if !defined {
			return fmt.Errorf("queue connection `%s` isn't defined", connection)
		}
		name = cmp.Or(name, own)
		key, label = pausedKey(connection, name), fmt.Sprintf("Queue `%s:%s`", connection, name)
	}
	shared, err := sharedCache(p.app, c)
	if err != nil {
		return err
	}

	if !p.resume {
		if err := shared.Put(ctx, key, true, signalsKeptOn); err != nil {
			return err
		}
		c.Success(label + " paused.")

		return nil
	}

	wasPaused, err := shared.Has(ctx, key)
	if err == nil {
		err = shared.Forget(ctx, key)
	}
	switch {
	case err != nil:
		return err
	case p.all:
		c.Success("All queues resumed.")
		return nil
	case wasPaused:
		c.Success(label + " resumed.")
	default:
		c.Info(label + " isn't paused.")
	}
	if all, _ := shared.Has(ctx, allPausedKey); all {
		c.Warn("All queues are still paused. Continue them with `queue:continue --all`.")
	}

	return nil
}

// failedNotKept is what queue:failed and queue:flush warn when failed jobs
// aren't kept, and errFailedNotKept is the error of the commands that need
// them.
const failedNotKept = "Failed jobs aren't kept. The application has no database, or `config.Queue.Failed.Discard` is set."

var errFailedNotKept = errors.New("failed jobs aren't kept; the application has no database, or `config.Queue.Failed.Discard` is set")

type queueFailedCommand struct{}

func (*queueFailedCommand) Name() string        { return "queue:failed" }
func (*queueFailedCommand) Description() string { return "List failed queue jobs" }

func (q *queueFailedCommand) Run(ctx context.Context, c *console.Console) error {
	failed := queue.From(ctx).Failed()
	if failed == nil {
		c.Warn(failedNotKept)
		return nil
	}
	jobs, err := failed.All(ctx)
	if err != nil {
		return err
	}
	if len(jobs) == 0 {
		c.Info("No failed jobs found.")
		return nil
	}
	rows := make([][]string, len(jobs))
	for i, job := range jobs {
		rows[i] = []string{string(job.ID), job.Connection + ":" + job.Queue, jobLabel(job.Name()), job.FailedAt.Local().Format(time.DateTime)}
	}
	table(c, []string{"ID", "Queue", "Job", "Failed at"}, rows)

	return nil
}

type queueRetryCommand struct{ app *App }

func (*queueRetryCommand) Name() string        { return "queue:retry" }
func (*queueRetryCommand) Description() string { return "Retry failed queue jobs" }

func (*queueRetryCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The IDs of the failed jobs, all, or a Laravel Cloud URL for failed jobs it kept", Required: true, Many: true}}
}

func (q *queueRetryCommand) Run(ctx context.Context, c *console.Console) error {
	failing := false
	var ids []string
	for _, id := range c.Args {
		if !sqsqueue.IsCloudURL(id) {
			ids = append(ids, id)
			continue
		}
		failing = !retryFromCloud(ctx, q.app, c, id) || failing
	}
	if len(ids) == 0 {
		if failing {
			return console.Exit(1)
		}
		return nil
	}

	failed := queue.From(ctx).Failed()
	if failed == nil {
		return errFailedNotKept
	}

	var jobs []queue.FailedJob
	var missing []string
	if ids[0] == "all" {
		var err error
		if jobs, err = failed.All(ctx); err != nil {
			return err
		}
		if len(jobs) == 0 {
			c.Info("No failed jobs found.")
		}
		slices.Reverse(jobs)
	} else {
		for _, id := range ids {
			job, ok, err := failed.Find(ctx, queue.JobID(id))
			if err != nil {
				return err
			}
			if !ok {
				missing = append(missing, id)
				continue
			}
			jobs = append(jobs, job)
		}
	}

	for _, id := range missing {
		c.Errorf("no failed job has the ID `%s`", id)
		failing = true
	}
	if !retry(ctx, c, jobs, nil) || failing {
		return console.Exit(1)
	}

	return nil
}

// retryFromCloud puts the failed jobs that Laravel Cloud kept, at url,
// back on their queues, and reports whether every one went back.
func retryFromCloud(ctx context.Context, app *App, c *console.Console, url string) bool {
	cloud, ok := app.Config().Queue.Connections["cloud"]
	if !ok || cloud.Driver != "cloud" {
		c.Errorf("no failed job has the ID `%s`", url)
		return false
	}
	encrypter, err := app.encrypter()
	if err != nil {
		c.Error(err.Error())
		return false
	}
	jobs, err := sqsqueue.CloudFailedJobs(ctx, url, encrypter, nil)
	if err != nil {
		c.Error(err.Error())
		return false
	}
	if len(jobs) == 0 {
		c.Errorf("no failed jobs were found at `%s`", url)
		return false
	}

	return retry(ctx, c, jobs, func(job queue.FailedJob) { sqsqueue.Retried(ctx, cloud.Cloud, app.kernel.Logger, job) })
}

// retry puts each of jobs back on its queue, calls retried, if it isn't
// nil, with each one that went back, and reports whether every one did.
func retry(ctx context.Context, c *console.Console, jobs []queue.FailedJob, retried func(job queue.FailedJob)) bool {
	ok := true
	for _, job := range jobs {
		if err := queue.From(ctx).Retry(ctx, job); err != nil {
			c.Errorf("failed job `%s` couldn't be retried: %v", job.ID, err)
			ok = false
			continue
		}
		if retried != nil {
			retried(job)
		}
		c.Successf("Failed job `%s` retried.", job.ID)
	}

	return ok
}

type queueForgetCommand struct{}

func (*queueForgetCommand) Name() string        { return "queue:forget" }
func (*queueForgetCommand) Description() string { return "Delete a failed queue job" }

func (*queueForgetCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The ID of the failed job", Required: true}}
}

func (q *queueForgetCommand) Run(ctx context.Context, c *console.Console) error {
	failed := queue.From(ctx).Failed()
	if failed == nil {
		return errFailedNotKept
	}
	forgotten, err := failed.Forget(ctx, queue.JobID(c.Args[0]))
	switch {
	case err != nil:
		return err
	case !forgotten:
		return fmt.Errorf("no failed job has the ID `%s`", c.Args[0])
	}
	c.Successf("Failed job `%s` deleted.", c.Args[0])

	return nil
}

type queueFlushCommand struct {
	hours int
}

func (*queueFlushCommand) Name() string        { return "queue:flush" }
func (*queueFlushCommand) Description() string { return "Delete failed queue jobs" }

func (f *queueFlushCommand) Flags(flags *flag.FlagSet) {
	flags.IntVar(&f.hours, "hours", 0, "Only delete the jobs that failed more than this many `hours` ago")
}

func (f *queueFlushCommand) Run(ctx context.Context, c *console.Console) error {
	failed := queue.From(ctx).Failed()
	if failed == nil {
		c.Warn(failedNotKept)
		return nil
	}
	var before time.Time
	if f.hours > 0 {
		before = scope.Now(ctx).Add(-time.Duration(f.hours) * time.Hour)
	}
	deleted, err := failed.Flush(ctx, before)
	switch {
	case err != nil:
		return err
	case deleted == 0:
		c.Info("No failed jobs found.")
	default:
		c.Successf("%d failed %s deleted.", deleted, str.Plural("job", int(deleted)))
	}

	return nil
}

type queueRetryBatchCommand struct{}

func (*queueRetryBatchCommand) Name() string        { return "queue:retry-batch" }
func (*queueRetryBatchCommand) Description() string { return "Retry the failed jobs of batches" }

func (*queueRetryBatchCommand) Arguments() []Argument {
	return []Argument{{Name: "ID", Description: "The IDs of the batches", Required: true, Many: true}}
}

func (q *queueRetryBatchCommand) Run(ctx context.Context, c *console.Console) error {
	if queue.From(ctx).Failed() == nil {
		return errFailedNotKept
	}
	failing := false
	for _, id := range c.Args {
		retried, err := queue.From(ctx).RetryBatch(ctx, queue.BatchID(id))
		switch {
		case err != nil:
			c.Error(strings.TrimPrefix(err.Error(), "queue: "))
			failing = true
		case retried == 0:
			c.Infof("Batch `%s` has no failed jobs.", id)
		default:
			c.Successf("%d failed %s of batch `%s` retried.", retried, str.Plural("job", retried), id)
		}
	}
	if failing {
		return console.Exit(1)
	}

	return nil
}

type queuePruneBatchesCommand struct {
	hours, unfinished, cancelled int
}

func (*queuePruneBatchesCommand) Name() string        { return "queue:prune-batches" }
func (*queuePruneBatchesCommand) Description() string { return "Delete old batches" }

func (p *queuePruneBatchesCommand) Flags(flags *flag.FlagSet) {
	flags.IntVar(&p.hours, "hours", 24, "Delete the batches that finished more than this many `hours` ago")
	flags.IntVar(&p.unfinished, "unfinished", 0, "Also delete unfinished batches created more than this many `hours` ago")
	flags.IntVar(&p.cancelled, "cancelled", 0, "Also delete cancelled batches created more than this many `hours` ago")
}

func (p *queuePruneBatchesCommand) Run(ctx context.Context, c *console.Console) error {
	for _, prune := range []struct {
		hours int
		kind  queue.Prune
		name  string
	}{
		{p.hours, queue.PruneFinished, "finished"},
		{p.unfinished, queue.PruneUnfinished, "unfinished"},
		{p.cancelled, queue.PruneCancelled, "cancelled"},
	} {
		// Only finished batches are pruned unless an option asks for more.
		if prune.hours == 0 && prune.kind != queue.PruneFinished {
			continue
		}
		deleted, err := queue.From(ctx).PruneBatches(ctx, scope.Now(ctx).Add(-time.Duration(prune.hours)*time.Hour), prune.kind)
		switch {
		case err != nil:
			return err
		case deleted == 0:
			c.Infof("No %s batches found.", prune.name)
		default:
			c.Successf("%d %s %s deleted.", deleted, prune.name, str.Plural("batch", int(deleted)))
		}
	}

	return nil
}
