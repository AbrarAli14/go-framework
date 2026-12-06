package laravel_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type txOrder struct {
	ID   int64
	Name string
}

func (txOrder) TableName() string { return "apptest_tx_orders" }

// Creating writes an audit row with the write's ctx.
func (o *txOrder) Creating(ctx context.Context) error {
	return audit(ctx, "created "+o.Name)
}

type txOrderPlaced struct{ Name string }

// txJob notes whether its ctx is in a transaction.
type txJob struct{ Key string }

func (j txJob) Handle(ctx context.Context) error {
	note(j.Key, "job in a transaction: "+yesNo(db.InTransaction(ctx)))

	return nil
}

func audit(ctx context.Context, what string) error {
	return db.Table("apptest_tx_audits").Insert(ctx, db.Values{"note": what})
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}

	return "no"
}

func setupTxTables(t *testing.T, ctx context.Context, conn *db.DB) {
	t.Helper()
	for _, table := range []struct{ name, column string }{
		{"apptest_tx_orders", "name"},
		{"apptest_tx_audits", "note"},
	} {
		if err := conn.Schema().DropIfExists(ctx, table.name); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(ctx, table.name, func(bp *db.Blueprint) {
			bp.ID()
			bp.String(table.column)
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// placeOrder is a helper of the application's own, which knows nothing of
// its caller's transaction.
func placeOrder(ctx context.Context, name string) error {
	return db.Transaction(ctx, func(ctx context.Context) error {
		return model.Create(ctx, &txOrder{Name: name})
	})
}

func TestWorkInATransactionJoinsItUnlessItOutlivesIt(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		setupTxTables(t, conn.Context(t.Context()), conn)

		key := noteKey(t)
		cfg.Queue.Default = "sync"
		options := laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Jobs:    []any{txJob{}},
			Listeners: []laravel.Listener{laravel.ListenAtDispatch(func(ctx context.Context, e txOrderPlaced) error {
				return audit(ctx, "reserved "+e.Name)
			})},
			Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
				route.Post("/orders", func(r *web.Request) *web.Response {
					var body struct {
						Name string `json:"name"`
					}
					if err := r.BindInto(&body); err != nil {
						return web.Fail(err)
					}
					name := body.Name
					err := db.Transaction(r, func(ctx context.Context) error {
						// SQLite has one writer at a time, so a write
						// outside its transaction would wait for it.
						if db.From(r).Dialect() != db.SQLite {
							if err := audit(db.Outside(ctx), "attempted "+name); err != nil {
								return err
							}
						}
						if err := placeOrder(ctx, name); err != nil {
							return err
						}
						if err := event.Dispatch(ctx, txOrderPlaced{Name: name}); err != nil {
							return err
						}

						// The work starts once the transaction commits, and
						// the test client waits for it after the request.
						laravel.Background(ctx, func(ctx context.Context) error {
							note(key, "background in a transaction: "+yesNo(db.InTransaction(ctx)))
							return nil
						})
						if err := db.AfterCommit(ctx, func(ctx context.Context) error {
							note(key, "after the commit in a transaction: "+yesNo(db.InTransaction(ctx)))
							return audit(ctx, "committed "+name)
						}); err != nil {
							return err
						}
						if _, err := queue.Dispatch(ctx, txJob{Key: key}); err != nil {
							return err
						}

						if name == "Declined" {
							return errors.New("the card was declined")
						}
						return nil
					})
					if err != nil {
						return web.Abort(402)
					}
					return web.NoContent()
				})
			}},
		}
		client := laraveltest.New(t, options)
		audits := func() []string {
			notes, err := db.Table("apptest_tx_audits").OrderBy("id").Pluck[string](client.Context(), "note")
			if err != nil {
				t.Fatal(err)
			}
			return notes
		}

		var declined, paid []string
		if conn.Dialect() != db.SQLite {
			declined, paid = []string{"attempted Declined"}, []string{"attempted Declined", "attempted Paid"}
		}

		client.PostJSON("/api/orders", map[string]any{"name": "Declined"}).AssertStatus(402)
		client.AssertDatabaseCount("apptest_tx_orders", 0)
		if diff := cmp.Diff(declined, audits(), cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("after a rollback, the audits are (-want +got):\n%s", diff)
		}

		client.PostJSON("/api/orders", map[string]any{"name": "Paid"}).AssertNoContent()
		client.AssertDatabaseCount("apptest_tx_orders", 1)
		paid = append(paid, "created Paid", "reserved Paid", "committed Paid")
		if diff := cmp.Diff(paid, audits()); diff != "" {
			t.Errorf("after a commit, the audits are (-want +got):\n%s", diff)
		}

		// The rolled-back order starts no background work, and the paid
		// order's work runs in a goroutine beside the commit's other work.
		wantNotes := []string{
			"after the commit in a transaction: no",
			"background in a transaction: no",
			"job in a transaction: no",
		}
		if diff := cmp.Diff(wantNotes, noted(key), cmpopts.SortSlices(strings.Compare)); diff != "" {
			t.Errorf("the detached work noted (-want +got):\n%s", diff)
		}
	})
}

var errOrderReceipt = errors.New("the receipt couldn't be sent")

// orderReceiptJob writes an order and fails to send its receipt after the
// commit.
type orderReceiptJob struct{}

func (orderReceiptJob) JobOptions() queue.Options { return queue.Options{Tries: 3} }

func (orderReceiptJob) Handle(ctx context.Context) error {
	return db.Transaction(ctx, func(ctx context.Context) error {
		if err := model.Create(ctx, &txOrder{Name: "Receipt"}); err != nil {
			return err
		}

		return db.AfterCommit(ctx, func(context.Context) error { return errOrderReceipt })
	})
}

func TestAJobWhoseWorkAfterTheCommitFailsSucceedsAndReportsIt(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		setupTxTables(t, conn.Context(t.Context()), conn)
		client := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: databaseDrivers, Jobs: []any{orderReceiptJob{}}})

		// A failure would retry the job, and each retry would write the
		// order again.
		client.Attempt(orderReceiptJob{}).AssertSucceeded()
		client.AssertReported(errOrderReceipt)
		client.AssertDatabaseCount("apptest_tx_orders", 1)
	})
}
