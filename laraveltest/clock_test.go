package laraveltest_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/factory"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/model"
	"go.laravel.com/rate"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

func clockPage() laravel.Options {
	return laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		route.Get("/now", func(r *web.Request) *web.Response {
			return web.Text(date.Now(r).Format(time.RFC3339Nano) + " " + date.Today(r).String())
		})
	}}}
}

func TestTravelMovesTheApplicationsTimeAndStopsIt(t *testing.T) {
	client := laraveltest.New(t, clockPage())
	other := laraveltest.New(t, clockPage())
	at := time.Date(2030, time.March, 4, 15, 30, 45, 500, time.Local)
	stamp := func(t time.Time) string {
		return t.Format(time.RFC3339Nano) + " " + date.Of(t).String()
	}

	client.TravelTo(at).Get("/now").AssertSee(stamp(at))
	if got := date.Now(client.Context()); !got.Equal(at) {
		t.Errorf("after TravelTo, the time is %s", got)
	}

	client.Travel(25 * time.Hour).Get("/now").AssertSee(stamp(at.Add(25 * time.Hour)))

	if got := date.Now(other.Context()); got.Year() == 2030 {
		t.Errorf("traveling moved another application's time to %s", got)
	}

	if got := date.Now(client.TravelBack().Context()); time.Since(got).Abs() > time.Minute {
		t.Errorf("after TravelBack, the time is %s", got)
	}
}

func TestFreezeStopsTheTime(t *testing.T) {
	client := laraveltest.New(t, clockPage())

	frozen := date.Now(client.Freeze().Context())
	time.Sleep(2 * time.Millisecond)
	if got := date.Now(client.Context()); !got.Equal(frozen) {
		t.Errorf("the frozen time moved from %s to %s", frozen, got)
	}

	second := date.Now(client.FreezeSecond().Context())
	if second.Nanosecond() != 0 || second.Unix() != frozen.Unix() {
		t.Errorf("FreezeSecond stopped at %s, want the start of %s's second", second, frozen)
	}
}

type event struct {
	ID        int64
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (event) TableName() string { return "laraveltest_events" }

func TestLaravelReadsTheMovedTime(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		options := flights(databaseURL)
		options.Routes.Web = func(route *routing.Router, _ *config.Config) {
			route.Get("/invitation", func(r *web.Request) *web.Response {
				link, err := urls.TemporarySignedRoute(r, "invitations.accept", time.Hour)
				if err != nil {
					return web.Fail(err)
				}
				return web.Text(link)
			})
			route.Middleware(middleware.ValidateSignature{}).Get("/invitations/accept", func(*web.Request) *web.Response {
				return web.Text("accepted")
			}).Name("invitations.accept")
			route.Post("/cart", func(r *web.Request) *web.Response {
				r.Session().Put("cart", "SKU-42")
				return web.NoContent()
			})
			route.Get("/cart", func(r *web.Request) *web.Response {
				return web.Text(fmt.Sprint(r.Session().Get("cart")))
			})
		}
		client := laraveltest.New(t, options, laraveltest.RefreshDatabase)
		ctx := client.Context()
		at := time.Date(2030, time.March, 4, 15, 30, 45, 0, time.UTC)

		client.TravelTo(at)
		link := client.Get("/invitation").AssertOK().Body
		client.Get(link).AssertSee("accepted")
		client.Post("/cart", nil).AssertNoContent()
		client.Get("/cart").AssertSee("SKU-42")
		if err := cache.Put(ctx, "greeting", "hello", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := rate.Attempt(ctx, "login", rate.PerMinute(1)); err != nil {
			t.Fatal(err)
		}
		if _, err := rate.Attempt(ctx, "login", rate.PerMinute(1)); err == nil {
			t.Error("a second attempt within the minute was allowed")
		}
		created := event{Name: "Launch"}
		if err := model.Create(ctx, &created); err != nil {
			t.Fatal(err)
		}
		found, err := model.Find[event](ctx, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !found.CreatedAt.Equal(at) || !found.UpdatedAt.Equal(at) {
			t.Errorf("the event was stamped %s and %s, want %s", found.CreatedAt, found.UpdatedAt, at)
		}

		client.Travel(3 * time.Hour)

		client.Get(link).AssertForbidden()
		client.Get("/cart").AssertDontSee("SKU-42")
		if cached, err := cache.Has(ctx, "greeting"); err != nil || cached {
			t.Errorf("the cached value is still there 3 hours later: %v", err)
		}
		if _, err := rate.Attempt(ctx, "login", rate.PerMinute(1)); err != nil {
			t.Errorf("the limit still refuses attempts 3 hours later: %v", err)
		}
	})
}

func TestScheduleRunRunsTheTasksDueAtTheTravelledMinute(t *testing.T) {
	var ran []string
	options := laravel.Options{Schedule: func(_ context.Context, s *schedule.Schedule) {
		s.Call("report", func(ctx context.Context) error {
			ran = append(ran, date.Now(ctx).UTC().Format("15:04"))
			return nil
		}).DailyAt("06:00")
	}}
	client := laraveltest.New(t, options)

	client.TravelTo(time.Date(2030, time.March, 4, 5, 59, 30, 0, time.UTC))
	client.Command("schedule:run").AssertSuccessful()
	client.TravelTo(time.Date(2030, time.March, 4, 6, 0, 10, 0, time.UTC))
	client.Command("schedule:run").AssertSuccessful()

	if len(ran) != 1 || ran[0] != "06:00" {
		t.Errorf("the 06:00 task ran at %v, want once at 06:00", ran)
	}
}

func TestTravelKeepsTheTimeInTheLocalZoneAsTimeNowDoes(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip(err)
	}
	local := time.Local
	time.Local = chicago
	t.Cleanup(func() { time.Local = local })
	client := laraveltest.New(t, clockPage())

	if got := date.Now(client.Context()).Location(); got != time.Local {
		t.Fatalf("before travelling, the time is in %s, want the local zone", got)
	}

	client.TravelTo(time.Date(2030, time.March, 4, 3, 0, 0, 0, time.UTC))

	if got := date.Today(client.Context()); got != (date.Date{Year: 2030, Month: time.March, Day: 3}) {
		t.Errorf("at 03:00 UTC, today in Chicago is %s, want 2030-03-03", got)
	}
}

func TestTheFakersNowPastAndFutureCountFromTheTravelledTime(t *testing.T) {
	client := laraveltest.New(t, clockPage())
	at := time.Date(2030, time.March, 4, 15, 30, 0, 0, time.UTC)
	client.TravelTo(at)

	if now := client.Faker().Now(); !now.Equal(at) {
		t.Errorf("Now returned %v, want the travelled time %v", now, at)
	}

	past, future := client.Faker().Past(24*time.Hour), client.Faker().Future(24*time.Hour)
	if past.Before(at.Add(-24*time.Hour)) || !past.Before(at) {
		t.Errorf("Past(24h) returned %v, want a time in the day before %v", past, at)
	}
	if !future.After(at) || future.After(at.Add(24*time.Hour)) {
		t.Errorf("Future(24h) returned %v, want a time in the day after %v", future, at)
	}

	fake := factory.FakerOf(client.Context())
	if past := fake.Past(time.Hour); past.Before(at.Add(-time.Hour)) || !past.Before(at) {
		t.Errorf("the context's faker returned %v, want a time in the hour before %v", past, at)
	}
}

func TestAFactoryStateCountsFromTheTravelledTime(t *testing.T) {
	type post struct{ PublishedAt time.Time }
	published := factory.New(func(*factory.Faker) post { return post{} }).
		State(func(fake *factory.Faker, p *post) { p.PublishedAt = fake.Now().AddDate(0, 0, -1) })
	client := laraveltest.New(t, clockPage())
	at := time.Date(2030, time.March, 4, 15, 30, 0, 0, time.UTC)

	if got := client.TravelTo(at).Make(published).PublishedAt; !got.Equal(at.AddDate(0, 0, -1)) {
		t.Errorf("after TravelTo, the state published the post at %v, want a day before %v", got, at)
	}
	if got := client.Travel(48 * time.Hour).Make(published).PublishedAt; !got.Equal(at.AddDate(0, 0, 1)) {
		t.Errorf("after Travel, the state published the post at %v, want a day after %v", got, at)
	}
}
