// Package redisqueue provides a Redis-backed [queue.Driver],
// [queue.BulkPusher], and [queue.Sizer] using [github.com/redis/go-redis/v9].
//
// Applications automatically receive a [*Driver] for every connection in
// config.Queue.Connections whose Driver is "redis". To construct one directly:
//
//	driver := redisqueue.New(client, 5*time.Second)
//
// Each queue stores its data under keys that share the queue name as a hash
// tag so Redis Cluster keeps all keys for a queue on the same slot:
//
//	queues:{name}           list of available job IDs in FIFO order
//	queues:{name}:delayed   sorted set of delayed job IDs scored by due time
//	queues:{name}:reserved  sorted set of reserved job IDs scored by lease expiry
//	queues:{name}:payloads  hash mapping job ID to raw payload
//	queues:{name}:attempts  hash mapping job ID to reservation count
//	queues:{name}:notify    list of notification tokens for blocking workers
package redisqueue

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"go.laravel.com/internal/scope"
	"go.laravel.com/queue"
)

// bulkJobs is how many jobs one script stores.
const bulkJobs = 1000

// blockSlack is how long past its timeout a worker waits for Redis to
// answer a blocking pop, before it reports the server unresponsive.
const blockSlack = 5 * time.Second

const keys = `
local available, delayed, reserved = KEYS[1], KEYS[2], KEYS[3]
local payloads, attempts, notify = KEYS[4], KEYS[5], KEYS[6]
`

var push = script(`
redis.call('hset', payloads, ARGV[1], ARGV[2])
if ARGV[3] then
	redis.call('zadd', delayed, ARGV[3], ARGV[1])
else
	redis.call('rpush', available, ARGV[1])
	redis.call('rpush', notify, 1)
end
`)

var bulk = script(`
for i = 1, #ARGV, 2 do
	redis.call('hset', payloads, ARGV[i], ARGV[i + 1])
	redis.call('rpush', available, ARGV[i])
	redis.call('rpush', notify, 1)
end
`)

var sizes = script(`
local due = redis.call('zcount', delayed, '-inf', ARGV[1])
local lapsed = redis.call('zcount', reserved, '-inf', ARGV[1])
local first = redis.call('lindex', available, 0)
return {
	redis.call('llen', available) + due + lapsed,
	redis.call('zcard', delayed) - due,
	redis.call('zcard', reserved) - lapsed,
	first and redis.call('hget', payloads, first) or false,
}
`)

// reserve moves the jobs that came due onto the list, a hundred at a time
// so that a large delayed dispatch coming due doesn't block the server.
// It takes a job whose reservation lapsed before an available one.
var reserve = script(`
local due = redis.call('zrangebyscore', delayed, '-inf', ARGV[1], 'limit', 0, 100)
if #due > 0 then
	redis.call('zremrangebyrank', delayed, 0, #due - 1)
	for _, id in ipairs(due) do
		redis.call('rpush', available, id)
		redis.call('rpush', notify, 1)
	end
end

local id = redis.call('zrangebyscore', reserved, '-inf', ARGV[1], 'limit', 0, 1)[1]
if not id then
	id = redis.call('lpop', available)
	if not id then
		redis.call('del', notify)
		return false
	end
	if ARGV[3] ~= '1' then
		redis.call('lpop', notify)
	end
end

redis.call('zadd', reserved, ARGV[2], id)
return {id, redis.call('hincrby', attempts, id, 1), redis.call('hget', payloads, id)}
`)

// owned stops a script unless the job is still reserved with the
// attempts the worker read, so a worker whose reservation lapsed and was
// taken leaves the job alone.
const owned = `
if redis.call('hget', attempts, ARGV[1]) ~= ARGV[2] or not redis.call('zscore', reserved, ARGV[1]) then
	return 0
end
`

var renew = script(owned + `
redis.call('zadd', reserved, ARGV[3], ARGV[1])
return 1
`)

var remove = script(owned + `
redis.call('zrem', reserved, ARGV[1])
redis.call('hdel', payloads, ARGV[1])
redis.call('hdel', attempts, ARGV[1])
return 1
`)

var release = script(owned + `
redis.call('zrem', reserved, ARGV[1])
if ARGV[3] then
	redis.call('zadd', delayed, ARGV[3], ARGV[1])
else
	redis.call('rpush', available, ARGV[1])
	redis.call('rpush', notify, 1)
end
return 1
`)

var clear = script(`
local count = redis.call('llen', available) + redis.call('zcard', delayed) + redis.call('zcard', reserved)
redis.call('del', available, delayed, reserved, payloads, attempts, notify)
return count
`)

func script(body string) *redis.Script {
	return redis.NewScript(keys + body)
}

// Driver is a Redis-backed [queue.Driver], [queue.BulkPusher], and
// [queue.Sizer]. Multiple workers can share a queue safely, and Lua scripts
// guarantee that each job is reserved by only one worker at a time.
type Driver struct {
	client   redis.UniversalClient
	blockFor time.Duration
}

// New returns a [*Driver] backed by client. The caller remains responsible for
// closing client.
//
// When blockFor is positive, [Driver.Reserve] blocks on Redis for up to
// blockFor (in whole seconds) when no job is immediately available, waking as
// soon as a job is pushed. Enable ContextTimeoutEnabled on client so stopping
// a worker cancels a blocking wait promptly. Redis Cluster clients are
// supported when each blocking worker polls a single queue, because a queue's
// keys share one hash slot.
func New(client redis.UniversalClient, blockFor time.Duration) *Driver {
	return &Driver{client: client, blockFor: blockFor}
}

// Push stores payload on queue in Redis so it becomes available after delay.
func (d *Driver) Push(ctx context.Context, queue string, payload []byte, delay time.Duration) error {
	args := []any{rand.Text(), payload}
	if delay > 0 {
		args = append(args, unixMilli(ctx, delay))
	}

	return ran(push.Run(ctx, d.client, keysOf(queue), args...))
}

// PushBulk stores payloads on queue in batches so they are immediately
// available to workers.
func (d *Driver) PushBulk(ctx context.Context, queue string, payloads [][]byte) error {
	for chunk := range slices.Chunk(payloads, bulkJobs) {
		args := make([]any, 0, 2*len(chunk))
		for _, payload := range chunk {
			args = append(args, rand.Text(), payload)
		}
		if err := ran(bulk.Run(ctx, d.client, keysOf(queue), args...)); err != nil {
			return err
		}
	}

	return nil
}

// Reserve claims the next available job from the first non-empty queue in
// queues, migrating due delayed jobs and expired reservations first. If no job
// is available and blockFor is positive, Reserve blocks on the queues' notify
// lists until a job arrives, blockFor elapses, or ctx is canceled.
func (d *Driver) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	if len(queues) == 0 {
		return nil, nil
	}
	job, err := d.take(ctx, queues, "")
	if job != nil || err != nil || d.blockFor <= 0 {
		return job, err
	}

	notify, err := d.wait(ctx, queues)
	if notify == "" || err != nil {
		return nil, err
	}

	return d.take(ctx, queues, notify)
}

func (d *Driver) take(ctx context.Context, queues []string, waited string) (queue.Reserved, error) {
	for _, name := range queues {
		popped := 0
		if key(name, ":notify") == waited {
			popped = 1
		}
		reserved, err := reserve.Run(ctx, d.client, keysOf(name), unixMilli(ctx, 0), unixMilli(ctx, queue.Lease), popped).Slice()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return nil, err
		}

		id, _ := reserved[0].(string)
		attempts, _ := reserved[1].(int64)
		payload, _ := reserved[2].(string)

		return &job{driver: d, queue: name, id: id, attempts: int(attempts), payload: []byte(payload)}, nil
	}

	return nil, nil
}

// wait blocks on the queues' notify lists for up to blockFor, and returns
// the list it popped a token from, or "" when no job was pushed in time.
func (d *Driver) wait(ctx context.Context, queues []string) (string, error) {
	notify := make([]string, len(queues))
	for i, name := range queues {
		notify[i] = key(name, ":notify")
	}

	waiting, cancel := context.WithTimeout(ctx, d.blockFor+blockSlack)
	defer cancel()
	popped, err := d.client.BLPop(waiting, d.blockFor, notify...).Result()
	switch {
	case errors.Is(err, redis.Nil):
		return "", nil
	case err != nil && ctx.Err() == nil && waiting.Err() != nil:
		return "", fmt.Errorf("redisqueue: Redis didn't answer BLPOP within %s: %w", d.blockFor+blockSlack, err)
	case err != nil:
		return "", err
	}

	return popped[0], nil
}

// Clear deletes all Redis keys for queue and returns the number of jobs that
// were pending, delayed, or reserved.
func (d *Driver) Clear(ctx context.Context, queue string) (int64, error) {
	return clear.Run(ctx, d.client, keysOf(queue)).Int64()
}

// Sizes returns the pending, delayed, and reserved job counts for name, along
// with the dispatch timestamp of the oldest pending job when available.
func (d *Driver) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	counts, err := sizes.Run(ctx, d.client, keysOf(name), unixMilli(ctx, 0)).Slice()
	if err != nil {
		return queue.Sizes{}, err
	}

	pending, _ := counts[0].(int64)
	delayed, _ := counts[1].(int64)
	reserved, _ := counts[2].(int64)
	result := queue.Sizes{Pending: pending, Delayed: delayed, Reserved: reserved}
	if first, ok := counts[3].(string); ok {
		var dispatched struct {
			DispatchedAt int64 `json:"dispatched_at"`
		}
		if json.Unmarshal([]byte(first), &dispatched) == nil && dispatched.DispatchedAt > 0 {
			result.OldestPending = time.Unix(dispatched.DispatchedAt, 0)
		}
	}

	return result, nil
}

type job struct {
	driver   *Driver
	queue    string
	id       string
	attempts int
	payload  []byte
}

func (j *job) Queue() string   { return j.queue }
func (j *job) Payload() []byte { return j.payload }
func (j *job) Attempts() int   { return j.attempts }

func (j *job) Renew(ctx context.Context) (bool, error) {
	return j.run(ctx, renew, unixMilli(ctx, queue.Lease))
}

func (j *job) Delete(ctx context.Context) (bool, error) {
	return j.run(ctx, remove)
}

func (j *job) Release(ctx context.Context, delay time.Duration) (bool, error) {
	if delay > 0 {
		return j.run(ctx, release, unixMilli(ctx, delay))
	}

	return j.run(ctx, release)
}

// run runs one of the scripts that start with owned, and reports whether
// the job was still this worker's.
func (j *job) run(ctx context.Context, s *redis.Script, extra ...any) (bool, error) {
	ran, err := s.Run(ctx, j.driver.client, keysOf(j.queue), append([]any{j.id, j.attempts}, extra...)...).Int()

	return ran == 1, err
}

// ran returns the error of a script that returns nothing, which Redis
// answers with nil.
func ran(cmd *redis.Cmd) error {
	if err := cmd.Err(); !errors.Is(err, redis.Nil) {
		return err
	}

	return nil
}

func keysOf(queue string) []string {
	return []string{key(queue, ""), key(queue, ":delayed"), key(queue, ":reserved"), key(queue, ":payloads"), key(queue, ":attempts"), key(queue, ":notify")}
}

func key(queue, suffix string) string {
	return "queues:{" + queue + "}" + suffix
}

// unixMilli returns the Unix time in milliseconds d from now, rounding
// positive delays up so a job never runs early.
func unixMilli(ctx context.Context, d time.Duration) string {
	now := scope.Now(ctx)
	if d <= 0 {
		return strconv.FormatInt(now.UnixMilli(), 10)
	}
	due := now.Add(d)
	ms := due.UnixMilli()
	if due.Nanosecond()%int(time.Millisecond) != 0 {
		ms++
	}

	return strconv.FormatInt(ms, 10)
}
