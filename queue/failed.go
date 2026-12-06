package queue

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
)

// FailedJobs stores permanently failed jobs in a SQL database table with
// columns id, job_id, connection, queue, payload, error, and failed_at. The
// queue:failed command lists stored failures and queue:retry re-dispatches
// them.
type FailedJobs struct {
	conn  *db.DB
	table string
}

// NewFailedJobs returns a [*FailedJobs] store backed by table (typically
// "failed_jobs") on conn.
func NewFailedJobs(conn *db.DB, table string) *FailedJobs {
	if conn != nil {
		conn = conn.Writer()
	}

	return &FailedJobs{conn: conn, table: table}
}

// FailedJob represents a job that failed permanently and was recorded in
// [FailedJobs].
type FailedJob struct {
	// ID is the [JobID] assigned when the job was dispatched.
	ID JobID
	// Connection is the queue connection on which the job ran.
	Connection string
	// Queue is the queue name from which the job was reserved.
	Queue string
	// Payload is the raw JSON payload of the queued job.
	Payload []byte
	// Error is the error message that caused the permanent failure.
	Error string
	// FailedAt is the time the failure was recorded.
	FailedAt time.Time
}

// Name returns the registered job name decoded from j.Payload, or an empty
// string if the payload cannot be parsed.
func (j FailedJob) Name() string {
	var p struct {
		Job string `json:"job"`
	}
	_ = json.Unmarshal(j.Payload, &p)

	return p.Job
}

type failedRow struct {
	JobID      string
	Connection string
	Queue      string
	Payload    string
	Error      string
	FailedAt   time.Time
}

func (r failedRow) job() FailedJob {
	return FailedJob{ID: JobID(r.JobID), Connection: r.Connection, Queue: r.Queue, Payload: []byte(r.Payload), Error: r.Error, FailedAt: r.FailedAt}
}

var failedColumns = []string{"job_id", "connection", "queue", "payload", "error", "failed_at"}

func (f *FailedJobs) record(ctx context.Context, job FailedJob) error {
	if _, err := f.Forget(ctx, job.ID); err != nil {
		return err
	}

	return db.Table(f.table).On(f.conn).Insert(ctx, db.Values{
		"job_id":     string(job.ID),
		"connection": job.Connection,
		"queue":      job.Queue,
		"payload":    string(job.Payload),
		"error":      job.Error,
		"failed_at":  job.FailedAt,
	})
}

// All returns all recorded failed jobs ordered from most recent to oldest.
func (f *FailedJobs) All(ctx context.Context) ([]FailedJob, error) {
	rows, err := db.Table(f.table).On(f.conn).Select(failedColumns...).OrderByDesc("id").Get[failedRow](ctx)
	if err != nil {
		return nil, err
	}
	jobs := make([]FailedJob, len(rows))
	for i, row := range rows {
		jobs[i] = row.job()
	}

	return jobs, nil
}

// Find returns the [FailedJob] with the given id. It returns false with a nil
// error if no failed job has that id.
func (f *FailedJobs) Find(ctx context.Context, id JobID) (FailedJob, bool, error) {
	rows, err := db.Table(f.table).On(f.conn).Select(failedColumns...).Where("job_id", "=", string(id)).Get[failedRow](ctx)
	if err != nil || len(rows) == 0 {
		return FailedJob{}, false, err
	}

	return rows[0].job(), true, nil
}

// Forget deletes the failed job with the given id and reports whether a
// matching row was deleted.
func (f *FailedJobs) Forget(ctx context.Context, id JobID) (bool, error) {
	deleted, err := db.Table(f.table).On(f.conn).Where("job_id", "=", string(id)).Delete(ctx)

	return deleted > 0, err
}

// Flush deletes failed jobs recorded before the given time, or all failed jobs
// if before is the zero [time.Time], and returns the number of deleted rows.
func (f *FailedJobs) Flush(ctx context.Context, before time.Time) (int64, error) {
	q := db.Table(f.table).On(f.conn)
	if !before.IsZero() {
		q = q.Where("failed_at", "<", before)
	}

	return q.Delete(ctx)
}

// Retry pushes job back onto its original connection and queue with a fresh
// dispatch timestamp and removes it from [FailedJobs]. It returns an error if
// the original connection is no longer configured or the payload cannot be
// decoded.
func (q *Queue) Retry(ctx context.Context, job FailedJob) error {
	conn, ok := q.shared.cfg.Connections[job.Connection]
	if !ok {
		return fmt.Errorf("queue: the job's connection %s isn't a queue connection anymore", job.Connection)
	}
	p, err := decodePayload(job.Payload)
	if err != nil {
		return err
	}
	p.DispatchedAt = scope.Now(ctx).Unix()
	data, err := p.encode()
	if err != nil {
		return err
	}
	if conn.Driver == SyncDriver {
		err = q.runOnce(ctx, routed{p: p, options: q.options(p.Job, p.Data), connection: job.Connection, queue: job.Queue})
	} else {
		err = conn.Driver.Push(ctx, job.Queue, data, 0)
	}
	if err != nil {
		return err
	}
	if failed := q.shared.cfg.Failed; failed != nil {
		_, err = failed.Forget(ctx, job.ID)
	}

	return err
}
