package laravel

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/queue"
	"go.laravel.com/schedule"
)

type reportsPackage struct{}

func (reportsPackage) Register(app *Registrar) error {
	app.Commands(&testCommand{name: "reports:generate", run: func(ctx context.Context, c *console.Console) error {
		c.Line("generated " + strings.Join(c.Args, ","))
		return nil
	}})
	app.Schedule(func(_ context.Context, s *schedule.Schedule) {
		s.Command("reports:generate").DailyAt("06:00")
	})

	return nil
}

type digestJob struct{ Week int }

func (j digestJob) Handle(ctx context.Context) error {
	return os.WriteFile(filepath.Join(config.From(ctx).App.BasePath, "digest"), []byte(strconv.Itoa(j.Week)), 0o644)
}

// callCommand runs a command as runCommand does, but without listening for
// signals, which a synctest bubble can't.
func callCommand(t *testing.T, app *App, args ...string) (stdout, stderr string, err error) {
	t.Helper()

	var out, errs bytes.Buffer
	err = app.Call(t.Context(), console.New(nil, &out, &errs), args...)

	return out.String(), errs.String(), err
}

type sendEmails struct{}

func (sendEmails) Name() string        { return "emails:send" }
func (sendEmails) Description() string { return "Send the emails" }
func (sendEmails) Arguments() []Argument {
	return []Argument{{Name: "USER", Many: true}}
}

func (sendEmails) Run(_ context.Context, c *console.Console) error {
	c.Line("sent to " + strings.Join(c.Args, " and "))
	return nil
}

func scheduledApp(t *testing.T, define func(ctx context.Context, s *schedule.Schedule)) *App {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.BasePath = dir
	cfg.Queue.Default = "sync"
	app, err := New(Options{
		Config:   cfg,
		Packages: []Package{reportsPackage{}},
		Jobs:     []any{digestJob{}},
		Commands: []Command{sendEmails{}},
		Schedule: define,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })

	return app
}

func TestScheduleRunRunsTheDueTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			s.Command("emails:send Taylor", "Abigail Otwell").DailyAt("06:00").SendOutputTo("emails.log")
			s.Job(digestJob{Week: 41}).DailyAt("06:00")
			s.Call("never", func(context.Context) error { t.Error("a task that isn't due ran"); return nil }).HourlyAt(30)
		})

		time.Sleep(time.Until(time.Date(2026, 10, 6, 6, 0, 0, 0, time.UTC)))
		stdout, stderr, err := callCommand(t, app, "schedule:run")
		if err != nil {
			t.Fatalf("schedule:run returned %v:\n%s%s", err, stdout, stderr)
		}

		for _, line := range []string{"reports:generate", "emails:send Taylor 'Abigail Otwell'", "laravel.digestJob"} {
			if !strings.Contains(stderr, line) {
				t.Errorf("schedule:run didn't report %q:\n%s", line, stderr)
			}
		}
		if week, _ := os.ReadFile(filepath.Join(app.Config().App.BasePath, "digest")); string(week) != "41" {
			t.Errorf("the scheduled job wrote %q, want 41", week)
		}
		if written, _ := os.ReadFile(filepath.Join(app.Config().App.BasePath, "emails.log")); string(written) != "sent to Taylor and Abigail Otwell\n" {
			t.Errorf("the command's output file holds %q", written)
		}
	})
}

func TestEachScheduledTaskIsAUnitOfWorkOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		count := Once(func(context.Context) (int64, error) { return calls.Add(1), nil })
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			for _, name := range []string{"first", "second"} {
				s.Call(name, func(ctx context.Context) error {
					_, _ = count(ctx)
					_, err := count(ctx)
					return err
				}).DailyAt("06:00").Blocking()
			}
		})

		time.Sleep(time.Until(time.Date(2026, 10, 6, 6, 0, 0, 0, time.UTC)))
		if stdout, stderr, err := callCommand(t, app, "schedule:run"); err != nil {
			t.Fatalf("schedule:run returned %v:\n%s%s", err, stdout, stderr)
		}
		if calls.Load() != 2 {
			t.Errorf("Once ran %d times for two tasks, want once for each task", calls.Load())
		}
	})
}

func TestScheduleRunFailsWhenATaskFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			s.Shell("exit 3")
		})

		_, stderr, err := callCommand(t, app, "schedule:run")
		if err == nil || !strings.Contains(stderr, "exit 3 failed") || !strings.Contains(stderr, "the process exited with status 3") {
			t.Errorf("schedule:run returned %v and printed:\n%s", err, stderr)
		}
	})
}

func TestScheduleListShowsEachTasksNextRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			s.Call("prune-users", func(context.Context) error { return nil }).EveryTenSeconds().OnOneRunner().Environments("production")
			s.Exec("node", "scripts/report.js").WeeklyOn(time.Monday, "08:00")
		})
		time.Sleep(time.Until(time.Date(2026, 10, 6, 5, 59, 30, 0, time.UTC))) // a Tuesday

		stdout, _, err := callCommand(t, app, "schedule:list")
		if err != nil {
			t.Fatal(err)
		}
		want := "" +
			"Task                    Schedule   Repeat  Next run (UTC)\n" +
			"reports:generate        0 6 * * *          2026-10-06 06:00:00\n" +
			"prune-users             * * * * *  10s     2026-10-06 05:59:40\n" +
			"node scripts/report.js  0 8 * * 1          2026-10-12 08:00:00\n"
		if stdout != want {
			t.Errorf("schedule:list printed:\n%s\nwant:\n%s", stdout, want)
		}

		stdout, _, err = callCommand(t, app, "schedule:list", "--json")
		if err != nil {
			t.Fatal(err)
		}
		want = `[{"expression":"0 6 * * *","command":"app reports:generate","description":null,"next_due_date":"2026-10-06 06:00:00 +00:00","next_due_date_human":"30 seconds from now","timezone":"UTC","has_mutex":false,"repeat_seconds":null,"environments":[],"on_one_server":false},` +
			`{"expression":"* * * * *","command":"prune-users","description":"prune-users","next_due_date":"2026-10-06 05:59:40 +00:00","next_due_date_human":"10 seconds from now","timezone":"UTC","has_mutex":false,"repeat_seconds":10,"environments":["production"],"on_one_server":true},` +
			`{"expression":"0 8 * * 1","command":"node 'scripts/report.js'","description":null,"next_due_date":"2026-10-12 08:00:00 +00:00","next_due_date_human":"6 days from now","timezone":"UTC","has_mutex":false,"repeat_seconds":null,"environments":[],"on_one_server":false}]` + "\n"
		if stdout != want {
			t.Errorf("schedule:list --json printed:\n%s\nwant:\n%s", stdout, want)
		}
	})
}

func TestScheduleListHandlesCalendarAndRepeatBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			s.Shell("report").Cron("0 6 5 * *")
			s.Shell("heartbeat").EveryTenSeconds().Cron("0 7 * * *")
		})
		time.Sleep(time.Until(time.Date(2026, 1, 5, 7, 0, 59, 900_000_000, time.UTC)))

		stdout, _, err := callCommand(t, app, "schedule:list", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var rows []struct {
			Next  string `json:"next_due_date"`
			Human string `json:"next_due_date_human"`
		}
		if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 || rows[1].Next != "2026-02-05 06:00:00 +00:00" || rows[1].Human != "4 weeks from now" ||
			rows[2].Next != "2026-01-06 07:00:00 +00:00" || rows[2].Human != "23 hours from now" {
			t.Errorf("schedule:list --json printed %s", stdout)
		}
	})
}

func TestScheduleClearCacheReleasesOverlapLocks(t *testing.T) {
	app := scheduledApp(t, nil)
	running := make(chan struct{})
	release := make(chan struct{})
	app.schedule = schedule.New(schedule.Config{Cache: app.cache})
	app.schedule.Call("import", func(context.Context) error {
		close(running)
		<-release
		return nil
	}).WithoutOverlapping()
	done := make(chan struct{})
	go func() {
		app.schedule.Run(context.Background(), nil)
		close(done)
	}()
	<-running

	stdout, _, _ := callCommand(t, app, "schedule:list")
	_, cleared, err := callCommand(t, app, "schedule:clear-cache")
	close(release)
	<-done

	if !strings.Contains(stdout, "import [locked]") {
		t.Errorf("schedule:list didn't show the held lock:\n%s", stdout)
	}
	if err != nil || !strings.Contains(cleared, "Overlap lock cleared for `import`.") {
		t.Errorf("schedule:clear-cache returned %v and printed:\n%s", err, cleared)
	}
	if _, again, _ := callCommand(t, app, "schedule:clear-cache"); !strings.Contains(again, "No overlap locks found.") {
		t.Errorf("a second schedule:clear-cache printed:\n%s", again)
	}
}

func TestATaskThatCantRunStopsTheApplication(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := config.Default()
	_, err := New(Options{Config: cfg, Schedule: func(_ context.Context, s *schedule.Schedule) {
		s.Command("posts:prune").Daily()
	}})
	if err == nil || !strings.Contains(err.Error(), "the application has no command named posts:prune") {
		t.Errorf("New returned %v, want the task's problem", err)
	}
}

func TestACommandIsScheduledByItsAlias(t *testing.T) {
	cfg := config.Default()
	cfg.App.Env = config.Testing
	cfg.App.BasePath = t.TempDir()
	publish := &aliasedCommand{testCommand{name: "posts:publish", run: func(_ context.Context, c *console.Console) error {
		c.Line("published")
		return nil
	}}, []string{"publish"}}
	app, err := New(Options{Config: cfg, Commands: []Command{publish}, Schedule: func(_ context.Context, s *schedule.Schedule) {
		s.Command("publish").SendOutputTo("publish.log")
	}})
	if err != nil {
		t.Fatalf("New returned %v, want the alias scheduled as the command runs by it", err)
	}
	t.Cleanup(func() { app.Close() })

	if stdout, stderr, err := callCommand(t, app, "schedule:run"); err != nil {
		t.Fatalf("schedule:run returned %v:\n%s%s", err, stdout, stderr)
	}
	if written, _ := os.ReadFile(filepath.Join(cfg.App.BasePath, "publish.log")); string(written) != "published\n" {
		t.Errorf("the command's output file holds %q", written)
	}
}

func TestScheduleWorkSerializesOutputAcrossOverlappingMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		bothStarted := make(chan struct{})
		app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
			s.Call("overlap", func(context.Context) error {
				if runs.Add(1) == 1 {
					<-bothStarted
					return nil
				}
				close(bothStarted)
				return nil
			})
		})

		ctx, cancel := context.WithCancel(t.Context())
		var out, errs bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- app.Call(ctx, console.New(nil, &out, &errs), "schedule:work")
		}()

		<-bothStarted
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(errs.String(), "overlap"); got != 2 {
			t.Errorf("expected 2 overlap task lines, got %d:\n%s", got, errs.String())
		}
	})
}

func TestScheduleListFormatsEachTaskKindWithoutHeuristics(t *testing.T) {
	app := scheduledApp(t, func(_ context.Context, s *schedule.Schedule) {
		s.Command("migrate").Daily()
		s.Shell("foo:bar").Daily()
		s.Exec("printf", "%s", "O'Neil").Daily()
	})

	stdout, _, err := callCommand(t, app, "schedule:list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatal(err)
	}

	// rows[0] is reports:generate from reportsPackage.
	want := []string{
		"app reports:generate",
		"app migrate",
		"foo:bar",
		`printf '%s' 'O'\''Neil'`,
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d:\n%s", len(rows), len(want), stdout)
	}
	for i, w := range want {
		if got := rows[i]["command"]; got != w {
			t.Errorf("row %d command = %q, want %q", i, got, w)
		}
	}
}

type scheduledJobRecorder struct {
	pushed []queue.Pushed
}

func (*scheduledJobRecorder) Records(any) bool          { return true }
func (r *scheduledJobRecorder) Record(job queue.Pushed) { r.pushed = append(r.pushed, job) }
func (*scheduledJobRecorder) RecordBatch(queue.Batched) {}

func TestScheduledJobOnQueueAndOnConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		cfg := config.Default()
		cfg.App.Env = config.Local
		cfg.App.BasePath = dir
		cfg.Queue.Default = "sync"
		cfg.Queue.Connections["secondary"] = config.QueueConnection{Driver: "sync", Queue: "default"}

		app, err := New(Options{
			Config: cfg,
			Jobs:   []any{digestJob{}},
			Schedule: func(_ context.Context, s *schedule.Schedule) {
				s.Job(digestJob{Week: 9}).OnConnection("secondary").OnQueue("emails").DailyAt("06:00")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { app.Close() })

		recorded := &scheduledJobRecorder{}
		app.queue.Fake(recorded)

		time.Sleep(time.Until(time.Date(2026, 10, 6, 6, 0, 0, 0, time.UTC)))
		if _, _, err := callCommand(t, app, "schedule:run"); err != nil {
			t.Fatal(err)
		}
		if len(recorded.pushed) != 1 || recorded.pushed[0].Connection != "secondary" || recorded.pushed[0].Queue != "emails" {
			t.Errorf("scheduled job dispatched to %+v, want secondary/emails", recorded.pushed)
		}
	})
}
