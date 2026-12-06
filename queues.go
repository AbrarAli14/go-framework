package laravel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/internal/authguard"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/queue"
	"go.laravel.com/queue/redisqueue"
	"go.laravel.com/queue/sqsqueue"
	"go.laravel.com/redis"
)

// newQueue builds the application's queue from config.Queue: a database
// connection keeps its jobs on its database connection, and failed jobs
// and batches go to the database. Options.QueueConnections and the
// packages' connections add their own.
func newQueue(b base, app *App, jobs []any, packages map[string]queue.Connection, options Options) (*queue.Queue, error) {
	cfg, logger := b.cfg, b.logger
	hasDB := options.DB != nil || cfg.Database.URL != ""
	database := b.connection

	var errs []error
	sqsOptions := func(name string, c config.QueueConnection) sqsqueue.Options {
		o := sqsqueue.Options{Cache: b.cache, Logger: logger}
		if c.SQS.OverflowStore != "" {
			store, err := b.namedCache(c.SQS.OverflowStore)
			if err != nil {
				errs = append(errs, fmt.Errorf("laravel: the %s queue connection's OverflowStore can't be used: %w", name, err))
			}
			o.Cache = store
		}

		return o
	}
	queueConnections := map[string]queue.Connection{}
	for name, c := range cfg.Queue.Connections {
		switch c.Driver {
		case "database":
			jobsDB, err := database(fmt.Sprintf("the %s queue connection's Connection", name), c.Connection)
			errs = append(errs, err)
			queueConnections[name] = queue.Connection{Driver: queue.NewDatabaseDriver(jobsDB, c.Table), Queue: c.Queue}
		case "sqs":
			queueConnections[name] = queue.Connection{Driver: sqsqueue.New(c.SQS, sqsOptions(name, c)), Queue: c.Queue}
		case "cloud":
			queueConnections[name] = queue.Connection{Driver: sqsqueue.NewCloud(c.SQS, c.Cloud, sqsOptions(name, c)), Queue: c.Queue}
		case "sync":
			queueConnections[name] = queue.Connection{Driver: queue.SyncDriver, Queue: c.Queue}
		case "discard":
			queueConnections[name] = queue.Connection{Driver: queue.DiscardDriver, Queue: c.Queue}
		case "redis":
			// Every application has a redis connection, so the client is
			// made on its first use, and an application without Redis makes
			// none. One whose Redis connection isn't configured fails when
			// the application uses it.
			if _, ok := cfg.Redis.Connections[c.Connection]; !ok {
				err := fmt.Errorf("laravel: the queue connection %s uses the Redis connection %q, which isn't in config.Redis.Connections", name, c.Connection)
				queueConnections[name] = queue.Connection{Driver: queue.Unavailable(err), Queue: c.Queue}
				continue
			}
			queueConnections[name] = queue.Connection{Driver: newRedisQueue(b.redis, c.Connection, c.BlockFor), Queue: c.Queue}
		default:
			_, own := options.QueueConnections[name]
			_, packaged := packages[name]
			if own || packaged {
				continue
			}
			errs = append(errs, fmt.Errorf("laravel: the queue connection %s has the driver %q, which isn't a queue driver: use database, redis, sqs, sync, or discard, or set Options.QueueConnections[%q] to a driver of your own", name, c.Driver, name))
		}
	}
	maps.Copy(queueConnections, packages)
	maps.Copy(queueConnections, options.QueueConnections)

	if c, ok := cfg.Queue.Connections[cfg.Queue.Default]; ok && c.Driver == "database" && !hasDB {
		errs = append(errs, errors.New("laravel: QUEUE_CONNECTION is set to database, but the application has no database: set DATABASE_URL, or use QUEUE_CONNECTION=sync"))
	}

	queueCfg := queue.Config{
		Default:     cfg.Queue.Default,
		Connections: queueConnections,
		Testing:     cfg.App.Env == config.Testing,
		Jobs:        jobs,
		Cache:       b.cache,
		Databases:   databases(b.db, b.connections),
		Logger:      logger,
		// A job runs without the dispatcher's user, on every connection.
		Unit: func(ctx context.Context) context.Context {
			return authguard.Without(app.Context(ctx))
		},
		// The worker's JobProcessed and JobFailed reach the application's
		// listeners. Nothing waits for them, so their error is logged.
		Events: func(ctx context.Context, e any) {
			if err := app.events.Dispatch(ctx, e); err != nil {
				logger.ErrorContext(telemetry.LoggingError(ctx, err), err.Error(), "event", fmt.Sprintf("%T", e))
			}
		},
	}
	if hasDB {
		if !cfg.Queue.Failed.Discard {
			failedDB, err := database("DB_QUEUE_FAILED_CONNECTION", cfg.Queue.Failed.Connection)
			errs = append(errs, err)
			queueCfg.Failed = queue.NewFailedJobs(failedDB, cfg.Queue.Failed.Table)
		}
		batchesDB, err := database("the job batches' Connection", cfg.Queue.Batches.Connection)
		errs = append(errs, err)
		queueCfg.Batches = queue.NewBatchStore(batchesDB, cfg.Queue.Batches.Table, cfg.Queue.Batches.JobsTable)
	}

	q, err := queue.New(queueCfg)
	if _, ok := queueConnections[cfg.Queue.Default]; ok {
		errs = append(errs, q.CheckConnection(cfg.Queue.Default))
	}

	return q, errors.Join(append(errs, err)...)
}

// databases are the database connections that jobs' model fields read
// from: the default database as "", and the named connections.
func databases(conn *db.DB, connections map[string]*db.DB) map[string]*db.DB {
	all := map[string]*db.DB{}
	maps.Copy(all, connections)
	all[""] = conn

	return all
}

// checkQueueConnections fails when a subsystem's *_QUEUE_CONNECTION setting
// names a queue connection that can't take jobs, such as one the queue
// doesn't have, or a redis connection whose Redis connection isn't configured.
func checkQueueConnections(cfg *config.Config, q *queue.Queue) error {
	var errs []error
	for _, setting := range []struct{ name, connection, what string }{
		{"BROADCAST_QUEUE_CONNECTION", cfg.Broadcasting.QueueConnection, "broadcasts"},
		{"MAIL_QUEUE_CONNECTION", cfg.Mail.QueueConnection, "email"},
		{"SMS_QUEUE_CONNECTION", cfg.SMS.QueueConnection, "text messages"},
	} {
		if setting.connection == "" {
			continue
		}
		if err := q.CheckConnection(setting.connection); err != nil {
			errs = append(errs, fmt.Errorf("laravel: %s is set to %q, so %s can't be queued: %w", setting.name, setting.connection, setting.what, err))
		}
	}

	return errors.Join(errs...)
}

// redisQueue is a redis queue driver that makes its Redis client the first
// time it's used.
type redisQueue struct {
	driver func() (*redisqueue.Driver, error)
}

func newRedisQueue(connections *redis.Connections, name string, blockFor time.Duration) redisQueue {
	return redisQueue{driver: sync.OnceValues(func() (*redisqueue.Driver, error) {
		client, err := connections.Client(name)
		if err != nil {
			return nil, err
		}

		return redisqueue.New(client, blockFor), nil
	})}
}

func (q redisQueue) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	d, err := q.driver()
	if err != nil {
		return err
	}

	return d.Push(ctx, name, payload, delay)
}

func (q redisQueue) PushBulk(ctx context.Context, name string, payloads [][]byte) error {
	d, err := q.driver()
	if err != nil {
		return err
	}

	return d.PushBulk(ctx, name, payloads)
}

func (q redisQueue) Reserve(ctx context.Context, queues []string) (queue.Reserved, error) {
	d, err := q.driver()
	if err != nil {
		return nil, err
	}

	return d.Reserve(ctx, queues)
}

func (q redisQueue) Clear(ctx context.Context, name string) (int64, error) {
	d, err := q.driver()
	if err != nil {
		return 0, err
	}

	return d.Clear(ctx, name)
}

func (q redisQueue) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	d, err := q.driver()
	if err != nil {
		return queue.Sizes{}, err
	}

	return d.Sizes(ctx, name)
}
