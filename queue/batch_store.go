package queue

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
)

const batchChunk = 200

// BatchStore persists job batch progress in two database tables: one row per
// batch (typically job_batches) and one row per member job (typically
// job_batch_jobs).
type BatchStore struct {
	conn             *db.DB
	table, jobsTable string
}

// NewBatchStore returns a [*BatchStore] backed by table and jobsTable on conn.
func NewBatchStore(conn *db.DB, table, jobsTable string) *BatchStore {
	if conn != nil {
		conn = conn.Writer()
	}

	return &BatchStore{conn: conn, table: table, jobsTable: jobsTable}
}

// memberStatus is a batch job's state: pending until it runs, then
// succeeded, failed, or skipped.
type memberStatus string

const (
	memberPending   memberStatus = "pending"
	memberSucceeded memberStatus = "succeeded"
	memberFailed    memberStatus = "failed"
	memberSkipped   memberStatus = "skipped"
)

// reached says which callbacks a job's end makes due.
type reached struct {
	then, catch, finally, cancelled bool
	options                         batchOptions
}

func (s *BatchStore) create(ctx context.Context, spec *batchSpec) error {
	options, err := json.Marshal(spec.Options)
	if err != nil {
		return fmt.Errorf("queue: the batch couldn't be encoded: %w", err)
	}
	members := spec.memberIDs()
	now := scope.Now(ctx)
	row := db.Values{
		"id": string(spec.ID), "name": spec.Name, "total_jobs": len(members), "pending_jobs": len(members),
		"failed_jobs": 0, "options": string(options), "created_at": now, "finished_at": nil,
	}
	if len(members) == 0 {
		row["finished_at"] = now
	}

	return db.Transaction(s.conn.Context(ctx), func(ctx context.Context) error {
		if err := db.Table(s.table).Insert(ctx, row); err != nil {
			return err
		}

		return s.insertMembers(ctx, spec.ID, members)
	})
}

func (s *BatchStore) insertMembers(ctx context.Context, batch BatchID, members []string) error {
	for chunk := range slices.Chunk(members, batchChunk) {
		rows := make([]db.Values, len(chunk))
		for i, member := range chunk {
			rows[i] = db.Values{"batch_id": string(batch), "job_id": member, "status": string(memberPending)}
		}
		if err := db.Table(s.jobsTable).Insert(ctx, rows...); err != nil {
			return err
		}
	}

	return nil
}

// record records how a member of the batch ended. rest are the members of
// its chain that won't run now, which a failure or a skip skips, and joined
// are the members its success added to the batch or its chain. It reports
// nil when the member had already been recorded or the batch is gone.
func (s *BatchStore) record(ctx context.Context, id BatchID, member string, to memberStatus, rest, joined []string) (*reached, error) {
	var due *reached
	err := db.Transaction(s.conn.Context(ctx), func(ctx context.Context) error {
		changed, err := s.setStatus(ctx, id, []string{member}, memberPending, to)
		if err != nil {
			return err
		}
		retried := false
		if to == memberSucceeded && changed == 0 {
			if changed, err = s.setStatus(ctx, id, []string{member}, memberFailed, to); err != nil {
				return err
			}
			retried = changed > 0
		}
		var skipped, revived int64
		switch {
		case to == memberFailed || to == memberSkipped:
			skipped, err = s.setStatus(ctx, id, rest, memberPending, memberSkipped)
		case retried:
			revived, err = s.setStatus(ctx, id, rest, memberSkipped, memberPending)
		}
		if err != nil {
			return err
		}
		if changed == 0 && skipped == 0 {
			return nil
		}
		if to != memberSucceeded {
			joined = nil
		}
		if err := s.insertMembers(ctx, id, joined); err != nil {
			return err
		}

		var failedBy int64
		switch {
		case to == memberFailed:
			failedBy = changed
		case retried:
			failedBy = -1
		}
		pendingBy := skipped - revived - int64(len(joined))
		if to != memberFailed {
			pendingBy += changed
		}
		_, err = db.Table(s.table).Where("id", "=", string(id)).Update(ctx, db.Values{
			"total_jobs":   db.Raw("total_jobs + ?", len(joined)),
			"pending_jobs": db.Raw("pending_jobs - ?", pendingBy),
			"failed_jobs":  db.Raw("failed_jobs + ?", failedBy),
		})
		if err != nil {
			return err
		}
		due, err = s.reach(ctx, id, to == memberFailed && changed > 0, pendingBy, failedBy)

		return err
	})

	return due, err
}

// reach reads the batch's counts after a member's end moved them by
// pendingBy and failedBy, cancels the batch when failed is a failure it
// doesn't allow, keeps whether it has finished, and says which callbacks
// are due. It returns nil when the batch is gone.
func (s *BatchStore) reach(ctx context.Context, id BatchID, failed bool, pendingBy, failedBy int64) (*reached, error) {
	batch := db.Table(s.table).Where("id", "=", string(id))
	type batchStateRow struct {
		PendingJobs int64
		FailedJobs  int64
		CancelledAt *time.Time
		FinishedAt  *time.Time
		Options     string
	}
	rows, err := batch.Select("pending_jobs", "failed_jobs", "cancelled_at", "finished_at", "options").Get[batchStateRow](ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := rows[0]
	var options batchOptions
	if err := json.Unmarshal([]byte(row.Options), &options); err != nil {
		return nil, fmt.Errorf("queue: the options of the batch %s couldn't be read: %w", id, err)
	}

	cancelled, finished := row.CancelledAt != nil, row.FinishedAt != nil
	now := scope.Now(ctx)
	if failed && !options.AllowFailures && !cancelled {
		if _, err := batch.Update(ctx, db.Values{"cancelled_at": now}); err != nil {
			return nil, err
		}
		cancelled = true
	}
	finishedNow := row.PendingJobs-row.FailedJobs == 0
	if finishedNow != finished {
		var finishedAt any
		if finishedNow {
			finishedAt = now
		}
		if _, err := batch.Update(ctx, db.Values{"finished_at": finishedAt}); err != nil {
			return nil, err
		}
	}

	return &reached{
		then:      !cancelled && row.PendingJobs+pendingBy > 0 && row.PendingJobs == 0,
		catch:     failed && row.FailedJobs-failedBy == 0,
		finally:   finishedNow && !finished,
		cancelled: cancelled,
		options:   options,
	}, nil
}

func (s *BatchStore) setStatus(ctx context.Context, id BatchID, members []string, from, to memberStatus) (int64, error) {
	var moved int64
	for chunk := range slices.Chunk(members, batchChunk) {
		n, err := db.Table(s.jobsTable).Where("batch_id", "=", string(id)).Where("status", "=", string(from)).
			WhereIn("job_id", chunk).Update(ctx, db.Values{"status": string(to)})
		if err != nil {
			return moved, err
		}
		moved += n
	}

	return moved, nil
}

func (s *BatchStore) cancel(ctx context.Context, id BatchID) error {
	_, err := db.Table(s.table).On(s.conn).Where("id", "=", string(id)).WhereNull("cancelled_at").
		Update(ctx, db.Values{"cancelled_at": scope.Now(ctx)})

	return err
}

func (s *BatchStore) cancelled(ctx context.Context, id BatchID) (bool, error) {
	return db.Table(s.table).On(s.conn).Where("id", "=", string(id)).WhereNotNull("cancelled_at").Exists(ctx)
}

func (s *BatchStore) failedJobs(ctx context.Context, id BatchID) ([]JobID, error) {
	return db.Table(s.jobsTable).On(s.conn).Where("batch_id", "=", string(id)).Where("status", "=", string(memberFailed)).
		OrderBy("job_id").Pluck[JobID](ctx, "job_id")
}

func (s *BatchStore) prune(ctx context.Context, which Prune, before time.Time) (int64, error) {
	selected := func(q *db.Query) *db.Query {
		switch which {
		case PruneUnfinished:
			return q.WhereNull("finished_at").Where("created_at", "<", before)
		case PruneCancelled:
			return q.WhereNotNull("cancelled_at").Where("created_at", "<", before)
		}

		return q.WhereNotNull("finished_at").Where("finished_at", "<", before)
	}
	var deleted int64
	for {
		ids, err := selected(db.Table(s.table).On(s.conn)).OrderBy("id").Limit(batchChunk).Pluck[string](ctx, "id")
		if err != nil {
			return deleted, err
		}
		if len(ids) == 0 {
			return deleted, nil
		}
		err = db.Transaction(s.conn.Context(ctx), func(ctx context.Context) error {
			if _, err := db.Table(s.jobsTable).WhereIn("batch_id", ids).Delete(ctx); err != nil {
				return err
			}
			n, err := db.Table(s.table).WhereIn("id", ids).Delete(ctx)
			deleted += n

			return err
		})
		if err != nil {
			return deleted, err
		}
	}
}

// Find loads the [Batch] with the given id. It returns false with a nil error
// if no batch has that id.
func (s *BatchStore) Find(ctx context.Context, id BatchID) (*Batch, bool, error) {
	type batchRow struct {
		Name        *string
		TotalJobs   int
		PendingJobs int
		FailedJobs  int
		CreatedAt   time.Time
		CancelledAt *time.Time
		FinishedAt  *time.Time
	}
	rows, err := db.Table(s.table).On(s.conn).Select("name", "total_jobs", "pending_jobs", "failed_jobs", "created_at", "cancelled_at", "finished_at").
		Where("id", "=", string(id)).Get[batchRow](ctx)
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	row := rows[0]
	batch := &Batch{
		ID: id, TotalJobs: row.TotalJobs, PendingJobs: row.PendingJobs, FailedJobs: row.FailedJobs,
		CreatedAt: row.CreatedAt, CancelledAt: row.CancelledAt, FinishedAt: row.FinishedAt,
	}

	if row.Name != nil {
		batch.Name = *row.Name
	}

	return batch, true, nil
}
