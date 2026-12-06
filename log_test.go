package laravel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/internal/terminal"
	"go.laravel.com/log"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/task"
	"go.laravel.com/web"
)

func TestLocalRequestLogLinesAreShort(t *testing.T) {
	var logged bytes.Buffer
	logger := slog.New(requestLines{slog.NewTextHandler(&logged, nil), &logged, terminal.Plain})
	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.App.Env = config.Local
	app, err := New(Options{
		Config: cfg,
		Logger: logger,
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/users/{user}", show)
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://localhost/api/users/7", nil))
	app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://localhost/api/users/Taylor%20Otwell", nil))
	logger.Warn("the cache is cold", "store", "memory")

	lines := strings.Split(logged.String(), "\n")
	if !regexp.MustCompile(`^GET     200  /api/users/7  \d+\.\dms$`).MatchString(lines[0]) {
		t.Errorf("the request was logged as %q", lines[0])
	}
	if !regexp.MustCompile(`^GET     200  /api/users/Taylor Otwell  \d+\.\dms$`).MatchString(lines[1]) {
		t.Errorf("the request for a path with a space was logged as %q", lines[1])
	}
	if !strings.Contains(lines[2], `level=WARN msg="the cache is cold" store=memory`) {
		t.Errorf("the warning was logged as %q", lines[2])
	}
}

func TestDailyChannelWritesTodaysFileAtItsOwnLevelAndKeepsTheNewestDays(t *testing.T) {
	t.Chdir(t.TempDir())
	base := t.TempDir()
	logs := filepath.Join(base, "storage", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"laravel-2026-01-01.log", "laravel-2026-01-02.log", "laravel-2026-01-03.log", "laravel-notes.log"} {
		if err := os.WriteFile(filepath.Join(logs, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.App.BasePath = base
	cfg.Log.Channels = []config.LogChannel{{Name: "daily", Level: slog.LevelWarn, Format: "json"}}
	cfg.Log.Days = 2
	app, err := New(Options{
		Config: cfg,
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/users/{user}", show)
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://localhost/api/users/7", nil))
	app.kernel.Logger.Warn("the cache is cold", "store", "memory")
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	today := "laravel-" + time.Now().Format(time.DateOnly) + ".log"
	entries, err := os.ReadDir(logs)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{"laravel-2026-01-03.log", today, "laravel-notes.log"}; !slices.Equal(names, want) {
		t.Errorf("storage/logs holds %q, want %q", names, want)
	}

	written, err := os.ReadFile(filepath.Join(logs, today))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(written)), "\n"); len(lines) != 1 || !strings.Contains(lines[0], `"level":"warning","message":"the cache is cold","store":"memory"`) {
		t.Errorf("today's file holds %q, want only the warning, as JSON", written)
	}
}

func TestInvalidLogChannelsAreAllReported(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.App.BasePath = t.TempDir()
	cfg.Log.Channels = []config.LogChannel{{Name: "slack"}, {Name: "stdout", Format: "xml"}, {Name: "stderr"}, {Name: "stderr"}}

	_, err := New(Options{Config: cfg})
	if err == nil {
		t.Fatal("New succeeded, want the invalid channels reported")
	}
	for _, want := range []string{
		`log: "slack" isn't a log channel: stderr, stdout, daily, or laravel-cloud-socket`,
		`log: the stdout channel's format is "xml", which isn't text or json`,
		`log: the stderr channel is listed twice`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("New() = %v\nwant it to contain %q", err, want)
		}
	}
}

func TestPackageLogLevelsFilterByCallerPackage(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	handler := packageLevels{
		Handler: base,
		base:    slog.LevelWarn,
		overrides: map[string]slog.Level{
			"go.laravel.com": slog.LevelDebug,
		},
	}
	logger := slog.New(handler)
	logger.Debug("visible from the framework")

	if !strings.Contains(buf.String(), "visible from the framework") {
		t.Errorf("log output = %q, want debug line from matched package", buf.String())
	}

	buf.Reset()
	strict := slog.New(packageLevels{
		Handler:   base,
		base:      slog.LevelWarn,
		overrides: map[string]slog.Level{"sms": slog.LevelDebug},
	})
	strict.Info("suppressed info")
	strict.Warn("visible warn")
	if strings.Contains(buf.String(), "suppressed info") || !strings.Contains(buf.String(), "visible warn") {
		t.Errorf("log output = %q, want warn only", buf.String())
	}
}

func TestLaravelCloudSocketChannelWritesJSONLinesWithContextGrouped(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	received := make(chan map[string]any, 8)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		lines := bufio.NewScanner(conn)
		for lines.Scan() {
			var line map[string]any
			if json.Unmarshal(lines.Bytes(), &line) == nil {
				received <- line
			}
		}
	}()

	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.Log.Channels = []config.LogChannel{{Name: "laravel-cloud-socket"}}
	cfg.Cloud.Socket = "tcp://" + listener.Addr().String()
	var app *App
	app, err = New(Options{
		Config: cfg,
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/orders/{order}", func(r *web.Request) *web.Response {
				ctx := log.With(r, "tenant", "acme")
				app.kernel.Logger.With("shipment", "ups").InfoContext(ctx, "order shipped", slog.Group("order", "id", 42))
				app.kernel.Logger.WithGroup("billing").WarnContext(ctx, "card retry", "msg", "keep", "level", 2)

				return web.NoContent()
			})
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()

	request := httptest.NewRequest(http.MethodGet, "http://localhost/api/orders/42", nil)
	request.Header.Set("Cloud-Request-ID", "11111111-2222-3333-4444-555555555555")
	app.ServeHTTP(httptest.NewRecorder(), request)

	readLine := func() map[string]any {
		t.Helper()
		select {
		case line := <-received:
			return line
		case <-time.After(5 * time.Second):
			t.Fatal("Laravel Cloud's socket received no line")
			return nil
		}
	}

	first := readLine()
	if id, _ := first["request_id"].(string); id == "" {
		t.Errorf("first line is %v, want request_id", first)
	}
	delete(first, "request_id")
	if at, err := time.Parse(time.RFC3339Nano, first["time"].(string)); err != nil || at.Location() != time.UTC {
		t.Errorf("first line's time is %v, want RFC 3339 in UTC", first["time"])
	}
	delete(first, "time")
	got, _ := json.Marshal(first, json.Deterministic(true))
	want := `{"cloud_request_id":"11111111-2222-3333-4444-555555555555","context":{"tenant":"acme"},` +
		`"level":"info","message":"order shipped","order":{"id":42},"shipment":"ups"}`
	if string(got) != want {
		t.Errorf("the socket received\n%s\nwant\n%s", got, want)
	}

	second := readLine()
	delete(second, "request_id")
	delete(second, "time")
	got, _ = json.Marshal(second, json.Deterministic(true))
	want = `{"billing":{"level":2,"msg":"keep"},"cloud_request_id":"11111111-2222-3333-4444-555555555555",` +
		`"context":{"tenant":"acme"},"level":"warning","message":"card retry"}`
	if string(got) != want {
		t.Errorf("the grouped line was\n%s\nwant\n%s", got, want)
	}
}

type panickingJob struct{}

func (panickingJob) JobOptions() queue.Options { return queue.Options{Tries: 1} }
func (panickingJob) Handle(context.Context) error {
	panic("job exploded")
}

type failingJob struct{}

func (failingJob) JobOptions() queue.Options { return queue.Options{Tries: 1} }
func (failingJob) Handle(context.Context) error {
	return errors.New("job declined")
}

type nestedPanickingJob struct{}

func (nestedPanickingJob) JobOptions() queue.Options { return queue.Options{Tries: 1} }
func (nestedPanickingJob) Handle(ctx context.Context) error {
	return task.Run(ctx, func(context.Context) error {
		panic("nested exploded")
	})
}

// sourceLine returns the number of the first line of this file that contains
// text.
func sourceLine(t *testing.T, text string) int {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	source, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for number, line := range strings.Split(string(source), "\n") {
		if strings.Contains(line, text) {
			return number + 1
		}
	}
	t.Fatalf("log_test.go has no line with %s", text)

	return 0
}

type failingCommand struct{}

func (*failingCommand) Name() string        { return "orders:fail" }
func (*failingCommand) Description() string { return "Fail an order" }
func (*failingCommand) Run(context.Context, *console.Console) error {
	return errors.New("command declined")
}

func TestJSONLogLinesRecordReportedErrorsPanicsAndEdgeValues(t *testing.T) {
	t.Chdir(t.TempDir())
	base := t.TempDir()
	dbURL := "sqlite://" + filepath.Join(base, "database.sqlite")
	cfg := config.Default()
	cfg.App.BasePath = base
	cfg.Database.URL = dbURL
	cfg.Queue.Default = "database"
	cfg.Queue.Failed.Discard = true
	cfg.Log.Channels = []config.LogChannel{{Name: "daily", Level: slog.LevelInfo, Format: "json"}}

	identify := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		return next(r.WithContext(log.With(r, "tenant", "acme")))
	})
	app, err := New(Options{
		Config:   cfg,
		Drivers:  []db.Driver{sqlite.Driver},
		Jobs:     []any{panickingJob{}, failingJob{}, nestedPanickingJob{}},
		Commands: []Command{&failingCommand{}},
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(identify).Post("/orders", func(r *web.Request) *web.Response {
				return web.Fail(errors.New("charge declined"))
			})
			route.Get("/panic", func(r *web.Request) *web.Response {
				panic("handler exploded")
			})
		}},
		Schedule: func(_ context.Context, s *schedule.Schedule) {
			s.Call("nightly-sync", func(context.Context) error {
				panic("task exploded")
			})
			s.Call("hourly-report", func(context.Context) error {
				return errors.New("task declined")
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec(context.Background(), `create table jobs (
		id integer primary key autoincrement,
		queue text not null,
		payload text not null,
		attempts integer not null default 0,
		reserved_at integer,
		available_at integer not null,
		created_at integer not null
	)`); err != nil {
		t.Fatal(err)
	}

	// HTTP error with Cloud-Request-ID and log.With context.
	req := httptest.NewRequest(http.MethodPost, "http://localhost/api/orders", nil)
	req.Header.Set("Cloud-Request-ID", "22222222-3333-4444-5555-666666666666")
	app.ServeHTTP(httptest.NewRecorder(), req)

	// HTTP panic.
	app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://localhost/api/panic", nil))

	// Panicking queued job with carried log.With context.
	if _, err := queue.Dispatch(log.With(app.Context(context.Background()), "tenant", "globex"), panickingJob{}); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Dispatch(app.Context(context.Background()), failingJob{}); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Dispatch(app.Context(context.Background()), nestedPanickingJob{}); err != nil {
		t.Fatal(err)
	}
	if err := app.Call(context.Background(), console.New(nil, io.Discard, io.Discard), "queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}

	// Panicking and failing scheduled tasks.
	_, _ = app.schedule.Run(app.Context(context.Background()), nil)

	_ = app.Call(context.Background(), console.New(nil, io.Discard, io.Discard), "orders:fail")

	// Non-finite floats and typed-nil error must not drop the line or panic.
	var typedNilErr *net.OpError
	app.kernel.Logger.Info("edge values", "nan", math.NaN(), "inf", math.Inf(1), "err", typedNilErr)

	if err := app.Close(); err != nil {
		t.Fatal(err)
	}

	today := filepath.Join(base, "storage", "logs", "laravel-"+time.Now().Format(time.DateOnly)+".log")
	written, err := os.ReadFile(today)
	if err != nil {
		t.Fatal(err)
	}

	byMessage := map[string]map[string]any{}
	for raw := range strings.Lines(string(written)) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			t.Fatalf("invalid JSON line %q: %v", raw, err)
		}
		msg, _ := entry["message"].(string)
		byMessage[msg] = entry
	}

	httpErr := byMessage["charge declined"]
	if httpErr == nil {
		t.Fatalf("missing HTTP error log in:\n%s", written)
	}
	if httpErr["level"] != "error" || httpErr["method"] != "POST" || httpErr["path"] != "/api/orders" ||
		httpErr["cloud_request_id"] != "22222222-3333-4444-5555-666666666666" ||
		!strings.Contains(httpErr["location"].(string), "log_test.go:") || httpErr["type"] != "*errors.errorString" {
		t.Errorf("HTTP error line = %v", httpErr)
	}
	if ctxMap, _ := httpErr["context"].(map[string]any); ctxMap["tenant"] != "acme" {
		t.Errorf("HTTP error context = %v, want tenant=acme", httpErr["context"])
	}

	httpPanic := byMessage["panic: handler exploded"]
	if httpPanic == nil || !strings.Contains(httpPanic["stack"].(string), "goroutine") ||
		strings.Contains(httpPanic["stack"].(string), "runtime/debug.Stack") || httpPanic["type"] != "*web.PanicError" {
		t.Errorf("HTTP panic line = %v, want a stack from where it panicked, and its type", httpPanic)
	}

	jobPanic := byMessage["queue: the job panicked: job exploded"]
	if jobPanic == nil {
		t.Fatalf("missing panicked job log in:\n%s", written)
	}
	if !strings.Contains(jobPanic["stack"].(string), "goroutine") || jobPanic["attempt"] != float64(1) ||
		!strings.HasSuffix(jobPanic["job"].(string), "panickingJob") || jobPanic["job_id"] == "" {
		t.Errorf("panicked job line = %v", jobPanic)
	}
	if ctxMap, _ := jobPanic["context"].(map[string]any); ctxMap["tenant"] != "globex" {
		t.Errorf("panicked job context = %v, want tenant=globex", jobPanic["context"])
	}

	for message, line := range map[string]string{
		"panic: handler exploded":               `panic("handler exploded")`,
		"queue: the job panicked: job exploded": `panic("job exploded")`,
		"panic: task exploded":                  `panic("task exploded")`,
		"panic: nested exploded":                `panic("nested exploded")`,
		"job declined":                          `func (failingJob) Handle(`,
		"task declined":                         `s.Call("hourly-report"`,
		"command declined":                      `func (*failingCommand) Run(`,
	} {
		entry := byMessage[message]
		want := "log_test.go:" + strconv.Itoa(sourceLine(t, line))
		if location, _ := entry["location"].(string); !strings.HasSuffix(location, want) {
			t.Errorf("%q line = %v, want location %s", message, entry, want)
		}
	}
	for _, message := range []string{"job declined", "task declined", "command declined"} {
		if entry := byMessage[message]; entry["type"] != "*errors.errorString" {
			t.Errorf("%q line = %v, want type *errors.errorString", message, entry)
		}
	}

	taskPanic := byMessage["panic: task exploded"]
	if taskPanic == nil || taskPanic["task"] != "nightly-sync" || !strings.Contains(taskPanic["stack"].(string), "goroutine") {
		t.Errorf("panicked task line = %v, want task and stack", taskPanic)
	}

	edge := byMessage["edge values"]
	if edge == nil || !strings.Contains(edge["nan"].(string), "NaN") || !strings.Contains(edge["inf"].(string), "+Inf") || edge["err"] != "<nil>" {
		t.Errorf("edge values line = %v, want NaN, +Inf, and <nil>", edge)
	}
}

func TestLaravelCloudSocketChannelNeverHoldsUpTheCodeThatLogs(t *testing.T) {
	// A socket that accepts the connection but never reads fills up, and each
	// write to it then waits for its deadline.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := listener.Accept(); err == nil {
			accepted <- conn
		}
	}()
	cfg := config.Default()
	cfg.Log.Channels = []config.LogChannel{{Name: "laravel-cloud-socket"}}
	cfg.Cloud.Socket = "tcp://" + listener.Addr().String()
	logger, closer, err := newLogger(cfg)
	if err != nil {
		t.Fatal(err)
	}

	line := strings.Repeat("x", 64<<10)
	started := time.Now()
	for range 256 {
		logger.Info(line)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("logging 256 lines took %s while Laravel Cloud's socket stalled, want under a second", elapsed)
	}

	// Closing the stalled peer lets the background writer drain and exit cleanly.
	select {
	case conn := <-accepted:
		_ = conn.Close()
	case <-time.After(time.Second):
	}
	_ = listener.Close()
	_ = closer.Close()
}

func TestClosingAppFlushesAndClosesLaravelCloudLogSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "cloud-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "cloud.sock")

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	received := make(chan int, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		lines := 0
		for scanner := bufio.NewScanner(conn); scanner.Scan(); {
			lines++
		}
		received <- lines
	}()

	t.Chdir(t.TempDir())
	cfg := config.Default()
	cfg.Log.Channels = []config.LogChannel{{Name: "laravel-cloud-socket"}}
	cfg.Cloud.Socket = "unix://" + socketPath
	app, err := New(Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}

	for i := range 5 {
		app.kernel.Logger.Info("queued line", "n", i)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app.kernel.Logger.Info("after close")

	select {
	case lines := <-received:
		if lines != 5 {
			t.Errorf("Laravel Cloud's socket received %d lines before App.Close closed it, want 5", lines)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Laravel Cloud's log socket stayed open after App.Close")
	}
}

func TestInvalidCloudRequestIDHeaderIsIgnored(t *testing.T) {
	var logs bytes.Buffer
	app, err := New(Options{
		Config: config.Default(),
		Logger: slog.New(web.LogHandler(slog.NewJSONHandler(&logs, nil))),
		Routes: Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/ping", func(r *web.Request) *web.Response {
				r.Report(errors.New("probe"))
				return web.NoContent()
			})
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()

	for _, bad := range []string{"bad id with spaces", "line1\nforged=1", strings.Repeat("a", 129)} {
		logs.Reset()
		req := httptest.NewRequest(http.MethodGet, "http://localhost/api/ping", nil)
		req.Header.Set("Cloud-Request-ID", bad)
		app.ServeHTTP(httptest.NewRecorder(), req)

		var entry map[string]any
		if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
			t.Fatalf("invalid JSON %q: %v", logs.String(), err)
		}
		if got, ok := entry["cloud_request_id"]; ok {
			t.Errorf("invalid Cloud-Request-ID %q was logged as %v, want it ignored", bad, got)
		}
	}
}
