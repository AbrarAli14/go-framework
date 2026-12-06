package queue

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.laravel.com/str"
)

// JobID identifies a single dispatched job across all of its attempts. It is a
// version 7 UUID, so IDs sort chronologically by dispatch time.
type JobID string

// BatchID identifies a [Batch].
type BatchID string

// NewID generates a version 7 UUID using 48 bits of Unix millisecond timestamp
// followed by random bits, matching the format of [JobID] and [BatchID].
func NewID() string {
	return str.UUID7()
}

// Options configures a job's retry, timeout, debouncing, and routing behavior.
// Provide options on a job type by defining a JobOptions() queue.Options
// method:
//
//	func (ProcessPodcast) JobOptions() queue.Options {
//		return queue.Options{Queue: "podcasts", Tries: 3, Backoff: []time.Duration{10 * time.Second, time.Minute}}
//	}
//
// The worker evaluates JobOptions on the job value decoded from the queue, so
// updating the method applies to already-queued jobs, and individual instances
// can return different options from their fields:
//
//	func (j RunAction) JobOptions() queue.Options { return j.Options }
type Options struct {
	// Queue is the default queue name for this job when the dispatch does not
	// override it with [OnQueue]. An empty string uses the connection's default
	// queue.
	Queue string
	// Tries is the maximum number of attempts allowed for the job, including
	// releases. Zero means 1 attempt.
	Tries int
	// Backoff specifies the delay before each retry attempt. Each retry uses
	// the next entry, and the final entry repeats for any later retries. An
	// empty slice retries immediately.
	Backoff []time.Duration
	// Timeout is the maximum duration for a single attempt, including
	// middleware. Zero defaults to 60 seconds.
	Timeout time.Duration
	// RetryFor is the time window after dispatch during which the job may be
	// retried. When positive, it replaces Tries as the retry limit, and a
	// failed attempt whose backoff would run past the window fails the job
	// for good with that attempt's error.
	RetryFor time.Duration
	// MaxErrors limits how many attempts may fail with an error, tracked in
	// the queue's cache. Zero imposes no separate error limit beyond Tries or
	// RetryFor.
	MaxErrors int
	// DebounceFor delays each dispatch by this duration and discards it
	// without running if a newer dispatch with the same DebounceID arrives
	// before it runs.
	DebounceFor time.Duration
	// MaxWait runs a debounced job immediately once the oldest waiting
	// dispatch for the same DebounceID reaches this age.
	MaxWait time.Duration
	// FailWhenMissingModels permanently fails the job with a
	// [*MissingModelsError] when a row referenced by a queue:"model" field no
	// longer exists. When false, the worker deletes the job without running
	// it, stops its chain, and counts it as skipped in its batch.
	FailWhenMissingModels bool
}

// optionsJSON is Options as a job's payload holds them, with each length
// of time as a string such as "1m30s", since JSON has no duration type.
type optionsJSON struct {
	Queue                 string   `json:"queue,omitzero"`
	Tries                 int      `json:"tries,omitzero"`
	Backoff               []string `json:"backoff,omitzero"`
	Timeout               string   `json:"timeout,omitzero"`
	RetryFor              string   `json:"retry_for,omitzero"`
	MaxErrors             int      `json:"max_errors,omitzero"`
	DebounceFor           string   `json:"debounce_for,omitzero"`
	MaxWait               string   `json:"max_wait,omitzero"`
	FailWhenMissingModels bool     `json:"fail_when_missing_models,omitzero"`
}

// MarshalJSON encodes the options for a job that carries them in a field.
func (o Options) MarshalJSON() ([]byte, error) {
	duration := func(d time.Duration) string {
		if d == 0 {
			return ""
		}
		return d.String()
	}
	backoff := make([]string, len(o.Backoff))
	for i, wait := range o.Backoff {
		backoff[i] = wait.String()
	}

	return json.Marshal(optionsJSON{
		Queue: o.Queue, Tries: o.Tries, Backoff: backoff, Timeout: duration(o.Timeout), RetryFor: duration(o.RetryFor),
		MaxErrors: o.MaxErrors, DebounceFor: duration(o.DebounceFor), MaxWait: duration(o.MaxWait),
		FailWhenMissingModels: o.FailWhenMissingModels,
	})
}

// UnmarshalJSON decodes options that [Options.MarshalJSON] encoded.
func (o *Options) UnmarshalJSON(data []byte) error {
	var in optionsJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	var errs []error
	duration := func(s string) time.Duration {
		if s == "" {
			return 0
		}
		d, err := time.ParseDuration(s)
		errs = append(errs, err)
		return d
	}
	*o = Options{
		Queue: in.Queue, Tries: in.Tries, Timeout: duration(in.Timeout), RetryFor: duration(in.RetryFor),
		MaxErrors: in.MaxErrors, DebounceFor: duration(in.DebounceFor), MaxWait: duration(in.MaxWait),
		FailWhenMissingModels: in.FailWhenMissingModels,
	}
	for _, wait := range in.Backoff {
		o.Backoff = append(o.Backoff, duration(wait))
	}

	return errors.Join(errs...)
}

const (
	defaultTimeout = 60 * time.Second
	payloadVersion = 1
)

// tries is how many runs the options allow.
func (o Options) tries() int {
	return max(o.Tries, 1)
}

func (o Options) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}

	return defaultTimeout
}

// backoff returns the wait before the run after attempt.
func (o Options) backoff(attempt int) time.Duration {
	if len(o.Backoff) == 0 {
		return 0
	}

	return o.Backoff[min(max(attempt-1, 0), len(o.Backoff)-1)]
}

// Middleware wraps a job's Handle method to add cross-cutting behavior such as
// rate limiting or overlap locks. Call next to continue execution, or return
// [Release], [Delete], or [Fail] to short-circuit the attempt:
//
//	func MailRateLimit(ctx context.Context, next func(ctx context.Context) error) error {
//		if _, err := rate.Attempt(ctx, "mail", rate.PerSecond(14)); err != nil {
//			return err
//		}
//
//		return next(ctx)
//	}
//
// Attach middleware to a job by defining a Middleware() []queue.Middleware
// method. The worker invokes them in slice order, with the first element
// running outermost.
//
// If a job or its middleware returns a *rate.TooManyAttemptsError, or any
// error reporting HTTP 429 with a Retry-After header in seconds, the worker
// releases the job until that wait elapses, as if [Release] had been returned.
// If the wait extends past [Options.RetryFor], the worker fails the job
// permanently.
type Middleware func(ctx context.Context, next func(ctx context.Context) error) error

// A definition is a job or callback type that the queue may store: how to
// find it by name, and how to call its methods.
type definition struct {
	name string
	typ  reflect.Type
	// hasOptions reports whether the type has a JobOptions method.
	hasOptions bool

	handle     reflect.Value  // func(ctx) error, a method expression
	failed     reflect.Value  // func(ctx, error) error
	then       callbackMethod // func(ctx[, *Batch]) error
	catch      callbackMethod // func(ctx[, *Batch], error) error
	finally    callbackMethod // func(ctx[, *Batch]) error
	middleware reflect.Value  // func() []Middleware
	// models are the job's fields tagged queue:"model", or nil.
	models *jobModels
	// failWhenMissingModels caches a callback type's FailWhenMissingModels
	// option, since callbacks are decoded once with their models rather than
	// reading JobOptions beforehand.
	failWhenMissingModels bool
}

var (
	contextType    = reflect.TypeFor[context.Context]()
	middlewareType = reflect.TypeFor[[]Middleware]()
	errorType      = reflect.TypeFor[error]()
	batchType      = reflect.TypeFor[*Batch]()
)

// define reads a job's methods. A job has Handle(ctx) error, and may
// have Failed, Middleware, DebounceID, JobOptions, and JobName. A callback
// has one or more of Then, Catch, and Finally.
func define(job any) (*definition, error) {
	if job == nil {
		return nil, errors.New("a job is nil: list a value of each job type, such as jobs.ProcessPodcast{}")
	}
	typ := reflect.TypeOf(job)
	d := &definition{typ: typ, name: defaultName(typ)}
	if named, ok := job.(interface{ JobName() string }); ok {
		d.name = named.JobName()
	}
	_, d.hasOptions = job.(interface{ JobOptions() Options })
	options := optionsOf(job)
	d.failWhenMissingModels = options.FailWhenMissingModels

	var errs []error
	// method returns the method named name, which takes ctx and then the
	// params of one of the forms, and the index of the form it takes.
	method := func(name string, forms ...[]reflect.Type) (reflect.Value, int) {
		m, ok := typ.MethodByName(name)
		if !ok {
			return reflect.Value{}, 0
		}
		ft := m.Func.Type()
		for i, params := range forms {
			want := append([]reflect.Type{typ, contextType}, params...)
			if slices.Equal(slices.Collect(ft.Ins()), want) && ft.NumOut() == 1 && ft.Out(0) == errorType {
				return m.Func, i
			}
		}
		signatures := make([]string, len(forms))
		for i, params := range forms {
			signatures[i] = "(ctx context.Context" + paramList(params) + ")"
		}
		errs = append(errs, fmt.Errorf("the method %s.%s has the wrong signature: it takes %s and returns an error", typ, name, strings.Join(signatures, " or ")))

		return reflect.Value{}, 0
	}
	callback := func(name string, params ...reflect.Type) callbackMethod {
		fn, form := method(name, params, append([]reflect.Type{batchType}, params...))

		return callbackMethod{fn: fn, batch: form == 1}
	}
	if m, ok := typ.MethodByName("Middleware"); ok {
		ft := m.Func.Type()
		if ft.NumIn() != 1 || ft.NumOut() != 1 || ft.Out(0) != middlewareType {
			errs = append(errs, fmt.Errorf("the method %s.Middleware has the wrong signature: it takes no arguments and returns []queue.Middleware", typ))
		} else {
			d.middleware = m.Func
		}
	}
	d.handle, _ = method("Handle", nil)
	d.failed, _ = method("Failed", []reflect.Type{errorType})
	d.then = callback("Then")
	d.catch = callback("Catch", errorType)
	d.finally = callback("Finally")
	models, err := modelsOf(deref(typ))
	if err != nil {
		errs = append(errs, err)
	}
	d.models = models

	switch {
	case len(errs) > 0:
	case d.name == "":
		errs = append(errs, fmt.Errorf("the job %s has an empty JobName", typ))
	case !d.handle.IsValid() && !d.then.fn.IsValid() && !d.catch.fn.IsValid() && !d.finally.fn.IsValid():
		errs = append(errs, fmt.Errorf("%s isn't a job or a callback: give it a method Handle(ctx context.Context) error", typ))
	case d.handle.IsValid() && (d.then.fn.IsValid() || d.catch.fn.IsValid() || d.finally.fn.IsValid()):
		errs = append(errs, fmt.Errorf("%s is a job and a callback: give its Then, Catch, or Finally to a type of its own", typ))
	}
	if options.DebounceFor > 0 && options.MaxWait > 0 && options.MaxWait < options.DebounceFor {
		errs = append(errs, fmt.Errorf("the job %s waits at most %s, less than it debounces for", typ, options.MaxWait))
	}

	return d, errors.Join(errs...)
}

// A callbackMethod is a callback's Then, Catch, or Finally, which may take
// the batch after ctx.
type callbackMethod struct {
	fn    reflect.Value
	batch bool
}

// call calls the method on callback, with the batch when it takes one, and
// then args.
func (m callbackMethod) call(callback any, ctx context.Context, batch *Batch, args ...reflect.Value) error {
	if !m.fn.IsValid() {
		return nil
	}
	if m.batch {
		args = append([]reflect.Value{reflect.ValueOf(batch)}, args...)
	}

	return call(m.fn, callback, ctx, args...)
}

// optionsOf returns the options that job's JobOptions method gives, or
// the zero options when it has none.
func optionsOf(job any) Options {
	if with, ok := job.(interface{ JobOptions() Options }); ok {
		return with.JobOptions()
	}

	return Options{}
}

func paramList(params []reflect.Type) string {
	names := map[reflect.Type]string{errorType: "err error", batchType: "batch *queue.Batch"}
	list := ""
	for _, p := range params {
		list += ", " + names[p]
	}

	return list
}

func deref(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}

	return t
}

// defaultName is the job's type with its package path, such as
// app/jobs.ProcessPodcast.
func defaultName(typ reflect.Type) string {
	typ = deref(typ)
	if typ.PkgPath() == "" {
		return typ.String()
	}

	return typ.PkgPath() + "." + typ.Name()
}

// marshal encodes the job as the queue stores it, with each model field
// holding its model's key.
func (d *definition) marshal(job any) ([]byte, error) {
	v := reflect.Indirect(reflect.ValueOf(job))
	if d.models == nil || !v.IsValid() {
		return json.Marshal(job)
	}
	stored, err := d.models.store(d.name, v)
	if err != nil {
		return nil, err
	}

	return json.Marshal(stored.Interface())
}

// read decodes a job of the definition's type, as the value its type
// points to, from its stored data. A job with model fields returns the
// stored value that holds their keys too, and its model fields are empty.
func (d *definition) read(data []byte) (job, stored reflect.Value, err error) {
	elem := deref(d.typ)
	if d.models != nil {
		job, stored, err = d.models.read(data, elem)
	} else {
		ptr := reflect.New(elem)
		err = json.Unmarshal(data, ptr.Interface())
		job = ptr.Elem()
	}
	if err != nil {
		return job, stored, &UndecodableError{Job: d.name, Err: err}
	}

	return job, stored, nil
}

// value returns job, which read decoded, as a value of the definition's
// type.
func (d *definition) value(job reflect.Value) any {
	if d.typ.Kind() == reflect.Pointer {
		return job.Addr().Interface()
	}

	return job.Interface()
}

// call calls one of the definition's methods with the job, ctx, and args,
// and returns its error. A panic becomes a [PanicError].
func call(method reflect.Value, job any, ctx context.Context, args ...reflect.Value) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = newPanicError(recovered)
		}
	}()

	in := append([]reflect.Value{reflect.ValueOf(job), reflect.ValueOf(ctx)}, args...)
	if out := method.Call(in)[0]; !out.IsNil() {
		return out.Interface().(error)
	}

	return nil
}

// UndecodableError reports that a queued job's stored JSON payload could not
// be decoded into its registered Go type, such as after an incompatible field
// change. Because retrying cannot fix a malformed payload, the worker fails
// the job permanently.
type UndecodableError struct {
	// Job is the registered name of the job that could not be decoded.
	Job string
	// Err is the underlying JSON decoding error.
	Err error
}

// Error returns a message naming the job and the decoding failure.
func (e *UndecodableError) Error() string {
	return fmt.Sprintf("queue: the job %s couldn't be read back: %v", e.Job, e.Err)
}

// Unwrap returns the underlying decoding error.
func (e *UndecodableError) Unwrap() error { return e.Err }

// UnknownJobError reports that a queued job's registered name does not match
// any type listed in laravel.Options.Jobs, such as after a job type was
// renamed. Because retrying cannot resolve an unknown type, the worker fails
// the job permanently.
type UnknownJobError struct {
	// Job is the unregistered job name read from the payload.
	Job string
}

// Error returns a message naming the unknown job and how to register it.
func (e *UnknownJobError) Error() string {
	return "queue: no job type is named " + e.Job + ": list it in laravel.Options.Jobs, or give the renamed type a JobName method that returns its old name"
}
