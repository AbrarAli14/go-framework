package laravel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"go.laravel.com/internal/telemetry"
	"go.laravel.com/internal/values"
)

// HostKind identifies which kind of long-running process is hosting the
// application.
type HostKind uint8

const (
	// HostServer is the HTTP server (serve or [App.Serve]).
	HostServer HostKind = iota + 1
	// HostWorker is a queue worker (queue:work).
	HostWorker
	// HostCommand is a long-running console command that enables ticks by
	// implementing WithTicks() bool.
	HostCommand
)

// Host describes the long-running process hosting the application, passed to
// [Tick.When] and returned by [CurrentHost].
type Host struct {
	// Kind identifies whether the process is a server, queue worker, or
	// long-running console command.
	Kind HostKind
	// Connection is the queue connection name when Kind is [HostWorker].
	Connection string
	// Queues lists the queue names worked when Kind is [HostWorker].
	Queues []string
	// Command is the command name when Kind is [HostCommand].
	Command string
}

// IsServer reports whether h is the HTTP server.
func (h Host) IsServer() bool { return h.Kind == HostServer }

// IsWorker reports whether h is a queue worker.
func (h Host) IsWorker() bool { return h.Kind == HostWorker }

// IsCommand reports whether h is a long-running console command.
func (h Host) IsCommand() bool { return h.Kind == HostCommand }

func (h Host) clone() Host {
	h.Queues = slices.Clone(h.Queues)

	return h
}

type hostKey struct{}

func withHost(ctx context.Context, host Host) context.Context {
	return context.WithValue(ctx, hostKey{}, host.clone())
}

// CurrentHost returns the long-running [Host] hosting the current process
// (HTTP server, queue worker, or long-running console command with ticks),
// and whether ctx is running inside one. One-off commands and tests return
// the zero Host and false.
func CurrentHost(ctx context.Context) (Host, bool) {
	host, ok := ctx.Value(hostKey{}).(Host)
	if !ok || host.Kind == 0 {
		return Host{}, false
	}

	return host.clone(), true
}

// Tick runs a function at a fixed interval inside each server process, queue
// worker, and long-running console command that enables ticks, such as flushing
// buffered metrics or view counts. Register ticks in [Options.Ticks]:
//
//	Ticks: []laravel.Tick{
//		{Name: "flush-view-counts", Every: 10 * time.Second, Run: counts.Flush, RunOnShutdown: true},
//	},
//
// The serve command, [App.Serve], queue:work, and long-running commands with a
// WithTicks() bool method returning true run ticks. Other commands and tests
// do not; call laraveltest's Client.Tick to exercise a tick in tests. Because
// every matching process runs every tick, use the scheduler for work that must
// run once across your fleet or at a specific time of day.
type Tick struct {
	// Name identifies the tick in logs. Every tick must have a unique name;
	// packages should prefix names with their package name.
	Name string
	// Every sets the delay between consecutive runs, measured from when the
	// previous run finishes so runs never overlap.
	Every time.Duration
	// Jitter adds or subtracts a random duration up to this amount from
	// [Tick.Every] so servers started together do not tick in lockstep. Jitter
	// must be shorter than Every.
	Jitter time.Duration
	// Immediately runs the first tick as soon as the process starts rather than
	// waiting one interval. The process begins handling work without waiting
	// for the first run to finish.
	Immediately bool
	// RunOnShutdown runs the tick one final time during graceful shutdown,
	// after in-flight work and background tasks finish, so buffered state is
	// not lost.
	RunOnShutdown bool
	// When filters which [Host] processes run this tick. Laravel evaluates When
	// before each scheduled run and before a shutdown run. When nil, the tick
	// runs in every host.
	When func(host Host) bool
	// Run executes the tick's work. Laravel reports returned errors and panics
	// the same way it reports handler failures, then schedules the next run as
	// usual. Its context is canceled if the process's shutdown timeout expires.
	Run func(ctx context.Context) error
}

// Ticks returns a copy of the application's registered ticks, with package
// ticks followed by [Options.Ticks].
func (a *App) Ticks() []Tick {
	return slices.Clone(a.ticks)
}

// checkTicks reports the ticks that can't run.
func checkTicks(ticks []Tick) error {
	var errs []error
	names := map[string]bool{}
	for _, tick := range ticks {
		problem := ""
		switch {
		case tick.Name == "":
			problem = "has no name: give it one, such as flush-view-counts"
		case names[tick.Name]:
			problem = "has the name of another tick: give each a name of its own"
		case tick.Run == nil:
			problem = "has no Run function"
		case tick.Every <= 0:
			problem = "needs an interval longer than zero in Every"
		case tick.Jitter < 0 || tick.Jitter >= tick.Every:
			problem = fmt.Sprintf("has a jitter of %s, which must be shorter than its interval of %s", tick.Jitter, tick.Every)
		}
		names[tick.Name] = true
		if problem != "" {
			errs = append(errs, fmt.Errorf("laravel: the tick %q %s", tick.Name, problem))
		}
	}

	return errors.Join(errs...)
}

// wait returns how long to wait before the next tick.
func (t Tick) wait() time.Duration {
	if t.Jitter <= 0 {
		return t.Every
	}

	return t.Every - t.Jitter + rand.N(2*t.Jitter+1)
}

func (t Tick) runsOn(host Host) bool {
	return t.When == nil || t.When(host.clone())
}

// startTicks runs each tick at its interval until stop is closed. The
// channel it returns is closed once every tick has stopped, which waits
// for the ticks in progress.
func (a *App) startTicks(stop <-chan struct{}, host Host) <-chan struct{} {
	var ticking sync.WaitGroup
	for _, tick := range a.ticks {
		ticking.Go(func() {
			wait := tick.wait()
			if tick.Immediately {
				wait = 0
			}
			for {
				timer := time.NewTimer(wait)
				select {
				case <-stop:
					timer.Stop()
					return
				case <-timer.C:
				}
				if tick.runsOn(host) {
					<-a.startTick(tick, host)
				}
				wait = tick.wait()
			}
		})
	}

	done := make(chan struct{})
	go func() {
		ticking.Wait()
		close(done)
	}()

	return done
}

// startTick runs the tick once as background work, so shutdown waits for
// it and its deadline cuts it off. The channel is closed when it's done.
func (a *App) startTick(tick Tick, host Host) <-chan struct{} {
	finished := make(chan struct{})
	ctx := withHost(values.WithEntry(a.Context(context.Background()), slog.String("tick", tick.Name)), host)
	a.background.start(ctx, func(ctx context.Context) {
		defer close(finished)
		runSpan(ctx, telemetry.Tracer(ctx), tick.Name, tick.Run, Report, endedByShutdown)
	})

	return finished
}

// finishTicks waits for running ticks and background work up to the shutdown
// timeout, runs shutdown ticks once that work completes, and warns if any work
// is cut off at the deadline.
func (a *App) finishTicks(ctx context.Context, ticking <-chan struct{}, host Host, warn func(format string, args ...any)) {
	a.finishBackground(ctx, warn, func(deadline context.Context) bool {
		return a.awaitTicks(deadline, ticking, host)
	})
}

// awaitTicks waits until deadline for the running ticks and background work,
// then starts the ticks that run once more when the host stops, and reports
// whether it cut off work still in progress at the deadline.
func (a *App) awaitTicks(deadline context.Context, ticking <-chan struct{}, host Host) bool {
	select {
	case <-ticking:
	case <-deadline.Done():
	}
	if a.background.wait(deadline) == nil {
		for _, tick := range a.ticks {
			if tick.RunOnShutdown && tick.runsOn(host) {
				a.startTick(tick, host)
			}
		}
	}

	return a.background.finish(deadline)
}
