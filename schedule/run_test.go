package schedule

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"go.laravel.com/cache"
	"go.laravel.com/event"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/web"
)

// recorder collects what the tasks did, in order.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) add(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return strings.Join(r.lines, " ")
}

func newSchedule(store cache.Store, events *event.Dispatcher, logs *bytes.Buffer) *Schedule {
	if store == nil {
		store = cache.NewMemoryStore()
	}
	if logs == nil {
		logs = &bytes.Buffer{}
	}

	return New(Config{
		Cache:       cache.New(store, ""),
		Events:      events,
		Logger:      slog.New(web.LogHandler(slog.NewTextHandler(logs, nil))),
		Environment: "production",
	})
}

// toMinute sleeps until the start of the minute at which, in the bubble.
func toMinute(t *testing.T, which string) {
	t.Helper()
	target, err := time.Parse("2006-01-02 15:04", which)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(target); d > 0 {
		time.Sleep(d)
	}
}

func TestDueTasksRunAndOthersDont(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		s := newSchedule(nil, nil, nil)
		s.Call("daily", func(context.Context) error { ran.add("daily"); return nil }).Daily()
		s.Call("hourly", func(context.Context) error { ran.add("hourly"); return nil }).Hourly()
		s.Call("staging", func(context.Context) error { ran.add("staging"); return nil }).Environments("staging")
		s.Call("evening", func(context.Context) error { ran.add("evening"); return nil }).DailyAt("18:00")
		s.Call("window", func(context.Context) error { ran.add("window"); return nil }).Between("23:00", "04:00")
		s.Call("unless", func(context.Context) error { ran.add("unless"); return nil }).UnlessBetween("23:00", "04:00")
		if err := s.Check(); err != nil {
			t.Fatal(err)
		}

		toMinute(t, "2026-10-06 00:00")
		due, err := s.Run(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if due != 4 || !sameSet(ran.String(), "daily hourly window") {
			t.Errorf("ran %q of %d due, want daily, hourly, and window of 4 due", ran.String(), due)
		}
	})
}

// sameSet compares space-separated words regardless of order, since due
// tasks run at the same time.
func sameSet(a, b string) bool {
	count := map[string]int{}
	for _, w := range strings.Fields(a) {
		count[w]++
	}
	for _, w := range strings.Fields(b) {
		count[w]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}

	return true
}

func TestTasksUseUTCThroughDaylightSavingTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		s := newSchedule(nil, nil, nil)
		s.Call("spring", func(context.Context) error { ran.add("spring"); return nil }).DailyAt("02:30").Between("02:00", "03:00")
		s.Call("fall", func(context.Context) error { ran.add("fall"); return nil }).DailyAt("01:30").Between("01:00", "02:00")

		for _, minute := range []string{"2026-03-08 02:30", "2026-03-08 08:30", "2026-11-01 01:30", "2026-11-01 06:30", "2026-11-01 07:30"} {
			toMinute(t, minute)
			if _, err := s.Run(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
		}
		if ran.String() != "spring fall" {
			t.Errorf("ran %q, want spring and fall once each", ran.String())
		}
	})
}

func TestSubMinuteTasksRepeatWithinTheMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		s := newSchedule(nil, nil, nil)
		s.Call("sync", func(context.Context) error {
			ran.add(time.Now().Format(":05"))
			return nil
		}).EveryFifteenSeconds()
		s.Call("slow", func(context.Context) error {
			ran.add("slow" + time.Now().Format(":05"))
			time.Sleep(25 * time.Second)
			return nil
		}).EveryTenSeconds()

		toMinute(t, "2026-10-06 12:00")
		time.Sleep(23 * time.Second)
		started := time.Now()
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}

		// Repeats count from :23. slow's :33 and :43 repeats come due
		// while it runs, so they're skipped, and :53 runs.
		want := ":23 slow:23 :38 slow:53 :53"
		if !sameSet(ran.String(), want) {
			t.Errorf("ran %q, want %q", ran.String(), want)
		}
		// The minute ends at :60, and slow's :53 run lasts until 1:18.
		if took := time.Since(started); took != 55*time.Second {
			t.Errorf("Run took %s, want 55s, until the last run finished", took)
		}
	})
}

func TestRunStopsStartingRepeatsWhenItsContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		s := newSchedule(nil, nil, nil)
		s.Call("sync", func(context.Context) error { ran.add(time.Now().Format(":05")); return nil }).EveryTenSeconds()

		toMinute(t, "2026-10-06 12:00")
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		if _, err := s.Run(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if ran.String() != ":00 :10 :20" {
			t.Errorf("ran %q, want :00 :10 :20", ran.String())
		}
	})
}

func TestInterruptStopsTheRepeatsOfRunsInProgressAndNotOfLaterRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		store := cache.NewMemoryStore()
		s := newSchedule(store, nil, nil)
		s.Call("first", func(context.Context) error {
			time.Sleep(2 * time.Second)
			ran.add("first" + time.Now().Format(":05"))
			return nil
		}).Blocking()
		s.Call("tick", func(context.Context) error { ran.add("tick" + time.Now().Format(":05")); return nil }).EverySecond()
		s.Call("slow", func(context.Context) error {
			time.Sleep(3 * time.Second)
			ran.add("slow" + time.Now().Format(":05"))
			return nil
		})
		// Another process with the same cache sends the signal.
		deploy := newSchedule(store, nil, nil)

		toMinute(t, "2026-10-06 12:00")
		time.Sleep(10 * time.Second)
		go func() {
			time.Sleep(1500 * time.Millisecond)
			if err := deploy.Interrupt(t.Context()); err != nil {
				t.Error(err)
			}
		}()
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		// The tasks after first still start, but tick doesn't repeat.
		if want := "first:12 tick:12 slow:15"; ran.String() != want {
			t.Errorf("ran %q, want %q", ran.String(), want)
		}

		ran = recorder{}
		time.Sleep(41 * time.Second)
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if want := "first:58 tick:58 tick:59 slow:01"; ran.String() != want {
			t.Errorf("ran %q after the signal, want %q", ran.String(), want)
		}
	})
}

func TestBlockingTasksHoldBackTheTasksAfterThem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		step := func(name string, d time.Duration) func(context.Context) error {
			return func(context.Context) error {
				time.Sleep(d)
				ran.add(name)
				return nil
			}
		}
		s := newSchedule(nil, nil, nil)
		s.Call("report", step("report", 3*time.Second))
		s.Call("reconcile", step("reconcile", 2*time.Second)).Blocking()
		s.Call("statements", step("statements", 0))

		toMinute(t, "2026-10-06 12:00")
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		// reconcile doesn't wait for report, but statements waits for
		// reconcile.
		if ran.String() != "reconcile statements report" {
			t.Errorf("finished in the order %q, want reconcile statements report", ran.String())
		}
	})
}

func TestWithoutOverlappingSkipsWhileAnEarlierRunHoldsTheLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := cache.NewMemoryStore()
		var ran recorder
		var skipped recorder
		events := event.New([]event.Listener{event.Listen(func(_ context.Context, e TaskSkipped) error {
			skipped.add(e.Task.Name)
			return nil
		})})
		s := newSchedule(store, events, nil)
		s.Call("import", func(context.Context) error {
			ran.add(time.Now().UTC().Format("15:04"))
			time.Sleep(90 * time.Second)
			return nil
		}).WithoutOverlapping()

		toMinute(t, "2026-10-06 12:00")
		first := make(chan struct{})
		go func() {
			s.Run(t.Context(), nil)
			close(first)
		}()
		toMinute(t, "2026-10-06 12:01")
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		<-first
		toMinute(t, "2026-10-06 12:02")
		if _, err := s.Run(t.Context(), nil); err != nil {
			t.Fatal(err)
		}

		if ran.String() != "12:00 12:02" || skipped.String() != "import" {
			t.Errorf("ran at %q and skipped %q, want 12:00 and 12:02, skipping import at 12:01", ran.String(), skipped.String())
		}
	})
}

func TestOnOneRunnerRunsOnTheFirstServerOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := cache.NewMemoryStore()
		var ran recorder
		server := func(name string) *Schedule {
			s := newSchedule(store, nil, nil)
			s.Call("report", func(context.Context) error { ran.add(name + time.Now().Format(":05")); return nil }).
				EveryTwentySeconds().OnOneRunner()

			return s
		}
		a, b := server("a"), server("b")

		toMinute(t, "2026-10-06 12:00")
		var both sync.WaitGroup
		both.Go(func() { a.Run(t.Context(), nil) })
		both.Go(func() {
			time.Sleep(time.Second)
			b.Run(t.Context(), nil)
		})
		both.Wait()

		// a won the minute, so its repeats run, and b's don't.
		if ran.String() != "a:00 a:20 a:40" {
			t.Errorf("ran %q, want a's three runs only", ran.String())
		}
	})
}

func TestUseCacheSharesTheLocksOfServersWithCachesOfTheirOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := cache.New(cache.NewMemoryStore(), "")
		var ran recorder
		server := func(name string) *Schedule {
			s := newSchedule(nil, nil, nil)
			s.Call("report", func(context.Context) error { ran.add(name); return nil }).OnOneRunner()
			s.UseCache(shared)

			return s
		}
		a, b := server("a"), server("b")

		toMinute(t, "2026-10-06 12:00")
		a.Run(t.Context(), nil)
		b.Run(t.Context(), nil)

		if ran.String() != "a" {
			t.Errorf("ran %q, want only the first server's run", ran.String())
		}
	})
}

func TestChecksAndHooksRunAroundTheTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran recorder
		var logs bytes.Buffer
		events := event.New([]event.Listener{
			event.Listen(func(_ context.Context, e TaskStarting) error { ran.add("starting:" + e.Task.Name); return nil }),
			event.Listen(func(_ context.Context, e TaskFinished) error { ran.add("finished:" + e.Result.Task.Name); return nil }),
			event.Listen(func(_ context.Context, e TaskFailed) error { ran.add("failed:" + e.Result.Task.Name); return nil }),
			event.Listen(func(_ context.Context, e TaskSkipped) error { ran.add("skipped:" + e.Task.Name); return nil }),
		})
		s := newSchedule(nil, events, &logs)
		s.Call("send", func(context.Context) error {
			ran.add("send")
			time.Sleep(2 * time.Second)
			return errors.New("the mail server refused")
		}).
			When(func(context.Context) (bool, error) { return true, nil }).
			Before(func(context.Context) error { ran.add("before"); return nil }).
			OnSuccess(func(context.Context, Result) error { ran.add("success"); return nil }).
			OnFailure(func(_ context.Context, r Result) error {
				ran.add("failure:" + r.Duration.String() + ":" + r.Err.Error())
				return nil
			}).
			After(func(context.Context, Result) error { panic("the hook broke") }).
			Blocking()
		s.Call("christmas", func(context.Context) error { ran.add("christmas"); return nil }).
			Skip(func(context.Context) (bool, error) { return true, nil })

		toMinute(t, "2026-10-06 12:00")
		_, err := s.Run(t.Context(), nil)
		if err == nil {
			t.Error("Run succeeded with a failed task")
		}

		want := "starting:send before send failure:2s:the mail server refused finished:send failed:send skipped:christmas"
		if ran.String() != want {
			t.Errorf("ran:\n%s\nwant:\n%s", ran.String(), want)
		}
		for _, line := range []string{"the mail server refused", "panic: the hook broke", "task=send"} {
			if !strings.Contains(logs.String(), line) {
				t.Errorf("the log doesn't say %q:\n%s", line, logs.String())
			}
		}
	})
}

func TestTasksThatCantRun(t *testing.T) {
	s := newSchedule(nil, nil, nil)
	s.config.Commands = []string{"emails:send", "schedule:run"}
	run := func(context.Context) error { return nil }
	s.Call("", run)
	s.Call("a", run).At("25:00")
	s.Call("b", run).Cron("* * *")
	s.Call("d", run).SendOutputTo("storage/logs/d.log")
	s.Command("posts:prune")
	s.Command("schedule:run")
	s.Command("emails:send 'unclosed")
	s.Call("e", run).Between("08:00", "nine")
	s.Call("f", run).OnQueue("emails")
	s.Command("emails:send Taylor --force").Weekdays().At("08:00")

	err := s.Check()
	for _, want := range []string{
		"the task : a function needs a name",
		`the task a: the time "25:00" isn't a time of day`,
		`the task b: the cron expression "* * *" needs five fields`,
		"the task d: only commands, programs, and shell commands have output",
		"the task posts:prune: the application has no command named posts:prune",
		"the task schedule:run: the scheduler's commands can't be scheduled",
		"has an unmatched quote or escape",
		`the task e: the time "nine"`,
		"the task f: OnQueue and OnConnection only apply to jobs scheduled with Schedule.Job",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Check returned %v, want an error that says %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "Taylor") {
		t.Errorf("Check rejected a valid command:\n%v", err)
	}
}

func TestCommandLinesSplitAsAShellSplitsThem(t *testing.T) {
	tests := []struct {
		line string
		args []string
		want []string
	}{
		{
			line: `slack:post '#deploys' "It's out" --by=Taylor\ Otwell # a comment`,
			args: []string{"$HOME", "a b"},
			want: []string{"#deploys", "It's out", "--by=Taylor Otwell", "$HOME", "a b"},
		},
		{
			line: `slack:post "C:\data\in.csv" "say \"hi\"" "cost \$5" "a\\b" "\d+" C:\\data`,
			want: []string{`C:\data\in.csv`, `say "hi"`, `cost $5`, `a\b`, `\d+`, `C:\data`},
		},
	}
	for _, test := range tests {
		task := newSchedule(nil, nil, nil).Command(test.line, test.args...)
		if task.command != "slack:post" || strings.Join(task.args, "|") != strings.Join(test.want, "|") {
			t.Errorf("%s split into %q %q, want slack:post %q", test.line, task.command, task.args, test.want)
		}
	}
}

type lockSpyStore struct {
	*cache.MemoryStore
	acquires int
}

func (s *lockSpyStore) AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	s.acquires++

	return s.MemoryStore.AcquireLock(ctx, name, owner, ttl)
}

func TestListChecksOverlapLocksWithoutAcquiringThem(t *testing.T) {
	spy := &lockSpyStore{MemoryStore: cache.NewMemoryStore()}
	s := newSchedule(spy, nil, nil)
	task := s.Call("import", func(context.Context) error { return nil }).WithoutOverlapping()

	listed, err := s.List(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if listed[0].Locked {
		t.Error("List reported an unlocked task as locked")
	}
	if spy.acquires != 0 {
		t.Errorf("List acquired locks %d times, want 0", spy.acquires)
	}

	lock := s.Cache().Lock(task.overlapKey(), time.Minute)
	if ok, err := lock.Acquire(t.Context()); err != nil || !ok {
		t.Fatalf("Acquire = %t, %v", ok, err)
	}
	spy.acquires = 0

	listed, err = s.List(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !listed[0].Locked {
		t.Error("List reported a locked task as unlocked")
	}
	if spy.acquires != 0 {
		t.Errorf("List acquired locks %d times while locked, want 0", spy.acquires)
	}
}

func TestClearLocksReleasesDistinctLocksThatShareAName(t *testing.T) {
	type digest struct{ Plan string }

	s := newSchedule(nil, nil, nil)
	daily := s.Job(digest{Plan: "pro"}).Daily().WithoutOverlapping()
	hourly := s.Job(digest{Plan: "free"}).Hourly().WithoutOverlapping()

	for _, task := range []*Task{daily, hourly} {
		if ok, err := s.Cache().Lock(task.overlapKey(), time.Minute).Acquire(t.Context()); err != nil || !ok {
			t.Fatalf("Acquire(%s) = %t, %v", task.expression(), ok, err)
		}
	}

	cleared, err := s.ClearLocks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 2 {
		t.Errorf("ClearLocks cleared %q, want 2 locks", cleared)
	}
	for _, task := range []*Task{daily, hourly} {
		locked, err := s.locked(t.Context(), task)
		if err != nil {
			t.Fatal(err)
		}
		if locked {
			t.Errorf("task %s (%s) is still locked after ClearLocks", task.name, task.expression())
		}
	}
}

func TestTasksStartTracesOfTheirOwnWithoutARunSpan(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	output := filepath.Join(t.TempDir(), "traceparent")
	s := newSchedule(nil, nil, nil)
	s.Call("prune", func(context.Context) error { return nil }).EveryMinute()
	s.Shell(`printf %s "$TRACEPARENT"`).EveryMinute().SendOutputTo(output)

	// schedule:work is long-running, so its runs have the tracer but no span.
	if _, err := s.Run(telemetry.WithTracer(t.Context(), provider.Tracer("test")), nil); err != nil {
		t.Fatal(err)
	}

	spans := exporter.GetSpans()
	var prune, shell *tracetest.SpanStub
	for i := range spans {
		switch spans[i].Name {
		case "prune":
			prune = &spans[i]
		case `printf %s "$TRACEPARENT"`:
			shell = &spans[i]
		}
	}
	if prune == nil || shell == nil {
		t.Fatalf("got spans %v, want one for each task", spans)
	}
	if prune.Parent.IsValid() {
		t.Errorf("prune's parent is %s, want it to start a trace", prune.Parent.SpanID())
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if want := "00-" + shell.SpanContext.TraceID().String() + "-" + shell.SpanContext.SpanID().String() + "-01"; string(got) != want {
		t.Errorf("the shell task saw TRACEPARENT %q, want its span's %q", got, want)
	}
}
