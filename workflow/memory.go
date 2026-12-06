package workflow

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"
)

// MemoryStore is an in-memory [Store] intended for tests and local
// development. All runs are lost when the process exits, so use
// [DatabaseStore] in production. Its methods are safe for concurrent use.
type MemoryStore struct {
	mu sync.Mutex
	// runs are by ID, and order lists them oldest first, since IDs sort by
	// time.
	runs  map[RunID]*kept
	order []RunID
	// owners are the run that owns each token, with the number of the
	// value it waits for now, or 0 when it doesn't wait.
	owners map[string]owner
	// values are the values each run keeps for each of its tokens, in the
	// order they arrived.
	values map[keptKey][]string
	// unique are the keys that unfinished runs hold.
	unique map[string]RunID
}

type kept struct {
	run          RunRecord
	entries      []Entry
	leasedUntil  time.Time
	lease        Lease
	nextLease    uint64
	uniqueHolder string
}

type owner struct {
	run    RunID
	number int
}

type keptKey struct {
	run   RunID
	token string
}

// NewMemoryStore constructs an empty [MemoryStore].
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		runs:   map[RunID]*kept{},
		owners: map[string]owner{},
		values: map[keptKey][]string{},
		unique: map[string]RunID{},
	}
}

func (k *kept) leased() bool {
	return k.leasedUntil.After(time.Now())
}

func (s *MemoryStore) holding(id RunID, lease Lease) *kept {
	if k := s.runs[id]; k != nil && k.run.Status == Running && k.lease == lease {
		return k
	}

	return nil
}

// otherOwner returns the run other than id that owns token.
func (s *MemoryStore) otherOwner(token string, id RunID) (RunID, bool) {
	o, ok := s.owners[token]
	if !ok || o.run == id {
		return "", false
	}

	return o.run, true
}

func (s *MemoryStore) releaseTokens(id RunID) {
	maps.DeleteFunc(s.owners, func(_ string, o owner) bool { return o.run == id })
}

func (s *MemoryStore) forgetValues(id RunID) {
	maps.DeleteFunc(s.values, func(k keptKey, _ []string) bool { return k.run == id })
}

// finish gives up the run's unique key and tokens, and forgets its data and
// values as the way it finished requires.
func (s *MemoryStore) finish(id RunID) {
	k := s.runs[id]
	if k.uniqueHolder != "" {
		delete(s.unique, k.uniqueHolder)
		k.uniqueHolder = ""
	}
	if k.run.Purge {
		for i := range k.entries {
			k.entries[i].Output, k.entries[i].Error = "", ""
		}
	}
	s.releaseTokens(id)
	if k.run.Status != Failed || k.run.Purge {
		s.forgetValues(id)
	}
}

func clone(record RunRecord) RunRecord {
	record.Attributes = maps.Clone(record.Attributes)
	if record.Attributes == nil {
		record.Attributes = map[string]string{}
	}

	return record
}

// Create implements [Store.Create].
func (s *MemoryStore) Create(_ context.Context, run NewRun) (RunID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if run.Unique != "" {
		if existing, ok := s.unique[run.Unique]; ok {
			return existing, nil
		}
	}
	for _, token := range run.Tokens {
		if o, ok := s.otherOwner(token, run.ID); ok {
			return "", &TokenOwnedError{Token: token, Owner: o}
		}
	}
	if run.Unique != "" {
		s.unique[run.Unique] = run.ID
	}
	for _, token := range run.Tokens {
		s.owners[token] = owner{run: run.ID}
	}
	s.runs[run.ID] = &kept{run: clone(NewRecord(run)), uniqueHolder: run.Unique}
	s.order = append(s.order, run.ID)
	slices.Sort(s.order)

	return "", nil
}

// Claim implements [Store.Claim].
func (s *MemoryStore) Claim(_ context.Context, id RunID, lease time.Duration) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.runs[id]
	if k == nil || k.run.Status.Ended() {
		return Claim{State: Ended}, nil
	}
	if k.leased() {
		return Claim{State: Held}, nil
	}
	k.run.Status = Running
	k.leasedUntil = time.Now().Add(lease)
	k.nextLease++
	k.lease = Lease(strconv.FormatUint(k.nextLease, 10))

	return Claim{State: Claimed, Run: clone(k.run), Entries: slices.Clone(k.entries), Lease: k.lease}, nil
}

// Record implements [Store.Record].
func (s *MemoryStore) Record(_ context.Context, id RunID, lease Lease, entry Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.holding(id, lease)
	if k == nil {
		return ErrLeaseLost
	}
	i := slices.IndexFunc(k.entries, func(e Entry) bool { return e.Kind == entry.Kind && e.Name == entry.Name })
	if i >= 0 {
		k.entries[i] = entry
	} else {
		k.entries = append(k.entries, entry)
	}

	return nil
}

// Wait implements [Store.Wait].
func (s *MemoryStore) Wait(_ context.Context, id RunID, lease Lease, token string, number int) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.holding(id, lease) == nil {
		return "", false, ErrLeaseLost
	}
	if o, ok := s.otherOwner(token, id); ok {
		return "", false, &TokenOwnedError{Token: token, Owner: o}
	}
	values := s.values[keptKey{id, token}]
	if number >= 1 && number <= len(values) {
		s.owners[token] = owner{run: id}
		return values[number-1], true, nil
	}
	s.owners[token] = owner{run: id, number: number}

	return "", false, nil
}

// StopWaiting implements [Store.StopWaiting].
func (s *MemoryStore) StopWaiting(_ context.Context, id RunID, lease Lease, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.holding(id, lease) == nil {
		return ErrLeaseLost
	}
	if o, ok := s.owners[token]; ok && o.run == id {
		s.owners[token] = owner{run: id}
	}

	return nil
}

// Resume implements [Store.Resume].
func (s *MemoryStore) Resume(_ context.Context, token, value string) (RunID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	o, ok := s.owners[token]
	if !ok {
		return "", false, nil
	}
	key := keptKey{o.run, token}
	s.values[key] = append(s.values[key], value)

	return o.run, o.number > 0 && o.number <= len(s.values[key]), nil
}

// Waiting implements [Store.Waiting].
func (s *MemoryStore) Waiting(_ context.Context, token string) (RunID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if o, ok := s.owners[token]; ok && o.number > 0 {
		return o.run, true, nil
	}

	return "", false, nil
}

// SetAttributes implements [Store.SetAttributes].
func (s *MemoryStore) SetAttributes(_ context.Context, id RunID, lease Lease, attributes map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.holding(id, lease)
	if k == nil {
		return ErrLeaseLost
	}
	k.run.Attributes = maps.Clone(attributes)

	return nil
}

// Renew implements [Store.Renew].
func (s *MemoryStore) Renew(_ context.Context, id RunID, lease Lease, duration time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.holding(id, lease)
	if k == nil {
		return ErrLeaseLost
	}
	k.leasedUntil = time.Now().Add(duration)

	return nil
}

// Release implements [Store.Release].
func (s *MemoryStore) Release(_ context.Context, id RunID, lease Lease, outcome Outcome, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.holding(id, lease)
	if k == nil {
		return ErrLeaseLost
	}
	k.run.End(outcome, now)
	k.leasedUntil = time.Time{}
	k.lease = ""
	if k.run.Status.Ended() {
		s.finish(id)
	}

	return nil
}

// Find implements [Store.Find].
func (s *MemoryStore) Find(_ context.Context, id RunID) (RunRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.runs[id]
	if k == nil {
		return RunRecord{}, false, nil
	}

	return clone(k.run), true, nil
}

// Entries implements [Store.Entries].
func (s *MemoryStore) Entries(_ context.Context, id RunID) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if k := s.runs[id]; k != nil {
		return slices.Clone(k.entries), nil
	}

	return nil, nil
}

// List implements [Store.List].
func (s *MemoryStore) List(_ context.Context, filter Filter) ([]RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var runs []RunRecord
	for _, id := range slices.Backward(s.order) {
		if filter.Limit > 0 && len(runs) >= filter.Limit {
			break
		}
		if run := s.runs[id].run; filter.Matches(run) {
			runs = append(runs, clone(run))
		}
	}

	return runs, nil
}

// Cancel implements [Store.Cancel].
func (s *MemoryStore) Cancel(_ context.Context, id RunID, reason string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.runs[id]
	if k == nil || k.run.Status.Ended() {
		return false, nil
	}
	k.run.Cancel(reason, now)
	k.leasedUntil = time.Time{}
	k.lease = ""
	s.finish(id)

	return true, nil
}

// Retry implements [Store.Retry].
func (s *MemoryStore) Retry(_ context.Context, id RunID, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	k := s.runs[id]
	if k == nil || k.run.Status != Failed || k.run.Purge {
		return false, nil
	}
	k.run.Status, k.run.Error, k.run.WakeAt, k.run.FinishedAt = Pending, "", now, time.Time{}
	k.entries = slices.DeleteFunc(k.entries, func(e Entry) bool { return e.Status == Failed })

	return true, nil
}

// Overdue implements [Store.Overdue].
func (s *MemoryStore) Overdue(_ context.Context, now time.Time) ([]RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	resumed := map[RunID]bool{}
	for token, o := range s.owners {
		if o.number > 0 && o.number <= len(s.values[keptKey{o.run, token}]) {
			resumed[o.run] = true
		}
	}

	var overdue []RunRecord
	for _, id := range s.order {
		k := s.runs[id]
		due := !k.run.WakeAt.IsZero() && !k.run.WakeAt.After(now)
		switch k.run.Status {
		case Pending:
		case Waiting:
			due = due || resumed[id]
		case Running:
			due = !k.leased()
		default:
			due = false
		}
		if due {
			overdue = append(overdue, clone(k.run))
		}
	}

	return overdue, nil
}

// Prune implements [Store.Prune].
func (s *MemoryStore) Prune(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var deleted int64
	s.order = slices.DeleteFunc(s.order, func(id RunID) bool {
		run := s.runs[id].run
		if !run.Status.Ended() || run.FinishedAt.IsZero() || !run.FinishedAt.Before(before) {
			return false
		}
		delete(s.runs, id)
		s.releaseTokens(id)
		s.forgetValues(id)
		deleted++

		return true
	})

	return deleted, nil
}
