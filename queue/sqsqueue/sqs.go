// Package sqsqueue provides [queue.Driver] implementations for Amazon SQS
// ([Driver]) and Laravel Cloud managed queues ([CloudDriver]).
//
// Applications configure an sqs connection in config.Queue.Connections, and
// Laravel Cloud automatically wires a cloud connection. To construct a driver
// directly:
//
//	driver := sqsqueue.New(cfg.Queue.SQS, sqsqueue.Options{Cache: appCache})
//
// SQS tracks each job's attempt count through ApproximateReceiveCount, which
// is approximate, so a job may occasionally run one more or one fewer time
// than its configured Tries. Releasing a job updates its message visibility
// timeout (up to SQS's 12-hour limit from initial receipt) so the job keeps
// its attempt count and queue position. Because SQS delays a message for at
// most 15 minutes, longer delays are wrapped in an envelope recording the
// target availability time and re-sent in hops of up to 15 minutes.
//
// A FIFO queue (whose name ends in .fifo) executes jobs within each message
// group sequentially in dispatch order. Because SQS FIFO queues do not support
// per-message delays and a delayed job would block its group, pushing a
// delayed job to a FIFO queue returns an error.
//
// SQS limits message bodies to 1 MiB. When overflow is enabled in
// [config.SQS], larger payloads are stored in [Options.Cache] for 14 days and
// the SQS message carries only the cache key.
package sqsqueue

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/internal/aws"
	"go.laravel.com/queue"
)

const (
	// maxDelay is the longest SQS delays a message.
	maxDelay = 15 * time.Minute
	// maxVisibility is the longest SQS hides a received message, counted
	// from when it was received.
	maxVisibility = 12 * time.Hour
	// maxMessage is the largest message body SQS accepts, in bytes.
	maxMessage = 1024 * 1024
	// maxBatch is the most messages SQS takes in one batch.
	maxBatch = 10

	overflowPrefix = "laravel:sqs-payloads:"
	overflowTTL    = 14 * 24 * time.Hour
)

// Options provides runtime dependencies for [New] and [NewCloud].
type Options struct {
	// Cache stores payloads that exceed SQS's 1 MiB limit when overflow is
	// enabled. Use a cache store shared by all web and worker processes.
	Cache *cache.Cache
	// Logger receives driver warnings. If nil, [New] uses [slog.Default].
	Logger *slog.Logger
	// Client executes HTTP requests to SQS. If nil, [New] uses
	// [http.DefaultClient].
	Client *http.Client
}

// Driver is an Amazon SQS-backed [queue.Driver], [queue.BulkPusher], and
// [queue.Sizer]. Queues must already exist in AWS before pushing or reserving
// jobs.
type Driver struct {
	cfg         config.SQS
	endpoint    string
	region      func() string
	credentials aws.Provider
	options     Options

	mu   sync.Mutex
	urls map[string]string
}

// New returns a [*Driver] configured from cfg and options. When
// cfg.Credentials omits static keys, requests are signed with the default AWS
// credential chain, such as an IAM task or instance role.
func New(cfg config.SQS, options Options) *Driver {
	options.Logger = cmp.Or(options.Logger, slog.Default())
	options.Client = cmp.Or(options.Client, http.DefaultClient)

	return &Driver{
		cfg:         cfg,
		endpoint:    strings.TrimRight(cfg.Endpoint, "/"),
		region:      aws.Region(cfg.Region, cfg.Endpoint),
		credentials: aws.CredentialsFor(cfg.Credentials),
		options:     options,
		urls:        map[string]string{},
	}
}

// Push sends payload to queue in SQS so it becomes available after delay. It
// returns an error if delay is positive on a FIFO queue or if payload exceeds
// 1 MiB without overflow enabled.
func (d *Driver) Push(ctx context.Context, queue string, payload []byte, delay time.Duration) error {
	url, err := d.url(ctx, queue)
	if err != nil {
		return err
	}
	e, dedup := grouped(payload)

	return d.send(ctx, url, e, delay, dedup)
}

// PushBulk sends payloads to queue in order using SQS SendMessageBatch
// requests of up to 10 messages and 1 MiB each. It stops and returns an error
// at the first batch that SQS does not accept in full so no later job is sent
// ahead of a failed one.
func (d *Driver) PushBulk(ctx context.Context, queue string, payloads [][]byte) error {
	url, err := d.url(ctx, queue)
	if err != nil {
		return err
	}
	messages := make([]message, len(payloads))
	for i, payload := range payloads {
		e, dedup := grouped(payload)
		if messages[i], err = d.message(ctx, url, e, 0, dedup); err != nil {
			return err
		}
	}

	for len(messages) > 0 {
		var entries []map[string]any
		size := 0
		for len(messages) > 0 && len(entries) < maxBatch && (len(entries) == 0 || size+len(messages[0].body) <= maxMessage) {
			m := messages[0]
			messages = messages[1:]
			size += len(m.body)
			entries = append(entries, m.fields(map[string]any{"Id": strconv.Itoa(len(entries))}))
		}
		var sent struct {
			Failed []struct{ Code, Message string } `json:"Failed"`
		}
		if err := d.call(ctx, "SendMessageBatch", map[string]any{"QueueUrl": url, "Entries": entries}, &sent); err != nil {
			return failure("send jobs to", url, err)
		}
		if len(sent.Failed) > 0 {
			return fmt.Errorf("sqsqueue: SQS refused %d of the jobs sent to the queue %s: %s %s", len(sent.Failed), url, sent.Failed[0].Code, sent.Failed[0].Message)
		}
	}

	return nil
}

// Reserve receives the next available message from the first non-empty queue
// in queues, re-enqueuing any multi-hop delayed messages that are not yet due.
// It returns nil with a nil error when no message is available.
func (d *Driver) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	for _, name := range queues {
		job, err := d.receive(ctx, name)
		if job != nil || err != nil {
			return job, err
		}
	}

	return nil, nil
}

// Clear purges all messages from queue using SQS PurgeQueue (which AWS limits
// to once per 60 seconds) and returns the approximate number of jobs reported
// before purging.
func (d *Driver) Clear(ctx context.Context, queue string) (int64, error) {
	sizes, err := d.Sizes(ctx, queue)
	if err != nil {
		return 0, err
	}
	url, err := d.url(ctx, queue)
	if err != nil {
		return 0, err
	}
	if err := d.call(ctx, "PurgeQueue", map[string]any{"QueueUrl": url}, nil); err != nil {
		return 0, failure("purge", url, err)
	}

	return sizes.Total(), nil
}

// Sizes returns SQS's approximate pending, delayed, and reserved message
// counts for name. OldestPending is always the zero [time.Time] because SQS
// does not expose the oldest message's dispatch time in queue attributes.
func (d *Driver) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	url, err := d.url(ctx, name)
	if err != nil {
		return queue.Sizes{}, err
	}
	var got struct {
		Attributes map[string]string `json:"Attributes"`
	}
	in := map[string]any{"QueueUrl": url, "AttributeNames": []string{"ApproximateNumberOfMessages", "ApproximateNumberOfMessagesDelayed", "ApproximateNumberOfMessagesNotVisible"}}
	if err := d.call(ctx, "GetQueueAttributes", in, &got); err != nil {
		return queue.Sizes{}, failure("count the jobs on", url, err)
	}
	count := func(name string) int64 {
		n, _ := strconv.ParseInt(got.Attributes[name], 10, 64)
		return n
	}

	return queue.Sizes{
		Pending:  count("ApproximateNumberOfMessages"),
		Delayed:  count("ApproximateNumberOfMessagesDelayed"),
		Reserved: count("ApproximateNumberOfMessagesNotVisible"),
	}, nil
}

// url returns the queue's URL: the name when it is one, the prefix, the
// name, and the suffix, or the URL SQS has for the name.
func (d *Driver) url(ctx context.Context, queue string) (string, error) {
	if strings.HasPrefix(queue, "https://") || strings.HasPrefix(queue, "http://") {
		return queue, nil
	}
	name := queue + d.cfg.Suffix
	if base, ok := strings.CutSuffix(queue, ".fifo"); ok {
		name = base + d.cfg.Suffix + ".fifo"
	}
	if prefix := strings.TrimRight(d.cfg.Prefix, "/"); prefix != "" {
		return prefix + "/" + name, nil
	}

	d.mu.Lock()
	url, ok := d.urls[name]
	d.mu.Unlock()
	if ok {
		return url, nil
	}
	var got struct {
		QueueURL string `json:"QueueUrl"`
	}
	if err := d.call(ctx, "GetQueueUrl", map[string]any{"QueueName": name}, &got); err != nil {
		return "", failure("find the URL of", name, err)
	}
	d.mu.Lock()
	d.urls[name] = got.QueueURL
	d.mu.Unlock()

	return got.QueueURL, nil
}

// send sends a job's envelope to the queue at url, available after delay.
func (d *Driver) send(ctx context.Context, url string, e envelope, delay time.Duration, dedup string) error {
	m, err := d.message(ctx, url, e, delay, dedup)
	if err != nil {
		return err
	}
	if err := d.call(ctx, "SendMessage", m.fields(map[string]any{"QueueUrl": url}), nil); err != nil {
		return failure("send a job to", url, err)
	}

	return nil
}

// A message is an envelope ready to send.
type message struct {
	body         string
	delaySeconds int64
	group, dedup string
}

func (m message) fields(fields map[string]any) map[string]any {
	fields["MessageBody"] = m.body
	if m.delaySeconds > 0 {
		fields["DelaySeconds"] = m.delaySeconds
	}
	if m.group != "" {
		fields["MessageGroupId"] = m.group
	}
	if m.dedup != "" {
		fields["MessageDeduplicationId"] = m.dedup
	}

	return fields
}

func (d *Driver) message(ctx context.Context, url string, e envelope, delay time.Duration, dedup string) (message, error) {
	fifo := strings.HasSuffix(url, ".fifo")
	secs := seconds(delay)
	if fifo && secs > 0 {
		return message{}, fmt.Errorf("sqsqueue: the SQS FIFO queue %s can't delay jobs, since a delayed job would hold up every job behind it in its group: dispatch delayed jobs to a standard queue", url)
	}
	if secs > seconds(maxDelay) && e.AvailableAt == 0 {
		e.AvailableAt = availableAt(time.Now(), delay)
	}
	body, err := json.Marshal(e)
	if err != nil {
		return message{}, err
	}
	if len(body) > maxMessage || d.cfg.OverflowAlways {
		if body, err = d.overflow(ctx, e, len(body)); err != nil {
			return message{}, err
		}
	}

	m := message{body: string(body), delaySeconds: min(secs, seconds(maxDelay)), group: e.Group}
	if fifo {
		m.group = cmp.Or(m.group, url[strings.LastIndex(url, "/")+1:])
		m.dedup = cmp.Or(dedup, rand.Text())
	}

	return m, nil
}

// overflow puts the envelope's payload in the cache, and returns the
// envelope that holds its key.
func (d *Driver) overflow(ctx context.Context, e envelope, size int) ([]byte, error) {
	if e.Cached {
		return json.Marshal(e)
	}
	if !d.cfg.Overflow && !d.cfg.OverflowAlways {
		return nil, fmt.Errorf("sqsqueue: the job is %d bytes, more than an SQS message holds: set SQS_OVERFLOW_ENABLED=true to keep large payloads in the cache", size)
	}
	if d.options.Cache == nil {
		return nil, errors.New("sqsqueue: the job is too large for SQS, and the driver has no cache to keep it in")
	}
	key := overflowPrefix + rand.Text()
	if err := d.options.Cache.Put(ctx, key, *e.Payload, overflowTTL); err != nil {
		return nil, err
	}
	e.Payload, e.Cached = &key, true

	return json.Marshal(e)
}

// opened is a received message: a job that's due, or an envelope whose
// delay hasn't ended, which goes back for wait.
type opened struct {
	payload  []byte
	attempts int

	early *envelope
	wait  time.Duration
}

func (d *Driver) open(ctx context.Context, body string, received int) (opened, error) {
	e := read(body)
	if wait := remainingWait(time.Now(), e.AvailableAt); wait > 0 {
		return opened{early: &e, wait: wait}, nil
	}
	payload := *e.Payload
	if e.Cached {
		if d.options.Cache == nil {
			return opened{}, errors.New("sqsqueue: the job's payload is in the cache, and the driver has no cache")
		}
		cached, ok, err := d.options.Cache.Get[string](ctx, payload)
		if err != nil {
			return opened{}, err
		}
		if !ok {
			d.options.Logger.WarnContext(ctx, "a queued job's payload is missing from the cache", "key", payload)
		}
		payload = cached
	}

	return opened{payload: []byte(payload), attempts: max(received, 1)}, nil
}

type receivedMessage struct {
	MessageID     string            `json:"MessageId"`
	ReceiptHandle string            `json:"ReceiptHandle"`
	Body          string            `json:"Body"`
	Attributes    map[string]string `json:"Attributes"`
}

func (d *Driver) receive(ctx context.Context, name string) (*job, error) {
	url, err := d.url(ctx, name)
	if err != nil {
		return nil, err
	}
	for {
		var got struct {
			Messages []receivedMessage `json:"Messages"`
		}
		in := map[string]any{
			"QueueUrl": url, "MaxNumberOfMessages": 1, "VisibilityTimeout": int64(queue.Lease / time.Second),
			"MessageSystemAttributeNames": []string{"ApproximateReceiveCount"}, "AttributeNames": []string{"ApproximateReceiveCount"},
		}
		if err := d.call(ctx, "ReceiveMessage", in, &got); err != nil {
			return nil, failure("receive a job from", url, err)
		}
		if len(got.Messages) == 0 {
			return nil, nil
		}
		m := got.Messages[0]
		// SQS has counted the receive, so the worker stopping doesn't drop
		// the message here, and a hop doesn't send a copy and keep it.
		held := context.WithoutCancel(ctx)
		received, _ := strconv.Atoi(m.Attributes["ApproximateReceiveCount"])
		o, err := d.open(held, m.Body, received)
		if err != nil {
			return nil, err
		}
		if o.early == nil {
			return &job{driver: d, url: url, receipt: m.ReceiptHandle, queue: name, payload: o.payload, attempts: o.attempts, received: time.Now()}, nil
		}
		if err := d.send(held, url, *o.early, o.wait, ""); err != nil {
			return nil, err
		}
		if _, err := d.remove(held, url, m.ReceiptHandle); err != nil {
			return nil, err
		}
	}
}

// hide hides the message for secs, and reports whether the receipt was
// still the worker's.
func (d *Driver) hide(ctx context.Context, url, receipt string, secs int64) (bool, error) {
	err := d.call(ctx, "ChangeMessageVisibility", map[string]any{"QueueUrl": url, "ReceiptHandle": receipt, "VisibilityTimeout": secs}, nil)

	return settled(err, "change a job's visibility on", url)
}

func (d *Driver) remove(ctx context.Context, url, receipt string) (bool, error) {
	err := d.call(ctx, "DeleteMessage", map[string]any{"QueueUrl": url, "ReceiptHandle": receipt}, nil)

	return settled(err, "delete a job from", url)
}

// settled reports whether the call that settled a received message found
// its receipt still the worker's, as it was unless SQS says it was lost.
func settled(err error, action, url string) (bool, error) {
	switch {
	case lost(err):
		return false, nil
	case err != nil:
		return false, failure(action, url, err)
	}

	return true, nil
}

// releasedFor is how long to hide a released message, in whole seconds:
// its delay, up to the end of the 12 hours SQS lets a message stay hidden
// after it was received, held ago.
func (d *Driver) releasedFor(ctx context.Context, delay, held time.Duration) int64 {
	// A second more than held covers the time the receipt took to arrive.
	left := max(seconds(maxVisibility)-seconds(held)-1, 0)
	secs := seconds(delay)
	if secs > left {
		d.options.Logger.WarnContext(ctx, "SQS hides a released job for at most 12 hours after it was received, so it's available sooner than its delay", "seconds", secs)
	}

	return min(secs, left)
}

type job struct {
	driver   *Driver
	url      string
	receipt  string
	queue    string
	payload  []byte
	attempts int
	received time.Time
}

func (j *job) Queue() string   { return j.queue }
func (j *job) Payload() []byte { return j.payload }
func (j *job) Attempts() int   { return j.attempts }

func (j *job) Renew(ctx context.Context) (bool, error) {
	return j.driver.hide(ctx, j.url, j.receipt, int64(queue.Lease/time.Second))
}

func (j *job) Delete(ctx context.Context) (bool, error) {
	return j.driver.remove(ctx, j.url, j.receipt)
}

// Release hides the message for the delay, so the job keeps its place,
// and a FIFO queue's group waits for it.
func (j *job) Release(ctx context.Context, delay time.Duration) (bool, error) {
	return j.driver.hide(ctx, j.url, j.receipt, j.driver.releasedFor(ctx, delay, time.Since(j.received)))
}

// An envelope wraps a job's payload in an SQS message.
type envelope struct {
	// Payload is the job's payload, or its key in the cache when Cached.
	Payload     *string `json:"payload"`
	Cached      bool    `json:"cached,omitzero"`
	Group       string  `json:"group,omitzero"`
	AvailableAt int64   `json:"available_at,omitzero"`
}

// grouped wraps payload, with the message group and deduplication ID its
// dispatch gave it.
func grouped(payload []byte) (envelope, string) {
	var grouping struct {
		Group           string `json:"group"`
		DeduplicationID string `json:"deduplication_id"`
	}
	_ = json.Unmarshal(payload, &grouping)
	body := string(payload)

	return envelope{Payload: &body, Group: grouping.Group}, grouping.DeduplicationID
}

// read reads a message's body. A body that isn't an envelope, such as one
// another application sent, is a payload.
func read(body string) envelope {
	var e envelope
	if json.Unmarshal([]byte(body), &e) != nil || e.Payload == nil {
		return envelope{Payload: &body}
	}

	return e
}

// seconds rounds d up to whole seconds, so a job never runs early.
func seconds(d time.Duration) int64 {
	return int64((max(d, 0) + time.Second - 1) / time.Second)
}

// availableAt rounds now.Add(delay) up to whole Unix seconds so multi-hop
// delays never become available early.
func availableAt(now time.Time, delay time.Duration) int64 {
	due := now.Add(delay)
	if due.Nanosecond() > 0 {
		return due.Unix() + 1
	}

	return due.Unix()
}

func remainingWait(now time.Time, available int64) time.Duration {
	if available <= 0 {
		return 0
	}

	return max(time.Unix(available, 0).Sub(now), 0)
}

// An apiError is an error SQS answered with.
type apiError struct {
	status        int
	code, message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s (HTTP %d): %s", e.code, e.status, e.message)
}

// call sends one request of SQS's JSON protocol, and decodes the answer
// into out.
func (d *Driver) call(ctx context.Context, action string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	region := d.region()
	endpoint := cmp.Or(d.endpoint, "https://sqs."+region+".amazonaws.com")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "AmazonSQS."+action)
	if err := (aws.Signer{Credentials: d.credentials, Region: region, Service: "sqs"}).Sign(ctx, req, aws.PayloadHash(body)); err != nil {
		return fmt.Errorf("sqsqueue: couldn't sign the request: %w", err)
	}
	res, err := d.options.Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		var failed struct {
			Type     string `json:"__type"`
			Message  string `json:"message"`
			Message2 string `json:"Message"`
		}
		_ = json.Unmarshal(answer, &failed)
		queryCode, _, _ := strings.Cut(res.Header.Get("X-Amzn-Query-Error"), ";")
		code := cmp.Or(failed.Type, queryCode)

		return &apiError{status: res.StatusCode, code: code[strings.LastIndex(code, "#")+1:], message: cmp.Or(failed.Message, failed.Message2, strings.TrimSpace(string(answer)))}
	}
	if out == nil {
		return nil
	}

	return json.Unmarshal(answer, out)
}

// lost reports whether SQS rejected a receipt because the message's
// reservation lapsed or it was deleted.
func lost(err error) bool {
	api, ok := errors.AsType[*apiError](err)
	if !ok {
		return false
	}
	switch api.code {
	case "ReceiptHandleIsInvalid", "MessageNotInflight", "AWS.SimpleQueueService.MessageNotInflight":
		return true
	case "InvalidParameterValue":
		return strings.Contains(api.message, "ReceiptHandle")
	}

	return false
}

func failure(action, queue string, err error) error {
	if api, ok := errors.AsType[*apiError](err); ok && (api.code == "QueueDoesNotExist" || api.code == "AWS.SimpleQueueService.NonExistentQueue") {
		return fmt.Errorf("sqsqueue: the SQS queue %s doesn't exist", queue)
	}

	return fmt.Errorf("sqsqueue: couldn't %s the SQS queue %s: %w", action, queue, err)
}
