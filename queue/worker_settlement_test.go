package queue_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/queue"
)

type settlementGate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

var settlementGates struct {
	mu sync.Mutex
	m  map[string]*settlementGate
}

func newSettlementGate(key string) *settlementGate {
	settlementGates.mu.Lock()
	defer settlementGates.mu.Unlock()
	if settlementGates.m == nil {
		settlementGates.m = map[string]*settlementGate{}
	}
	g := &settlementGate{started: make(chan struct{}), release: make(chan struct{})}
	settlementGates.m[key] = g
	return g
}

func settlementGateFor(key string) *settlementGate {
	settlementGates.mu.Lock()
	defer settlementGates.mu.Unlock()
	return settlementGates.m[key]
}

type settlementMode string

const (
	settleSuccess  settlementMode = "success"
	settleDelete   settlementMode = "delete"
	settleRelease  settlementMode = "release"
	settleRetryErr settlementMode = "retry-error"
	settleFailErr  settlementMode = "fail-error"
	// attempt 1 succeeds after blocking; attempts 2+ fail transiently.
	settleStaleThenRetryErr settlementMode = "stale-then-retry-error"
)

type settlementJob struct {
	GateKey string
	Mode    settlementMode
	Options queue.Options
}

func (j settlementJob) JobOptions() queue.Options { return j.Options }

func (j settlementJob) Handle(ctx context.Context) error {
	attempt := queue.AttemptOf(ctx).Number()
	if j.GateKey != "" && (j.Mode != settleStaleThenRetryErr || attempt == 1) {
		if g := settlementGateFor(j.GateKey); g != nil {
			blocked := false
			g.once.Do(func() {
				blocked = true
				close(g.started)
			})
			if blocked {
				<-g.release
			}
		}
	}
	switch j.Mode {
	case settleRelease:
		return queue.Release(10 * time.Second)
	case settleDelete:
		return queue.Delete()
	case settleRetryErr:
		return errors.New("transient failure")
	case settleFailErr:
		return queue.Fail(errors.New("permanent failure"))
	case settleStaleThenRetryErr:
		if attempt == 1 {
			return nil
		}
		return errors.New("transient failure")
	default:
		return nil
	}
}

type memoryDriver struct {
	mu      sync.Mutex
	entries []*memoryEntry
}

type memoryEntry struct {
	queue    string
	payload  []byte
	attempts int
	reserved bool
	deleted  bool
}

type memoryReserved struct {
	driver  *memoryDriver
	entry   *memoryEntry
	attempt int

	override *struct {
		held bool
		err  error
	}

	mu           sync.Mutex
	deleteCalls  int
	releaseCalls int
	lastHeld     *bool
}

func (d *memoryDriver) Push(_ context.Context, q string, payload []byte, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, &memoryEntry{queue: q, payload: slices.Clone(payload)})
	return nil
}

func (d *memoryDriver) Reserve(_ context.Context, queues []string) (queue.Reserved, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, q := range queues {
		for _, e := range d.entries {
			if e.deleted || e.reserved || e.queue != q {
				continue
			}
			e.reserved = true
			e.attempts++
			return &memoryReserved{driver: d, entry: e, attempt: e.attempts}, nil
		}
	}
	return nil, nil
}

func (d *memoryDriver) Clear(_ context.Context, q string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64
	for _, e := range d.entries {
		if !e.deleted && e.queue == q {
			e.deleted = true
			n++
		}
	}
	return n, nil
}

func (d *memoryDriver) expireAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range d.entries {
		if !e.deleted {
			e.reserved = false
		}
	}
}

func (r *memoryReserved) Queue() string                       { return r.entry.queue }
func (r *memoryReserved) Payload() []byte                     { return r.entry.payload }
func (r *memoryReserved) Attempts() int                       { return r.attempt }
func (r *memoryReserved) Renew(context.Context) (bool, error) { return true, nil }

func (r *memoryReserved) Delete(_ context.Context) (bool, error) {
	held, err := r.settle(true)
	r.mu.Lock()
	r.deleteCalls++
	r.lastHeld = &held
	r.mu.Unlock()
	return held, err
}

func (r *memoryReserved) Release(_ context.Context, _ time.Duration) (bool, error) {
	held, err := r.settle(false)
	r.mu.Lock()
	r.releaseCalls++
	r.lastHeld = &held
	r.mu.Unlock()
	return held, err
}

func (r *memoryReserved) settle(deleteEntry bool) (bool, error) {
	if r.override != nil {
		return r.override.held, r.override.err
	}
	r.driver.mu.Lock()
	defer r.driver.mu.Unlock()
	held := !r.entry.deleted && r.entry.reserved && r.entry.attempts == r.attempt
	if held {
		r.entry.reserved = false
		r.entry.deleted = deleteEntry
	}
	return held, nil
}

type failerMemoryReserved struct {
	*memoryReserved
	failCalls int
}

func (f *failerMemoryReserved) Fail(ctx context.Context, _ error) (bool, error) {
	f.failCalls++
	return f.Delete(ctx)
}

type failerMemoryDriver struct{ *memoryDriver }

func (d *failerMemoryDriver) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	r, err := d.memoryDriver.Reserve(ctx, queues)
	if r == nil || err != nil {
		return nil, err
	}
	return &failerMemoryReserved{memoryReserved: r.(*memoryReserved)}, nil
}

type settlementEvents struct {
	mu        sync.Mutex
	processed []queue.JobProcessed
	failed    []queue.JobFailed
}

func (e *settlementEvents) record(_ context.Context, ev any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch v := ev.(type) {
	case queue.JobProcessed:
		e.processed = append(e.processed, v)
	case queue.JobFailed:
		e.failed = append(e.failed, v)
	}
}

func (e *settlementEvents) snapshot() ([]queue.JobProcessed, []queue.JobFailed) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.processed), slices.Clone(e.failed)
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func openSettlementSQLite(t *testing.T) *db.DB {
	t.Helper()
	conn, err := db.Open(db.Config{URL: "sqlite:" + filepath.Join(t.TempDir(), "queue.sqlite")}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for _, stmt := range []string{
		"create table jobs (id integer primary key autoincrement, queue varchar(255) not null, payload text not null, attempts integer not null default 0, reserved_at datetime, available_at datetime not null, created_at datetime not null)",
		"create table failed_jobs (id integer primary key autoincrement, job_id varchar(36) not null unique, connection varchar(255) not null, queue varchar(255) not null, payload text not null, error text not null, failed_at datetime not null)",
	} {
		if _, err := conn.Exec(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	return conn
}

func newSettlementQueue(t *testing.T, driver queue.Driver, failedDB *db.DB, logOut io.Writer) (*queue.Queue, *cache.Cache, *settlementEvents) {
	t.Helper()
	c := cache.New(cache.NewMemoryStore(), "")
	ev := &settlementEvents{}
	cfg := queue.Config{
		Default:     "mem",
		Connections: map[string]queue.Connection{"mem": {Driver: driver, Queue: "default"}},
		Jobs:        []any{settlementJob{}},
		Cache:       c,
		Logger:      slog.New(slog.NewTextHandler(logOut, nil)),
		Events:      ev.record,
	}
	if failedDB != nil {
		cfg.Failed = queue.NewFailedJobs(failedDB, "failed_jobs")
	}
	q, err := queue.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return q, c, ev
}

func TestWorkerSettlementRespectsOwnership(t *testing.T) {
	cases := []struct {
		name        string
		mode        settlementMode
		useFailer   bool
		wantOutcome queue.Outcome
		wantDelete  bool
		wantRelease bool
		wantFailer  bool
		wantFailed  bool
	}{
		{name: "delete-on-success", mode: settleSuccess, wantOutcome: queue.Succeeded, wantDelete: true},
		{name: "delete-on-explicit-delete", mode: settleDelete, wantOutcome: queue.Deleted, wantDelete: true},
		{name: "release-on-explicit-release", mode: settleRelease, wantOutcome: queue.Released, wantRelease: true},
		{name: "release-on-retryable-error", mode: settleRetryErr, wantOutcome: queue.Retrying, wantRelease: true},
		{name: "delete-on-permanent-failure", mode: settleFailErr, wantOutcome: queue.Failed, wantDelete: true, wantFailed: true},
		{name: "failer-on-permanent-failure", mode: settleFailErr, useFailer: true, wantOutcome: queue.Failed, wantFailer: true, wantFailed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			makeEnv := func(failedDB *db.DB, logs io.Writer) (*memoryDriver, *queue.Queue, *cache.Cache, *settlementEvents) {
				base := &memoryDriver{}
				var d queue.Driver = base
				if tc.useFailer {
					d = &failerMemoryDriver{memoryDriver: base}
				}
				q, c, ev := newSettlementQueue(t, d, failedDB, logs)
				return base, q, c, ev
			}

			t.Run("valid-ownership", func(t *testing.T) {
				var failedDB *db.DB
				if tc.wantFailed {
					failedDB = openSettlementSQLite(t)
				}
				_, q, cacheStore, rec := makeEnv(failedDB, io.Discard)
				worker, _ := q.Worker("mem")

				opts := queue.Options{Tries: 3}
				if !tc.wantRelease {
					opts = queue.Options{RetryFor: time.Hour, MaxErrors: 3}
				}
				jobID, err := q.Dispatch(t.Context(), settlementJob{Mode: tc.mode, Options: opts})
				if err != nil {
					t.Fatal(err)
				}
				res, _ := worker.Reserve(t.Context(), []string{"default"})
				errKey := "laravel:job-errors:" + string(jobID)
				if !tc.wantRelease {
					_ = cacheStore.Put(t.Context(), errKey, int64(2), time.Hour)
				}

				processed, err := worker.Process(t.Context(), res)
				if err != nil {
					t.Fatalf("Process err = %v, want nil", err)
				}
				if processed.Outcome != tc.wantOutcome {
					t.Errorf("Outcome = %s, want %s", processed.Outcome, tc.wantOutcome)
				}
				if evs, _ := rec.snapshot(); len(evs) != 1 || evs[0].Outcome != tc.wantOutcome {
					t.Errorf("JobProcessed = %+v, want 1 %s event", evs, tc.wantOutcome)
				}
				if tc.wantFailed {
					_, failedEvs := rec.snapshot()
					if len(failedEvs) != 1 {
						t.Errorf("JobFailed count = %d, want 1", len(failedEvs))
					}
					n, err := db.Table("failed_jobs").On(failedDB).Count(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					wantDB := 1
					if tc.useFailer {
						wantDB = 0
					}
					if n != wantDB {
						t.Errorf("failed_jobs count = %d, want %d", n, wantDB)
					}
				}
				if !tc.wantRelease {
					if _, ok, _ := cacheStore.Get[int64](t.Context(), errKey); ok {
						t.Errorf("expected %q to be cleared on valid %s", errKey, tc.wantOutcome)
					}
				}
				assertReservedSettled(t, res, tc.wantDelete, tc.wantRelease, tc.wantFailer, true)
			})

			t.Run("lost-ownership", func(t *testing.T) {
				var failedDB *db.DB
				if tc.wantFailed {
					failedDB = openSettlementSQLite(t)
				}
				logs := &syncLogBuffer{}
				base, q, cacheStore, rec := makeEnv(failedDB, logs)
				workerA, _ := q.Worker("mem")
				workerB, _ := q.Worker("mem")

				gateKey := t.Name()
				g := newSettlementGate(gateKey)
				jobID, err := q.Dispatch(t.Context(), settlementJob{
					GateKey: gateKey,
					Mode:    tc.mode,
					Options: queue.Options{Tries: 3},
				})
				if err != nil {
					t.Fatal(err)
				}
				resA, _ := workerA.Reserve(t.Context(), []string{"default"})
				type resultPair struct {
					p   queue.Processed
					err error
				}
				doneA := make(chan resultPair, 1)
				go func() {
					p, err := workerA.Process(t.Context(), resA)
					doneA <- resultPair{p, err}
				}()
				<-g.started

				base.expireAll()
				resB, _ := workerB.Reserve(t.Context(), []string{"default"})
				if resB == nil {
					t.Fatal("workerB did not reclaim job")
				}

				errKey := "laravel:job-errors:" + string(jobID)
				_ = cacheStore.Put(t.Context(), errKey, int64(2), time.Hour)

				close(g.release)
				gotA := <-doneA

				if !errors.Is(gotA.err, queue.ErrReservationLost) {
					t.Errorf("Worker A err = %v, want queue.ErrReservationLost", gotA.err)
				}
				if gotA.p != (queue.Processed{}) {
					t.Errorf("Worker A Processed = %+v, want zero value", gotA.p)
				}
				if processedEvs, failedEvs := rec.snapshot(); len(processedEvs) != 0 || len(failedEvs) != 0 {
					t.Errorf("unexpected events on lost ownership: processed=%+v failed=%+v", processedEvs, failedEvs)
				}
				if failedDB != nil {
					if n, err := db.Table("failed_jobs").On(failedDB).Count(t.Context()); err != nil || n != 0 {
						t.Errorf("failed_jobs = (%d, %v), want 0, nil", n, err)
					}
				}
				if val, ok, _ := cacheStore.Get[int64](t.Context(), errKey); !ok || val != 2 {
					t.Errorf("Worker A cleared/changed %q: val=%d, ok=%t, want 2/true", errKey, val, ok)
				}
				if tc.mode == settleRetryErr && strings.Contains(logs.String(), "will be retried") {
					t.Errorf("logged retry warning despite lost ownership:\n%s", logs.String())
				}
				if ok, err := resB.Delete(t.Context()); !ok || err != nil {
					t.Errorf("Worker B lost reservation: Delete=(%t, %v)", ok, err)
				}
				assertReservedSettled(t, resA, tc.wantDelete, tc.wantRelease, tc.wantFailer, false)
			})

			for _, driverHeld := range []bool{false, true} {
				sub := "driver-error-held-false"
				if driverHeld {
					sub = "driver-error-held-true"
				}
				t.Run(sub, func(t *testing.T) {
					_, q, cacheStore, rec := makeEnv(nil, io.Discard)
					worker, _ := q.Worker("mem")

					driverErr := errors.New("backend unavailable")
					opts := queue.Options{Tries: 3}
					if !tc.wantRelease {
						opts = queue.Options{RetryFor: time.Hour, MaxErrors: 3}
					}
					jobID, err := q.Dispatch(t.Context(), settlementJob{Mode: tc.mode, Options: opts})
					if err != nil {
						t.Fatal(err)
					}
					res, _ := worker.Reserve(t.Context(), []string{"default"})
					setOverride(res, driverHeld, driverErr)

					errKey := "laravel:job-errors:" + string(jobID)
					_ = cacheStore.Put(t.Context(), errKey, int64(2), time.Hour)

					processed, gotErr := worker.Process(t.Context(), res)
					if !errors.Is(gotErr, driverErr) || errors.Is(gotErr, queue.ErrReservationLost) {
						t.Errorf("err = %v, want %v (not ErrReservationLost)", gotErr, driverErr)
					}
					if processed != (queue.Processed{}) {
						t.Errorf("Processed = %+v, want zero value", processed)
					}
					if processedEvs, failedEvs := rec.snapshot(); len(processedEvs) != 0 || len(failedEvs) != 0 {
						t.Errorf("unexpected events on driver error: processed=%+v failed=%+v", processedEvs, failedEvs)
					}
					if val, ok, _ := cacheStore.Get[int64](t.Context(), errKey); !ok || val != 2 {
						t.Errorf("error counter %q changed despite driver error: val=%d, ok=%t", errKey, val, ok)
					}
				})
			}
		})
	}
}

func TestWorkerUnreadableSettlementOwnership(t *testing.T) {
	driverErr := errors.New("storage failure")

	for _, useFailer := range []bool{false, true} {
		name := "delete"
		if useFailer {
			name = "failer"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				sub     string
				held    bool
				err     error
				wantErr error
			}{
				{sub: "valid-ownership", held: true},
				{sub: "lost-ownership", held: false, wantErr: queue.ErrReservationLost},
				{sub: "driver-error-held-false", held: false, err: driverErr, wantErr: driverErr},
				{sub: "driver-error-held-true", held: true, err: driverErr, wantErr: driverErr},
			} {
				t.Run(tc.sub, func(t *testing.T) {
					base := &memoryDriver{}
					var driver queue.Driver = base
					if useFailer {
						driver = &failerMemoryDriver{memoryDriver: base}
					}
					failedDB := openSettlementSQLite(t)
					logs := &syncLogBuffer{}
					q, _, rec := newSettlementQueue(t, driver, failedDB, logs)
					worker, _ := q.Worker("mem")

					_ = driver.Push(t.Context(), "default", []byte(`{"id":"01900000-0000-7000-8000-000000000001","job":"broken.Job","version":99}`), 0)
					res, _ := worker.Reserve(t.Context(), []string{"default"})
					setOverride(res, tc.held, tc.err)

					processed, gotErr := worker.Process(t.Context(), res)
					nFailed, err := db.Table("failed_jobs").On(failedDB).Count(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if tc.wantErr == nil {
						if gotErr != nil || processed.Outcome != queue.Failed || processed.Name != "broken.Job" {
							t.Fatalf("got (%+v, %v), want Failed for broken.Job", processed, gotErr)
						}
						wantDB := 1
						if useFailer {
							wantDB = 0
						}
						if nFailed != wantDB {
							t.Errorf("failed_jobs = %d, want %d", nFailed, wantDB)
						}
						if !strings.Contains(logs.String(), "level=ERROR") {
							t.Errorf("expected error log on held=true, got %q", logs.String())
						}
					} else {
						if !errors.Is(gotErr, tc.wantErr) || (tc.wantErr != queue.ErrReservationLost && errors.Is(gotErr, queue.ErrReservationLost)) {
							t.Errorf("gotErr = %v, want %v", gotErr, tc.wantErr)
						}
						if processed != (queue.Processed{}) || nFailed != 0 || strings.Contains(logs.String(), "level=ERROR") {
							t.Errorf("unexpected side effects: processed=%+v nFailed=%d logs=%q", processed, nFailed, logs.String())
						}
					}
					if processedEvs, failedEvs := rec.snapshot(); len(processedEvs) != 0 || len(failedEvs) != 0 {
						t.Errorf("unexpected events on unreadable job: processed=%+v failed=%+v", processedEvs, failedEvs)
					}
				})
			}
		})
	}
}

func TestDatabaseDriverSettlementOwnership(t *testing.T) {
	conn := openSettlementSQLite(t)
	dbDriver := queue.NewDatabaseDriver(conn, "jobs")
	q, cacheStore, rec := newSettlementQueue(t, dbDriver, conn, io.Discard)
	workerA, _ := q.Worker("mem")
	workerB, _ := q.Worker("mem")

	gateKey := t.Name()
	g := newSettlementGate(gateKey)
	jobID, err := q.Dispatch(t.Context(), settlementJob{
		GateKey: gateKey,
		Mode:    settleSuccess,
		Options: queue.Options{RetryFor: time.Hour, MaxErrors: 3},
	})
	if err != nil {
		t.Fatal(err)
	}

	resA, err := workerA.Reserve(t.Context(), []string{"default"})
	if err != nil || resA == nil {
		t.Fatalf("workerA.Reserve = (%v, %v)", resA, err)
	}
	doneA := make(chan error, 1)
	go func() {
		_, err := workerA.Process(t.Context(), resA)
		doneA <- err
	}()
	<-g.started

	expiredAt := time.Now().UTC().Add(-(queue.Lease + 5*time.Second))
	if _, err := db.Table("jobs").On(conn).Update(t.Context(), db.Values{"reserved_at": expiredAt}); err != nil {
		t.Fatal(err)
	}
	resB, err := workerB.Reserve(t.Context(), []string{"default"})
	if err != nil || resB == nil || resB.Attempts() != 2 {
		t.Fatalf("workerB.Reserve = (%v, %v), want attempt 2", resB, err)
	}

	errKey := "laravel:job-errors:" + string(jobID)
	_ = cacheStore.Put(t.Context(), errKey, int64(2), time.Hour)

	close(g.release)
	if errA := <-doneA; !errors.Is(errA, queue.ErrReservationLost) {
		t.Errorf("real DatabaseDriver: Worker A err = %v, want ErrReservationLost", errA)
	}
	if ok, err := resB.Delete(t.Context()); !ok || err != nil {
		t.Fatalf("workerB.Delete = (%t, %v), want true, nil", ok, err)
	}
	if processedEvs, _ := rec.snapshot(); len(processedEvs) != 0 {
		t.Errorf("real DatabaseDriver: emitted unexpected JobProcessed events: %+v", processedEvs)
	}
	if val, ok, _ := cacheStore.Get[int64](t.Context(), errKey); !ok || val != 2 {
		t.Errorf("real DatabaseDriver: error counter %q changed: val=%d, ok=%t", errKey, val, ok)
	}
}

func TestWorkerSettlementPreservesMaxErrorsCounterOnLostDelete(t *testing.T) {
	driver := &memoryDriver{}
	conn := openSettlementSQLite(t)
	q, _, _ := newSettlementQueue(t, driver, conn, io.Discard)
	workerA, _ := q.Worker("mem")
	workerB, _ := q.Worker("mem")

	gateKey := t.Name()
	g := newSettlementGate(gateKey)
	if _, err := q.Dispatch(t.Context(), settlementJob{
		GateKey: gateKey,
		Mode:    settleStaleThenRetryErr,
		Options: queue.Options{RetryFor: time.Hour, MaxErrors: 3},
	}); err != nil {
		t.Fatal(err)
	}

	resA, _ := workerA.Reserve(t.Context(), []string{"default"})
	doneA := make(chan error, 1)
	go func() {
		_, err := workerA.Process(t.Context(), resA)
		doneA <- err
	}()
	<-g.started

	driver.expireAll()
	resB2, _ := workerB.Reserve(t.Context(), []string{"default"})
	procB2, errB2 := workerB.Process(t.Context(), resB2)
	if errB2 != nil || procB2.Outcome != queue.Retrying {
		t.Fatalf("attempt 2 Process = (%+v, %v), want Retrying", procB2, errB2)
	}

	close(g.release)
	if errA := <-doneA; !errors.Is(errA, queue.ErrReservationLost) {
		t.Fatalf("stale Worker A err = %v, want ErrReservationLost", errA)
	}

	resB3, _ := workerB.Reserve(t.Context(), []string{"default"})
	procB3, errB3 := workerB.Process(t.Context(), resB3)
	if errB3 != nil || procB3.Outcome != queue.Failed {
		t.Errorf("attempt 3 = (%+v, %v), want Failed, nil (MaxErrors preserved across stale Delete)", procB3, errB3)
	}
}

func TestWorkerSettlementFailureMarksSpanAsFailed(t *testing.T) {
	driver := &memoryDriver{}
	q, _, _ := newSettlementQueue(t, driver, nil, io.Discard)
	worker, _ := q.Worker("mem")

	if _, err := q.Dispatch(t.Context(), settlementJob{Mode: settleSuccess}); err != nil {
		t.Fatal(err)
	}
	res, _ := worker.Reserve(t.Context(), []string{"default"})
	setOverride(res, false, nil)

	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	ctx := telemetry.WithTracer(t.Context(), provider.Tracer("test"))

	if _, err := worker.Process(ctx, res); !errors.Is(err, queue.ErrReservationLost) {
		t.Fatalf("err = %v, want ErrReservationLost", err)
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	if spans[0].Status.Code != codes.Error || spans[0].Status.Description != queue.ErrReservationLost.Error() {
		t.Errorf("span status = %+v, want Error with %q", spans[0].Status, queue.ErrReservationLost.Error())
	}
}

func setOverride(res queue.Reserved, held bool, err error) {
	override := &struct {
		held bool
		err  error
	}{held: held, err: err}
	if f, ok := res.(*failerMemoryReserved); ok {
		f.override = override
		return
	}
	res.(*memoryReserved).override = override
}

func assertReservedSettled(t *testing.T, res queue.Reserved, wantDelete, wantRelease, wantFailer, wantHeld bool) {
	t.Helper()
	var mr *memoryReserved
	failCalls := 0
	if f, ok := res.(*failerMemoryReserved); ok {
		mr = f.memoryReserved
		failCalls = f.failCalls
	} else {
		mr = res.(*memoryReserved)
	}
	mr.mu.Lock()
	delCalls, relCalls, lastHeld := mr.deleteCalls, mr.releaseCalls, mr.lastHeld
	mr.mu.Unlock()

	if wantDelete && delCalls != 1 || (!wantDelete && !wantFailer && delCalls != 0) {
		t.Errorf("Delete calls = %d (wantDelete=%t, wantFailer=%t)", delCalls, wantDelete, wantFailer)
	}
	if wantRelease && relCalls != 1 || (!wantRelease && relCalls != 0) {
		t.Errorf("Release calls = %d (wantRelease=%t)", relCalls, wantRelease)
	}
	if wantFailer && failCalls != 1 {
		t.Errorf("Fail calls = %d, want 1", failCalls)
	}
	if lastHeld == nil || *lastHeld != wantHeld {
		t.Errorf("last held = %v, want %t", lastHeld, wantHeld)
	}
}
