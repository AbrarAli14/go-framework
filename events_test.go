package laravel_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/event"
	"go.laravel.com/eventtest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type orderPlaced struct {
	OrderID int
	Name    string
}

type announced interface{ Announcement() string }

func (e orderPlaced) Announcement() string { return e.Name }

// heard records what listeners heard, from handlers and commands alike.
type heard struct {
	mu    sync.Mutex
	lines []string
}

func (h *heard) add(line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, line)
}

func (h *heard) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.lines...)
}

type listeningPackage struct{ heard *heard }

func (p listeningPackage) Register(app *laravel.Registrar) error {
	app.Listeners(laravel.Listen(func(_ context.Context, e orderPlaced) error {
		p.heard.add("package " + e.Name)
		return nil
	}))

	return nil
}

var errListener = errors.New("the warehouse is closed")

func TestListenersRunWhenAnApplicationWithoutADatabaseDispatches(t *testing.T) {
	h := &heard{}
	options := laravel.Options{
		Packages: []laravel.Package{listeningPackage{heard: h}},
		Listeners: []laravel.Listener{
			laravel.Listen(func(ctx context.Context, e orderPlaced) error {
				h.add("app " + e.Name + " for " + config.From(ctx).App.Name)
				return nil
			}),
			laravel.Listen(func(_ context.Context, e announced) error {
				h.add("announced " + e.Announcement())
				return nil
			}),
			laravel.ListenAtDispatch(func(ctx context.Context, e orderPlaced) error {
				h.add("at dispatch " + e.Name)
				if e.Name == "Closed" {
					return errListener
				}
				return nil
			}),
			laravel.Listen(func(_ context.Context, e orderPlaced) error {
				h.add("last " + e.Name)
				return nil
			}),
		},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/orders", func(r *web.Request) *web.Response {
				var body struct {
					Name string `json:"name"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				if err := event.Dispatch(r, orderPlaced{OrderID: 1, Name: body.Name}); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	}
	client := laraveltest.New(t, options)

	client.PostJSON("/api/orders", map[string]string{"name": "Taylor"}).AssertNoContent()
	if err := event.Dispatch(client.Context(), orderPlaced{OrderID: 2, Name: "Command"}); err != nil {
		t.Fatal(err)
	}
	failed := client.PostJSON("/api/orders", map[string]string{"name": "Closed"}).AssertStatus(500)
	if !errors.Is(failed.Cause, errListener) {
		t.Errorf("the failed dispatch rendered %v, want the listener's error", failed.Cause)
	}

	want := []string{
		"package Taylor", "app Taylor for Laravel", "announced Taylor", "at dispatch Taylor", "last Taylor",
		"package Command", "app Command for Laravel", "announced Command", "at dispatch Command", "last Command",
		"package Closed", "app Closed for Laravel", "announced Closed", "at dispatch Closed",
	}
	if diff := cmp.Diff(want, h.all()); diff != "" {
		t.Errorf("heard (-want +got):\n%s", diff)
	}
}

func TestListenersOfEventsDispatchedInATransactionWaitForTheCommit(t *testing.T) {
	h := &heard{}
	options := laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Migrations: []db.Migration{{Name: "2026_11_12_000000_create_eventtest_orders_table", Run: func(ctx context.Context) error {
			return db.From(ctx).Schema().Create(ctx, "eventtest_orders", func(table *db.Blueprint) {
				table.ID()
				table.String("name")
			})
		}}},
		Listeners: []laravel.Listener{
			laravel.ListenAtDispatch(func(ctx context.Context, e orderPlaced) error {
				count, err := db.Table("eventtest_orders").Where("name", "=", e.Name).Count(ctx)
				h.add("reserved " + e.Name + " in the transaction: " + map[bool]string{true: "sees the order", false: "doesn't"}[count == 1])
				return err
			}),
			laravel.Listen(func(ctx context.Context, e orderPlaced) error {
				count, err := db.Table("eventtest_orders").Where("name", "=", e.Name).Count(ctx)
				h.add("emailed " + e.Name + map[bool]string{true: " after the commit", false: " too early"}[count == 1])
				if err == nil && e.Name == "Unlucky" {
					err = errListener
				}
				return err
			}),
		},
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
					if err := db.Table("eventtest_orders").Insert(ctx, db.Values{"name": name}); err != nil {
						return err
					}
					if err := event.Dispatch(ctx, orderPlaced{Name: name}); err != nil {
						return err
					}
					h.add("dispatched " + name)
					if name == "Rolled back" {
						return errors.New("payment declined")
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
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)

	client.PostJSON("/api/orders", map[string]string{"name": "Taylor"}).AssertNoContent()
	client.PostJSON("/api/orders", map[string]string{"name": "Rolled back"}).AssertStatus(402)
	client.PostJSON("/api/orders", map[string]string{"name": "Unlucky"}).AssertNoContent().AssertReported(errListener)
	client.AssertDatabaseHas("eventtest_orders", db.Values{"name": "Unlucky"})
	client.AssertDatabaseMissing("eventtest_orders", db.Values{"name": "Rolled back"})

	want := []string{
		"reserved Taylor in the transaction: sees the order", "dispatched Taylor", "emailed Taylor after the commit",
		"reserved Rolled back in the transaction: sees the order", "dispatched Rolled back",
		"reserved Unlucky in the transaction: sees the order", "dispatched Unlucky", "emailed Unlucky after the commit",
	}
	if diff := cmp.Diff(want, h.all()); diff != "" {
		t.Errorf("heard (-want +got):\n%s", diff)
	}
}

func TestTheEventFakeRecordsWhatRequestsCommandsAndTestsDispatch(t *testing.T) {
	h := &heard{}
	options := laravel.Options{
		Listeners: []laravel.Listener{laravel.Listen(func(_ context.Context, e orderPlaced) error {
			h.add(e.Name)
			return nil
		})},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/orders", func(r *web.Request) *web.Response {
				if err := event.Dispatch(r, orderPlaced{OrderID: 42, Name: "Request"}); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
		Commands: []laravel.Command{dispatchCommand(func(ctx context.Context) error {
			return event.Dispatch(ctx, orderPlaced{OrderID: 1, Name: "Command"})
		})},
	}
	client := laraveltest.New(t, options)
	events := eventtest.New(client)

	client.PostJSON("/api/orders", nil).AssertNoContent()
	client.Command("dispatch:check").AssertSuccessful()
	if err := event.Dispatch(client.Context(), orderPlaced{OrderID: 2, Name: "Test"}); err != nil {
		t.Fatal(err)
	}

	want := []orderPlaced{{OrderID: 42, Name: "Request"}, {OrderID: 1, Name: "Command"}, {OrderID: 2, Name: "Test"}}
	if diff := cmp.Diff(want, events.Dispatched[orderPlaced]()); diff != "" {
		t.Errorf("the fake recorded (-want +got):\n%s", diff)
	}
	if got := h.all(); len(got) != 0 {
		t.Errorf("the fake let the listener hear %q", got)
	}
}

type stockReserved struct{ Name string }

func (stockReserved) AtDispatch() bool { return true }

func TestAnEventThatRunsAtDispatchRunsEveryListenerInTheTransaction(t *testing.T) {
	h := &heard{}
	options := laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Migrations: []db.Migration{{Name: "2026_11_24_000000_create_eventtest_reservations_table", Run: func(ctx context.Context) error {
			return db.From(ctx).Schema().Create(ctx, "eventtest_reservations", func(table *db.Blueprint) {
				table.ID()
				table.String("name")
			})
		}}},
		Listeners: []laravel.Listener{
			laravel.Listen(func(ctx context.Context, e stockReserved) error {
				h.add("reserved " + e.Name)
				return db.Table("eventtest_reservations").Insert(ctx, db.Values{"name": e.Name})
			}),
		},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
	reserve := func(ctx context.Context, name string, rollBack bool) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := event.Dispatch(ctx, stockReserved{Name: name}); err != nil {
				return err
			}
			h.add("dispatched " + name)
			if rollBack {
				return errors.New("payment declined")
			}
			return nil
		})
	}

	if err := reserve(client.Context(), "Taylor", false); err != nil {
		t.Fatal(err)
	}
	if err := reserve(client.Context(), "Rolled back", true); err == nil {
		t.Fatal("the rolled-back transaction returned no error")
	}

	if diff := cmp.Diff([]string{"reserved Taylor", "dispatched Taylor", "reserved Rolled back", "dispatched Rolled back"}, h.all()); diff != "" {
		t.Errorf("heard (-want +got):\n%s", diff)
	}
	client.AssertDatabaseHas("eventtest_reservations", db.Values{"name": "Taylor"})
	client.AssertDatabaseMissing("eventtest_reservations", db.Values{"name": "Rolled back"})

	events := eventtest.New(client)
	if err := reserve(client.Context(), "Faked", true); err == nil {
		t.Fatal("the rolled-back transaction returned no error")
	}
	events.AssertDispatched(func(e stockReserved) bool { return e.Name == "Faked" })
}
