package queue

import (
	"cmp"
	"time"
)

// Recorder intercepts dispatched jobs and batches in tests instead of pushing
// them to a driver. Jobs for which Records returns false still dispatch
// normally. Install a Recorder with [Queue.Fake] or through queuetest.New.
type Recorder interface {
	// Records reports whether the recorder intercepts this job.
	Records(job any) bool
	// Record stores a job that would have been pushed to a queue.
	Record(job Pushed)
	// RecordBatch stores a batch that would have been dispatched without
	// running its jobs.
	RecordBatch(batch Batched)
}

// Fake installs r to record matching jobs and all batches instead of pushing
// them to a driver. It returns false and makes no change if a fake is already
// installed. Tests typically install a fake through queuetest.New.
func (q *Queue) Fake(r Recorder) bool {
	return q.shared.fake.Set(r)
}

// Pushed describes a dispatched job captured by a [Recorder].
type Pushed struct {
	// ID is the [JobID] assigned when the job was dispatched.
	ID JobID
	// Job is the decoded job value as a worker would receive it, with model
	// relationships stripped.
	Job any
	// Connection is the target connection name resolved for the dispatch.
	Connection string
	// Queue is the target queue name resolved for the dispatch.
	Queue string
	// Delay is the dispatch delay computed when the job was pushed.
	Delay time.Duration
	// Chain holds any jobs chained after this one in execution order. A batch
	// step in the chain is represented as a [Batched].
	Chain []any
	// Batch is the [BatchID] the job belongs to, or empty if none.
	Batch BatchID
}

// Batched describes a dispatched batch captured by a [Recorder].
type Batched struct {
	// ID is the [BatchID] assigned to the batch.
	ID BatchID
	// Name is the optional display name set with [PendingBatch.Name].
	Name string
	// Jobs holds the batch's jobs as a worker would receive them. A chain
	// member is represented as a []any of its jobs in order.
	Jobs []any
	// Then, Catch, and Finally hold the callback values registered on the
	// batch.
	Then, Catch, Finally []any
	// AllowFailures reports whether [PendingBatch.AllowFailures] was set.
	AllowFailures bool
	// Connection and Queue are the routing overrides set on the batch.
	Connection, Queue string
}

// recorded hands the job to the fake, and reports whether the fake took
// it.
func (q *Queue) recorded(out routed, delay time.Duration) bool {
	fake, ok := q.shared.fake.Get()
	if !ok || !fake.Records(out.value) {
		return false
	}
	p := out.p
	job, err := q.readBack(p.Job, p.Data, out.value)
	if err != nil {
		panic(err)
	}
	fake.Record(Pushed{
		ID:         p.ID,
		Job:        job,
		Connection: out.connection,
		Queue:      out.queue,
		Delay:      delay,
		Chain:      q.readBackChain(p.Chain),
		Batch:      p.Batch,
	})

	return true
}

func (q *Queue) readBackChain(c chain) []any {
	jobs := make([]any, 0, len(c.Jobs))
	for _, l := range c.Jobs {
		if l.Batch != nil {
			spec := *l.Batch
			spec.Connection = cmp.Or(spec.Connection, c.Connection)
			spec.Queue = cmp.Or(spec.Queue, c.Queue)
			jobs = append(jobs, q.batched(&spec))
			continue
		}
		job, err := q.readBack(l.Job.Job, l.Job.Data, l.Job.value)
		if err != nil {
			panic(err)
		}
		jobs = append(jobs, job)
	}

	return jobs
}

func (q *Queue) batched(spec *batchSpec) Batched {
	values := func(callbacks []encoded) []any {
		out := make([]any, len(callbacks))
		for i, c := range callbacks {
			out[i] = c.value
		}

		return out
	}
	b := Batched{
		ID:            spec.ID,
		Name:          spec.Name,
		Then:          values(spec.Options.Then),
		Catch:         values(spec.Options.Catch),
		Finally:       values(spec.Options.Finally),
		AllowFailures: spec.Options.AllowFailures,
		Connection:    spec.Connection,
		Queue:         spec.Queue,
	}
	for _, member := range spec.Jobs {
		jobs := q.readBackChain(member)
		if len(jobs) == 1 {
			b.Jobs = append(b.Jobs, jobs[0])
		} else {
			b.Jobs = append(b.Jobs, jobs)
		}
	}

	return b
}
