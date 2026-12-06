package sqsqueue

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/internal/cloud"
	"go.laravel.com/queue"
)

// CloudDriver is a [queue.Driver], [queue.BulkPusher], and [queue.Sizer] for
// Laravel Cloud managed queues backed by SQS. Single-queue workers pull jobs
// through the Laravel Cloud runtime agent when configured, and multi-queue
// workers poll SQS directly. CloudDriver emits job lifecycle events to Laravel
// Cloud's event socket and sends permanently failed jobs to the Laravel Cloud
// dashboard instead of the application's failed jobs table.
type CloudDriver struct {
	sqs    *Driver
	agent  *agent
	events *events
}

// NewCloud returns a [*CloudDriver] for Laravel Cloud managed queues using the
// SQS settings in sqs, the agent and event socket addresses in cloud, and
// options.
func NewCloud(sqs config.SQS, cloud config.Cloud, options Options) *CloudDriver {
	d := &CloudDriver{sqs: New(sqs, options), events: newEvents(cloud.Events, options)}
	if cloud.Agent != "" {
		d.agent = newAgent(cloud.Agent)
	}

	return d
}

// Push sends payload to queue in SQS and emits a queued event to Laravel
// Cloud.
func (d *CloudDriver) Push(ctx context.Context, queue string, payload []byte, delay time.Duration) error {
	if err := d.sqs.Push(ctx, queue, payload, delay); err != nil {
		return err
	}
	d.queued(ctx, queue)

	return nil
}

// PushBulk sends payloads to queue in SQS and emits a queued event for each
// payload to Laravel Cloud.
func (d *CloudDriver) PushBulk(ctx context.Context, queue string, payloads [][]byte) error {
	if err := d.sqs.PushBulk(ctx, queue, payloads); err != nil {
		return err
	}
	for range payloads {
		d.queued(ctx, queue)
	}

	return nil
}

// Sizes returns approximate message counts for queue from SQS.
func (d *CloudDriver) Sizes(ctx context.Context, queue string) (queue.Sizes, error) {
	return d.sqs.Sizes(ctx, queue)
}

// Clear purges all messages from queue in SQS and returns the approximate
// number of removed jobs.
func (d *CloudDriver) Clear(ctx context.Context, queue string) (int64, error) {
	return d.sqs.Clear(ctx, queue)
}

// Reserve claims the next available job from the Laravel Cloud agent when a
// single queue is polled and the agent is configured, or directly from SQS
// when polling multiple queues. It emits a started event on success.
func (d *CloudDriver) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	j := &cloudJob{driver: d, started: time.Now(), startedAt: timestamp()}
	if d.agent != nil && len(queues) == 1 {
		handed, err := d.next(ctx, queues[0])
		if handed == nil || err != nil {
			return nil, err
		}
		j.agent, j.queue = handed, handed.queue
	} else {
		received, err := d.sqs.Reserve(ctx, queues)
		if received == nil || err != nil {
			return nil, err
		}
		j.sqs, j.queue = received.(*job), received.Queue()
	}
	d.events.emit(ctx, map[string]any{"_cloud_event": "queue", "timestamp": j.startedAt, "type": "started", "queue": j.queue})

	return j, nil
}

func (d *CloudDriver) queued(ctx context.Context, queue string) {
	d.events.emit(ctx, map[string]any{"_cloud_event": "queue", "timestamp": timestamp(), "type": "queued", "queue": queue})
}

// next takes the agent's next job that's due, sending on the ones whose
// delay hasn't ended.
func (d *CloudDriver) next(ctx context.Context, name string) (*agentJob, error) {
	for {
		m, err := d.agent.next(ctx)
		if m == nil || err != nil {
			return nil, err
		}
		o, err := d.sqs.open(ctx, m.body, m.received)
		if err != nil {
			return nil, err
		}
		if o.early == nil {
			return &agentJob{message: *m, queue: name, payload: o.payload, attempts: o.attempts, received: time.Now()}, nil
		}
		url := m.url
		if url == "" {
			if url, err = d.sqs.url(ctx, name); err != nil {
				return nil, err
			}
		}
		hop := context.WithoutCancel(ctx)
		if err := d.sqs.send(hop, url, *o.early, o.wait, ""); err != nil {
			return nil, err
		}
		if err := d.agent.report(hop, *m, "processed", nil); err != nil {
			return nil, err
		}
	}
}

// A cloudJob came from SQS or from the agent.
type cloudJob struct {
	driver *CloudDriver
	sqs    *job
	agent  *agentJob
	queue  string

	started   time.Time
	startedAt string
}

func (j *cloudJob) Queue() string { return j.queue }

func (j *cloudJob) Payload() []byte {
	if j.sqs != nil {
		return j.sqs.payload
	}

	return j.agent.payload
}

func (j *cloudJob) Attempts() int {
	if j.sqs != nil {
		return j.sqs.attempts
	}

	return j.agent.attempts
}

// Renew renews an SQS reservation. The agent keeps the reservations of the
// jobs it hands out.
func (j *cloudJob) Renew(ctx context.Context) (bool, error) {
	if j.sqs != nil {
		return j.sqs.Renew(ctx)
	}

	return true, nil
}

func (j *cloudJob) Delete(ctx context.Context) (bool, error) {
	held, err := j.deleteMessage(ctx)
	if held {
		j.finished(ctx, "processed", timestamp())
	}

	return held, err
}

func (j *cloudJob) Release(ctx context.Context, delay time.Duration) (bool, error) {
	held := true
	var err error
	if j.sqs != nil {
		held, err = j.sqs.Release(ctx, delay)
	} else {
		secs := j.driver.sqs.releasedFor(ctx, delay, time.Since(j.agent.received))
		err = j.driver.agent.report(ctx, j.agent.message, "released", &secs)
	}
	if held && err == nil {
		j.finished(ctx, "released", timestamp())
	}

	return held && err == nil, err
}

// Fail removes the job and sends its failure to Laravel Cloud's dashboard,
// which keeps it.
func (j *cloudJob) Fail(ctx context.Context, err error) (bool, error) {
	held, removeErr := j.deleteMessage(ctx)
	if !held || removeErr != nil {
		return held, removeErr
	}

	failedAt := timestamp()
	var stored struct {
		Job string `json:"job"`
	}
	_ = json.Unmarshal(j.Payload(), &stored)
	// A Go error doesn't record where it was created, so the preview names
	// only its type and message, and the description adds a panic's stack.
	preview := cloud.ErrorType(err) + ": " + err.Error()
	described := preview
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(cause) {
		described += "\nCaused by: " + cause.Error()
	}
	if panicked, ok := errors.AsType[*queue.PanicError](err); ok {
		described += "\nStack trace:\n" + string(panicked.Stack)
	}
	event := map[string]any{
		"_cloud_event":      "failed_job",
		"id":                queue.NewID(),
		"queue":             j.queue,
		"started_at":        j.startedAt,
		"attempts":          j.Attempts(),
		"payload":           string(j.Payload()),
		"exception_preview": truncate(preview, 1001),
		"job_name":          stored.Job,
		"exception":         described,
	}
	j.driver.events.emit(ctx, event)
	j.finished(ctx, "failed", failedAt)

	return true, nil
}

func (j *cloudJob) deleteMessage(ctx context.Context) (bool, error) {
	if j.sqs != nil {
		return j.sqs.Delete(ctx)
	}
	if err := j.driver.agent.report(ctx, j.agent.message, "processed", nil); err != nil {
		return false, err
	}

	return true, nil
}

func (j *cloudJob) finished(ctx context.Context, kind, at string) {
	j.driver.events.emit(ctx, map[string]any{
		"_cloud_event": "queue", "timestamp": at, "type": kind, "queue": j.queue,
		"duration_ms": time.Since(j.started).Milliseconds(),
	})
}

func truncate(s string, runes int) string {
	if r := []rune(s); len(r) > runes {
		return string(r[:runes])
	}

	return s
}

// timestamp is the time in UTC with microseconds, as Laravel Cloud reads
// it.
func timestamp() string {
	return time.Now().UTC().Format("2006-01-02 15:04:05.000000")
}

// An agentJob is a job that Laravel Cloud's agent handed out.
type agentJob struct {
	message  agentMessage
	queue    string
	payload  []byte
	attempts int
	received time.Time
}

type agentMessage struct {
	id, receipt, url, body string
	received               int
}

// An agent is Laravel Cloud's agent, reached over its Unix socket.
type agent struct {
	client *http.Client
}

const (
	agentNextTimeout   = 65 * time.Second
	agentResultTimeout = 10 * time.Second
)

func newAgent(socket string) *agent {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "unix", socket)
	}}

	return &agent{client: &http.Client{Transport: transport}}
}

// unreachable is an error from an agent that couldn't be reached or
// answered wrongly.
func unreachable(format string, args ...any) error {
	return fmt.Errorf("sqsqueue: "+format, args...)
}

// next asks the agent for its next message, trying twice more when it
// can't be reached. It returns nil when the agent has none.
func (a *agent) next(ctx context.Context) (*agentMessage, error) {
	var res *http.Response
	var err error
	for _, wait := range []time.Duration{0, 0, 500 * time.Millisecond} {
		if res != nil {
			res.Body.Close()
		}
		if wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		res, err = a.get(ctx)
		if err == nil && res.StatusCode/100 == 2 {
			break
		}
		if ctx.Err() != nil {
			if res != nil {
				res.Body.Close()
			}
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, unreachable("the Laravel Cloud agent runtime socket is unreachable: %v", err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	default:
		return nil, unreachable("the Laravel Cloud agent returned HTTP %d from GET /next", res.StatusCode)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, unreachable("the Laravel Cloud agent runtime socket is unreachable: %v", err)
	}
	var m struct {
		MessageID     string `json:"messageId"`
		ReceiptHandle string `json:"receiptHandle"`
		QueueURL      string `json:"queueUrl"`
		Body          string `json:"body"`
		Attributes    struct {
			ApproximateReceiveCount jsontext.Value `json:"ApproximateReceiveCount"`
		} `json:"attributes"`
	}
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) || json.Unmarshal(body, &m) != nil {
		return nil, unreachable("the Laravel Cloud agent returned a body that isn't an object from GET /next")
	}
	if m.MessageID == "" {
		return nil, nil
	}
	received, _ := strconv.Atoi(strings.Trim(string(m.Attributes.ApproximateReceiveCount), `"`))

	return &agentMessage{id: m.MessageID, receipt: m.ReceiptHandle, url: m.QueueURL, body: m.Body, received: max(received, 1)}, nil
}

func (a *agent) get(ctx context.Context) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, agentNextTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/next", nil)
	if err != nil {
		cancel()
		return nil, err
	}
	res, err := a.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	res.Body = cancelOnClose{res.Body, cancel}

	return res, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	defer c.cancel()

	return c.ReadCloser.Close()
}

// report tells the agent how a message's job ended, trying twice more
// when the agent can't be reached.
func (a *agent) report(ctx context.Context, m agentMessage, status string, delay *int64) error {
	outcome := map[string]any{"messageId": m.id, "status": status}
	if m.receipt != "" {
		outcome["receiptHandle"] = m.receipt
	}
	if delay != nil {
		outcome["delay"] = *delay
	}
	body, err := json.Marshal(outcome)
	if err != nil {
		return err
	}

	var res *http.Response
	for attempt := 1; ; attempt++ {
		res, err = a.post(ctx, body)
		if err == nil || attempt == 3 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return unreachable("the Laravel Cloud agent runtime socket is unreachable: %v", err)
	}
	res.Body.Close()
	if res.StatusCode/100 != 2 {
		return unreachable("the Laravel Cloud agent returned HTTP %d from POST /result", res.StatusCode)
	}

	return nil
}

func (a *agent) post(ctx context.Context, body []byte) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, agentResultTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/result", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, res.Body)

	return res, nil
}

// events is Laravel Cloud's event socket, which takes one JSON event per
// line. An event that can't be written is dropped, so Laravel Cloud being
// unreachable never fails a job.
type events struct {
	socket  *cloud.Socket
	options Options
}

func newEvents(address string, options Options) *events {
	return &events{socket: cloud.NewSocket(address), options: options}
}

func (e *events) emit(ctx context.Context, event map[string]any) {
	line, err := json.Marshal(event)
	if err != nil {
		e.dropped(ctx, event, err)
		return
	}
	line = append(line, '\n')

	if err := e.socket.Send(line); err != nil {
		e.dropped(ctx, event, err)
	}
}

// dropped logs an event that couldn't be sent. A failed job's event is an
// error, since Laravel Cloud's dashboard then never shows the failure.
func (e *events) dropped(ctx context.Context, event map[string]any, err error) {
	logger := e.options.Logger
	if event["_cloud_event"] != "failed_job" {
		logger.DebugContext(ctx, "a Laravel Cloud queue event couldn't be sent", "socket", e.socket.Address(), "error", err)
		return
	}
	job, _ := event["job_name"].(string)
	if job == "" {
		job, _ = event["id"].(string)
	}
	logger.ErrorContext(ctx, "a Laravel Cloud queue event couldn't be sent", "socket", e.socket.Address(), "error", err, "job", job, "queue", event["queue"])
}
