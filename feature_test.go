package laravel_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/feature"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type flagUser struct {
	ID    int64
	Staff bool
}

func (u *flagUser) FeatureScope() string {
	return feature.KeyOf("User", u.ID)
}

type flagTeam struct {
	ID    int64
	Seats int
}

func (t *flagTeam) FeatureScope() string {
	return feature.KeyOf("Team", t.ID)
}

// requestUser is the user that the X-User header names, or a guest.
func requestUser(r *web.Request) (*flagUser, error) {
	id := r.Header.Get("X-User")
	if id == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(id, 10, 64)

	return &flagUser{ID: n, Staff: n == 1}, err
}

type buttonColor string

// flagApp returns a client for an application with these features, and
// routes that report their values for the user that X-User names, with the
// store that keeps the features' values.
func flagApp(t *testing.T, flags ...feature.Definition) (*laraveltest.Client, feature.Store) {
	t.Helper()

	return flagAppWith(t, flags)
}

func flagAppWith(t *testing.T, flags []feature.Definition, with ...laraveltest.Option) (*laraveltest.Client, feature.Store) {
	t.Helper()

	store := feature.NewMemoryStore()

	return laraveltest.New(t, laravel.Options{
		Features:     flags,
		FeatureStore: store,
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/features", func(r *web.Request) *web.Response {
				user, err := requestUser(r)
				if err != nil {
					return web.Fail(err)
				}
				all, err := feature.For(user).All(r)
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON(all)
			})
		}},
	}, with...), store
}

func stored(t *testing.T, store feature.Store, name string, scopes ...string) map[string]string {
	t.Helper()

	values, err := store.Get(t.Context(), []string{name}, scopes)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for pair, value := range values {
		got[pair.Scope] = string(value)
	}

	return got
}

func TestAFeatureIsDecidedOnceForEachScopeAndThenReadFromTheStore(t *testing.T) {
	var decided atomic.Int64
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) {
		// Only the first decision is true, so a value decided again shows.
		return decided.Add(1) == 1, nil
	})
	client, store := flagApp(t, newAPI)

	client.WithHeader("X-User", "7").Get("/features").AssertJSON(map[string]any{"new_api": true})
	client.WithHeader("X-User", "7").Get("/features").AssertJSON(map[string]any{"new_api": true})
	client.WithHeader("X-User", "8").Get("/features").AssertJSON(map[string]any{"new_api": false})

	if n := decided.Load(); n != 2 {
		t.Errorf("the function ran %d times, want once for each of the 2 users", n)
	}
	if diff := cmp.Diff(map[string]string{"User|7": "true", "User|8": "false"}, stored(t, store, "new_api", "User|7", "User|8")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
}

func TestRichValuesAreStoredAsJSONAndTheZeroValueIsInactive(t *testing.T) {
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (buttonColor, error) {
		if user.ID == 2 {
			return "", nil
		}

		return "tart-orange", nil
	})
	client, store := flagApp(t, button)
	ctx := client.Context()

	color, err := feature.For(&flagUser{ID: 1}).Value(ctx, button)
	if err != nil || color != "tart-orange" {
		t.Errorf("Value = %q, %v; want tart-orange", color, err)
	}
	active, err := feature.For(&flagUser{ID: 2}).Active(ctx, button)
	if err != nil || active {
		t.Errorf("Active = %v, %v for the zero value; want false", active, err)
	}
	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"purchase-button": false})

	if diff := cmp.Diff(map[string]string{"User|1": `"tart-orange"`, "User|2": "false"}, stored(t, store, "purchase-button", "User|1", "User|2")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
}

func TestAnInterfaceFeatureCanRememberAnInactiveValue(t *testing.T) {
	var calls int
	variant := feature.Define("variant", func(context.Context, feature.Global) (any, error) {
		calls++
		return nil, nil
	})
	client, _ := flagApp(t, variant)
	ctx := client.Context()
	for _, check := range []context.Context{ctx, ctx, client.Context()} {
		if value, err := feature.Value(check, variant); value != nil || err != nil {
			t.Fatalf("Value = %v, %v; want nil, nil", value, err)
		}
	}
	if calls != 1 {
		t.Errorf("resolver ran %d times, want 1", calls)
	}
}

func TestAStoredValueThatNoLongerFitsTheTypeIsDecidedAgain(t *testing.T) {
	type plan struct {
		Seats int `json:"seats"`
	}
	trial := feature.Define("trial", func(ctx context.Context, team *flagTeam) (plan, error) {
		return plan{Seats: team.Seats}, nil
	})
	client, store := flagApp(t, trial)
	if err := store.Set(t.Context(), "trial", "Team|1", []byte(`"seafoam-green"`)); err != nil {
		t.Fatal(err)
	}

	got, err := feature.For(&flagTeam{ID: 1, Seats: 5}).Value(client.Context(), trial)
	if err != nil || got != (plan{Seats: 5}) {
		t.Errorf("Value = %+v, %v; want the value decided again", got, err)
	}
	if diff := cmp.Diff(map[string]string{"Team|1": `{"seats":5}`}, stored(t, store, "trial", "Team|1")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
}

func TestChecksThatRaceForOneScopeAgreeOnTheFirstStoredValue(t *testing.T) {
	var decided atomic.Int64
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (string, error) {
		return "color-" + strconv.FormatInt(decided.Add(1), 10), nil
	})
	client, store := flagApp(t, button)

	var wg sync.WaitGroup
	colors := make([]string, 16)
	for i := range colors {
		wg.Go(func() {
			// Each check has features of its own, as each request does.
			var err error
			colors[i], err = feature.For(&flagUser{ID: 1}).Value(client.Context(), button)
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	want := strings.Trim(stored(t, store, "purchase-button", "User|1")["User|1"], `"`)
	for _, color := range colors {
		if color != want {
			t.Errorf("a check got %s, but the store kept %s", color, want)
		}
	}
}

func TestAContextsFeaturesRememberWhatTheyReadUntilTheirValuesChange(t *testing.T) {
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	client, _ := flagApp(t, newAPI)
	ctx := client.Context()
	user := &flagUser{ID: 1}

	if active, _ := feature.For(user).Active(ctx, newAPI); !active {
		t.Fatal("new_api isn't active")
	}
	if err := feature.For(user).Deactivate(client.Context(), newAPI); err != nil {
		t.Fatal(err)
	}
	if active, _ := feature.For(user).Active(ctx, newAPI); !active {
		t.Error("a change made in another context reached a context that had already read the value")
	}
	if active, _ := feature.For(user).Active(client.Context(), newAPI); active {
		t.Error("a new context read the old value, not the deactivated one")
	}

	if err := feature.For(user).Deactivate(ctx, newAPI); err != nil {
		t.Fatal(err)
	}
	if active, _ := feature.For(user).Active(ctx, newAPI); active {
		t.Error("a context didn't see its own change")
	}
}

func TestGuestsHaveAFeatureOnlyWhenItRunsForGuests(t *testing.T) {
	var ranFor []*flagUser
	var mu sync.Mutex
	decide := func(ctx context.Context, user *flagUser) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		ranFor = append(ranFor, user)

		return user == nil, nil
	}
	members := feature.Define("members_only", decide)
	banner := feature.Define("holiday_banner", decide).ForGuests()
	client, store := flagApp(t, members, banner)

	client.Get("/features").AssertJSON(map[string]any{"members_only": false, "holiday_banner": true})
	client.Get("/features").AssertJSON(map[string]any{"members_only": false, "holiday_banner": true})

	if len(ranFor) != 1 || ranFor[0] != nil {
		t.Errorf("the functions ran for %v, want once, for a guest of holiday_banner", ranFor)
	}
	if diff := cmp.Diff(map[string]string{"__laravel_null": "true"}, stored(t, store, "holiday_banner", "__laravel_null")); diff != "" {
		t.Errorf("guests' stored value (-want +got):\n%s", diff)
	}
	if err := feature.For((*flagUser)(nil)).Activate(client.Context(), members); err == nil {
		t.Error("activating a feature that doesn't run for guests worked for a guest")
	}
}

type flagActor interface {
	feature.Scope
	isStaff() bool
}

func TestInterfaceScopedFeaturesHandleNilGuestsThroughDynamicLookups(t *testing.T) {
	members := feature.Define("members_only", func(ctx context.Context, actor flagActor) (bool, error) {
		return actor.isStaff(), nil
	})
	banner := feature.Define("holiday_banner", func(ctx context.Context, actor flagActor) (bool, error) {
		return actor == nil, nil
	}).ForGuests()
	client, _ := flagApp(t, members, banner)
	ctx := client.Context()

	var guest flagActor
	all, err := feature.For(guest).All(ctx)
	must(t, err)
	if diff := cmp.Diff(map[string]any{"holiday_banner": true, "members_only": false}, all); diff != "" {
		t.Errorf("All for nil interface guest (-want +got):\n%s", diff)
	}

	bannerDef, _ := feature.Find(ctx, "holiday_banner")
	val, err := feature.For(guest).ValueOf(client.Context(), bannerDef)
	must(t, err)
	if val != true {
		t.Errorf("ValueOf for nil interface guest = %v, want true", val)
	}

	must(t, feature.For(guest).Set(ctx, bannerDef, false))
	val, err = feature.For(guest).ValueOf(client.Context(), bannerDef)
	must(t, err)
	if val != false {
		t.Errorf("ValueOf after Set(false) for nil interface guest = %v, want false", val)
	}

	membersDef, _ := feature.Find(ctx, "members_only")
	if err := feature.For(guest).Set(ctx, membersDef, true); err == nil {
		t.Error("Set changed a non-guest interface-scoped feature for a nil guest")
	}
}

func TestABeforeHookWinsWithoutChangingTheStoredValue(t *testing.T) {
	var paused atomic.Bool
	checkout := feature.Define("new_checkout", func(ctx context.Context, user *flagUser) (bool, error) {
		return true, nil
	}).Before(func(ctx context.Context, user *flagUser) (bool, bool) {
		return user.Staff, paused.Load()
	})
	client, store := flagApp(t, checkout)

	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"new_checkout": true})
	paused.Store(true)
	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"new_checkout": false})
	client.WithHeader("X-User", "1").Get("/features").AssertJSON(map[string]any{"new_checkout": true})
	paused.Store(false)
	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"new_checkout": true})

	if diff := cmp.Diff(map[string]string{"User|2": "true"}, stored(t, store, "new_checkout", "User|1", "User|2")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
}

func TestUpdatingValuesForOneScopeAndForEveryone(t *testing.T) {
	var decided atomic.Int64
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (buttonColor, error) {
		decided.Add(1)
		return "blue-sapphire", nil
	})
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return false, nil })
	client, store := flagApp(t, button, newAPI)
	ctx := client.Context()
	one, two := &flagUser{ID: 1}, &flagUser{ID: 2}

	must(t, feature.For(one).ActivateWith(ctx, button, "tart-orange"))
	must(t, feature.For(one).Activate(ctx, newAPI))
	must(t, feature.For(two).Deactivate(ctx, button))
	if err := feature.For(one).ActivateWith(ctx, button, ""); err == nil {
		t.Error("ActivateWith stored the zero value, which is inactive")
	}
	client.WithHeader("X-User", "1").Get("/features").AssertJSON(map[string]any{"purchase-button": "tart-orange", "new_api": true})
	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"purchase-button": false, "new_api": false})
	if n := decided.Load(); n != 0 {
		t.Errorf("purchase-button was decided %d times, though both users had a stored value", n)
	}

	must(t, feature.For(one).Forget(ctx, button))
	client.WithHeader("X-User", "1").Get("/features").AssertJSONPath("purchase-button", "blue-sapphire")

	must(t, feature.ForEveryone().ActivateWith(ctx, button, "seafoam-green"))
	must(t, feature.ForEveryone().Deactivate(ctx, newAPI))
	client.WithHeader("X-User", "1").Get("/features").AssertJSON(map[string]any{"purchase-button": "seafoam-green", "new_api": false})
	client.WithHeader("X-User", "2").Get("/features").AssertJSONPath("purchase-button", "seafoam-green")
	client.WithHeader("X-User", "3").Get("/features").AssertJSONPath("purchase-button", "blue-sapphire")

	must(t, feature.ForEveryone().Forget(ctx, button))
	if got := stored(t, store, "purchase-button", "User|1", "User|2", "User|3"); len(got) != 0 {
		t.Errorf("ForEveryone().Forget left %v", got)
	}
}

func TestApplicationWideFeaturesHaveOneValue(t *testing.T) {
	maintenance := feature.Define("maintenance_banner", func(ctx context.Context, _ feature.Global) (bool, error) {
		return false, nil
	})
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	client, store := flagApp(t, maintenance, newAPI)
	ctx := client.Context()

	must(t, feature.Activate(ctx, maintenance))
	if active, err := feature.Active(ctx, maintenance); err != nil || !active {
		t.Errorf("Active = %v, %v after Activate", active, err)
	}
	all, err := feature.All(ctx)
	must(t, err)
	if diff := cmp.Diff(map[string]any{"maintenance_banner": true}, all); diff != "" {
		t.Errorf("All lists only application-wide features (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff(map[string]string{"__laravel_global": "true"}, stored(t, store, "maintenance_banner", "__laravel_global")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
}

type countingStore struct {
	feature.Store
	reads atomic.Int64
}

func (s *countingStore) Get(ctx context.Context, features, scopes []string) (map[feature.Pair][]byte, error) {
	s.reads.Add(1)

	return s.Store.Get(ctx, features, scopes)
}

func TestLoadReadsManyScopesAtOnceAndAllReadsEveryFeatureAtOnce(t *testing.T) {
	billing := feature.Define("billing_v2", func(ctx context.Context, team *flagTeam) (bool, error) {
		return team.Seats >= 50, nil
	})
	reports := feature.Define("reports", func(ctx context.Context, team *flagTeam) (bool, error) { return true, nil })
	store := &countingStore{Store: feature.NewMemoryStore()}
	client := laraveltest.New(t, laravel.Options{Features: []feature.Definition{billing, reports}, FeatureStore: store})
	ctx := client.Context()
	teams := []*flagTeam{{ID: 1, Seats: 80}, {ID: 2, Seats: 3}, {ID: 3, Seats: 50}}

	must(t, feature.Load(ctx, billing, teams...))
	var got []bool
	for _, team := range teams {
		active, err := feature.For(team).Active(ctx, billing)
		must(t, err)
		got = append(got, active)
	}
	if diff := cmp.Diff([]bool{true, false, true}, got); diff != "" {
		t.Errorf("billing_v2 (-want +got):\n%s", diff)
	}
	if n := store.reads.Load(); n != 1 {
		t.Errorf("Load and the checks read the store %d times, want 1", n)
	}

	store.reads.Store(0)
	all, err := feature.For(teams[1]).All(client.Context())
	must(t, err)
	if diff := cmp.Diff(map[string]any{"billing_v2": false, "reports": true}, all); diff != "" {
		t.Errorf("All (-want +got):\n%s", diff)
	}
	if n := store.reads.Load(); n != 1 {
		t.Errorf("All read the store %d times, want 1", n)
	}
}

func TestLoadStoresOnlyUndecidedScopesIncludingGuests(t *testing.T) {
	billing := feature.Define("billing", func(_ context.Context, team *flagTeam) (bool, error) {
		return team == nil, nil
	}).ForGuests().Before(func(_ context.Context, team *flagTeam) (bool, bool) {
		return true, team != nil && team.ID == 1
	})
	store := feature.NewMemoryStore()
	ctx := laraveltest.New(t, laravel.Options{Features: []feature.Definition{billing}, FeatureStore: store}).Context()
	must(t, feature.Load(ctx, billing, nil, &flagTeam{ID: 1}, &flagTeam{ID: 2}))
	if diff := cmp.Diff(map[string]string{"__laravel_null": "true", "Team|2": "false"}, stored(t, store, "billing", "__laravel_null", "Team|1", "Team|2")); diff != "" {
		t.Errorf("stored values after Load (-want +got):\n%s", diff)
	}
}

func TestRequireFeatureKeepsRequestsWithoutTheFeatureOut(t *testing.T) {
	staffOnly := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) {
		return user.Staff, nil
	})
	maintenance := feature.Define("maintenance", func(ctx context.Context, _ feature.Global) (bool, error) { return false, nil })
	ok := func(r *web.Request) *web.Response { return web.Text("servers") }
	client := laraveltest.New(t, laravel.Options{
		Features: []feature.Definition{staffOnly, maintenance},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Middleware(middleware.RequireFeature(staffOnly).For(requestUser)).Get("/servers", ok)
			route.Middleware(middleware.RequireFeature(staffOnly).For(requestUser).Otherwise(func(r *web.Request) *web.Response {
				return web.Redirect("/upgrade")
			})).Get("/billing", ok)
			route.Middleware(middleware.RequireFeature(maintenance)).Get("/maintenance", ok)
		}},
	})

	client.WithHeader("X-User", "1").Get("/servers").AssertOK().AssertSee("servers")
	client.WithHeader("X-User", "2").GetJSON("/servers").AssertStatus(http.StatusBadRequest).AssertJSONPath("message", "The new_api feature isn't active.")
	client.Get("/servers").AssertStatus(http.StatusBadRequest)
	client.WithHeader("X-User", "2").Get("/billing").AssertRedirect("/upgrade")
	client.Get("/maintenance").AssertStatus(http.StatusBadRequest)

	must(t, feature.Activate(client.Context(), maintenance))
	client.Get("/maintenance").AssertOK()
}

func TestRequireFeatureNeedsAScopeForAScopedFeature(t *testing.T) {
	staffOnly := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	client := laraveltest.New(t, laravel.Options{
		Features: []feature.Definition{staffOnly},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Middleware(middleware.RequireFeature(staffOnly)).Get("/servers", func(*web.Request) *web.Response { return web.Text("ok") })
		}},
	})

	client.Get("/servers").AssertInternalServerError()
}

func TestFakesPinValuesWithoutTheStore(t *testing.T) {
	var decided atomic.Int64
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) {
		decided.Add(1)
		return false, nil
	})
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (buttonColor, error) {
		decided.Add(1)
		return "", nil
	})
	client, store := flagAppWith(t, []feature.Definition{newAPI, button})
	feature.Fake(client.Context(), button, "tart-orange")
	feature.FakeUsing(client.Context(), newAPI, func(user *flagUser) bool { return user.ID == 1 })
	must(t, feature.Load(client.Context(), newAPI, &flagUser{ID: 1}))

	client.WithHeader("X-User", "1").Get("/features").AssertJSON(map[string]any{"new_api": true, "purchase-button": "tart-orange"})
	client.WithHeader("X-User", "2").Get("/features").AssertJSON(map[string]any{"new_api": false, "purchase-button": "tart-orange"})
	client.Get("/features").AssertJSON(map[string]any{"new_api": false, "purchase-button": "tart-orange"})

	if n := decided.Load(); n != 0 {
		t.Errorf("faked features were decided %d times", n)
	}
	if got := stored(t, store, "new_api", "User|1", "User|2"); len(got) != 0 {
		t.Errorf("faked features stored %v", got)
	}
}

func TestFeaturesFoundByNameTakeValuesThatFitTheirType(t *testing.T) {
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (buttonColor, error) { return "", nil })
	billing := feature.Define("billing_v2", func(ctx context.Context, team *flagTeam) (bool, error) { return false, nil })
	client, _ := flagApp(t, button, billing)
	ctx := client.Context()
	features := feature.For(&flagUser{ID: 1})

	flag, ok := feature.Find(ctx, "purchase-button")
	if !ok {
		t.Fatal("Find didn't find purchase-button")
	}
	must(t, features.Set(ctx, flag, "seafoam-green"))
	if value, err := features.ValueOf(ctx, flag); err != nil || value != buttonColor("seafoam-green") {
		t.Errorf("ValueOf = %v, %v; want seafoam-green", value, err)
	}

	var invalid *feature.ValueError
	if err := features.Set(ctx, flag, 42); !errors.As(err, &invalid) || web.StatusOf(err) != http.StatusUnprocessableEntity {
		t.Errorf("Set(42) = %v, want a 422 ValueError", err)
	}
	must(t, features.Set(ctx, flag, false))
	if value, _ := features.ValueOf(ctx, flag); value != false {
		t.Errorf("ValueOf = %v after Set(false), want false", value)
	}

	team, _ := feature.Find(ctx, "billing_v2")
	if err := features.Set(ctx, team, true); err == nil {
		t.Error("Set changed a team feature for a user")
	}
	if _, ok := feature.Find(ctx, "purchase_button"); ok {
		t.Error("Find found a feature by a name it doesn't have")
	}
}

func TestFeaturePurgeDeletesStoredValuesByName(t *testing.T) {
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	button := feature.Define("purchase-button", func(ctx context.Context, user *flagUser) (buttonColor, error) { return "tart-orange", nil })
	client, store := flagApp(t, newAPI, button)
	ctx := t.Context()
	fill := func() {
		for _, name := range []string{"new_api", "purchase-button", "removed_flag"} {
			must(t, store.Set(ctx, name, "User|1", []byte("true")))
		}
	}
	names := func() []string {
		names, err := store.Names(ctx)
		must(t, err)
		slices.Sort(names)

		return names
	}

	fill()
	client.Command("feature:purge new-api purchase-button").AssertSuccessful().
		AssertErrorOutputContains("Feature `new-api` isn't defined or stored. Did you mean `new_api`?").
		AssertErrorOutputContains("Feature `purchase-button` purged.")
	if diff := cmp.Diff([]string{"new_api", "removed_flag"}, names()); diff != "" {
		t.Errorf("after purging by name (-want +got):\n%s", diff)
	}

	fill()
	client.Command("feature:purge --except-defined").AssertSuccessful().AssertErrorOutputContains("Feature `removed_flag` purged.")
	if diff := cmp.Diff([]string{"new_api", "purchase-button"}, names()); diff != "" {
		t.Errorf("after --except-defined (-want +got):\n%s", diff)
	}

	fill()
	client.Command("feature:purge --except new_api").AssertSuccessful().AssertErrorOutputContains("2 features purged.")
	if diff := cmp.Diff([]string{"new_api"}, names()); diff != "" {
		t.Errorf("after --except (-want +got):\n%s", diff)
	}

	client.Command("feature:purge --except new_api").AssertSuccessful().AssertErrorOutputContains("No features to purge.")
}

type flagPackage []feature.Definition

func (p flagPackage) Register(app *laravel.Registrar) error {
	app.Features(p...)

	return nil
}

func TestFeaturePurgeKeepsAPackagesFeatures(t *testing.T) {
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	billingV2 := feature.Define("billing_v2", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	client, store := flagAppWith(t, []feature.Definition{newAPI}, laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.Packages = []laravel.Package{flagPackage{billingV2}}
	}))
	for _, name := range []string{"new_api", "billing_v2", "removed_flag"} {
		must(t, store.Set(t.Context(), name, "User|1", []byte("true")))
	}

	client.Command("feature:purge --except-defined").AssertSuccessful()
	names, err := store.Names(t.Context())
	must(t, err)
	slices.Sort(names)
	if diff := cmp.Diff([]string{"billing_v2", "new_api"}, names); diff != "" {
		t.Errorf("after --except-defined (-want +got):\n%s", diff)
	}
}

func TestAnApplicationsFeaturesNeedUniqueNamesAndAKnownStore(t *testing.T) {
	first := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	second := feature.Define("new_api", func(ctx context.Context, team *flagTeam) (bool, error) { return true, nil })
	if _, err := laravel.New(laravel.Options{Config: laraveltest.Config(), Features: []feature.Definition{first, second}}); err == nil || !strings.Contains(err.Error(), "two features are named new_api") {
		t.Errorf("New with two features named new_api = %v", err)
	}

	cfg := laraveltest.Config()
	cfg.Features.Store = "redis"
	if _, err := laravel.New(laravel.Options{Config: cfg}); err == nil || !strings.Contains(err.Error(), `FEATURE_STORE is set to "redis"`) {
		t.Errorf("New with FEATURE_STORE=redis = %v", err)
	}
	cfg.Features.Store = "database"
	if _, err := laravel.New(laravel.Options{Config: cfg}); err == nil || !strings.Contains(err.Error(), "the application has no database") {
		t.Errorf("New with FEATURE_STORE=database and no database = %v", err)
	}
}

func TestCheckingAFeatureTheApplicationDoesntListPanics(t *testing.T) {
	unlisted := feature.Define("unlisted", func(ctx context.Context, user *flagUser) (bool, error) { return true, nil })
	client, _ := flagApp(t)

	defer func() {
		if message, _ := recover().(string); !strings.Contains(message, "add it to laravel.Options.Features, or to Registrar.Features in the package that defines it") {
			t.Errorf("checking an unlisted feature panicked with %q", message)
		}
	}()
	_, _ = feature.For(&flagUser{ID: 1}).Active(client.Context(), unlisted)
}

type launchCommand struct {
	maintenance *feature.Flag[feature.Global, bool]
	newAPI      *feature.Flag[*flagUser, bool]
}

func (launchCommand) Name() string        { return "features:launch" }
func (launchCommand) Description() string { return "End maintenance and report the new API" }

func (l launchCommand) Run(ctx context.Context, c *console.Console) error {
	if err := feature.Deactivate(ctx, l.maintenance); err != nil {
		return err
	}
	active, err := feature.For(&flagUser{ID: 7}).Active(ctx, l.newAPI)
	if err != nil {
		return err
	}
	c.Linef("new_api: %t", active)

	return nil
}

func TestFeaturesAreReachedFromACommandAndATestsContext(t *testing.T) {
	maintenance := feature.Define("maintenance_banner", func(ctx context.Context, _ feature.Global) (bool, error) { return true, nil })
	newAPI := feature.Define("new_api", func(ctx context.Context, user *flagUser) (bool, error) { return false, nil })
	client, store := flagAppWith(t, []feature.Definition{maintenance, newAPI}, laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		options.Commands = []laravel.Command{launchCommand{maintenance, newAPI}}
	}))
	feature.Fake(client.Context(), newAPI, true)

	client.Command("features:launch").AssertSuccessful().AssertOutputContains("new_api: true")

	if active, err := feature.Active(client.Context(), maintenance); active || err != nil {
		t.Errorf("the test read maintenance_banner as %t (%v), want the command's deactivation", active, err)
	}
	if diff := cmp.Diff(map[string]string{"__laravel_global": "false"}, stored(t, store, "maintenance_banner", "__laravel_global")); diff != "" {
		t.Errorf("stored values (-want +got):\n%s", diff)
	}
	if got := stored(t, store, "new_api", "User|7"); len(got) != 0 {
		t.Errorf("the faked feature stored %v", got)
	}

	defer func() {
		if message, _ := recover().(string); !strings.HasPrefix(message, "feature.Scoped.Active needs the application's context") {
			t.Errorf("checking with t.Context() panicked with %q, want a panic that names feature.Scoped.Active", message)
		}
	}()
	_, _ = feature.For(&flagUser{ID: 7}).Active(t.Context(), newAPI)
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

type authFlagUser struct {
	ID            int64
	Email         string
	Password      string
	RememberToken string
	Admin         bool
}

func (a authFlagUser) AuthIdentifier() string { return fmt.Sprint(a.ID) }

func (a authFlagUser) AuthPassword() string { return a.Password }

func (a authFlagUser) AuthRememberToken() string { return a.RememberToken }

func (u *authFlagUser) AuthID() string       { return strconv.FormatInt(u.ID, 10) }
func (u *authFlagUser) FeatureScope() string { return feature.KeyOf("User", u.ID) }

type authFlagUsers map[string]*authFlagUser

func (u authFlagUsers) Find(_ context.Context, id string) (*authFlagUser, error) { return u[id], nil }
func (u authFlagUsers) FindForLogin(_ context.Context, _ string) (*authFlagUser, error) {
	return nil, nil
}
func (u authFlagUsers) FindByEmail(_ context.Context, _ string) (*authFlagUser, error) {
	return nil, nil
}
func (u authFlagUsers) UpdatePassword(_ context.Context, _ *authFlagUser, _ string) error { return nil }
func (u authFlagUsers) UpdateRememberToken(_ context.Context, _ *authFlagUser, _ string) error {
	return nil
}

func TestRequireFeatureDefaultScopesAndRedirectIntendedRoute(t *testing.T) {
	globalFlag := feature.Define("default-scope-global", func(context.Context, feature.Global) (bool, error) {
		return true, nil
	})
	userFlag := feature.Define("default-scope-beta", func(_ context.Context, u *authFlagUser) (bool, error) {
		return u != nil && u.Admin, nil
	})
	admin := &authFlagUser{ID: 1, Email: "admin@example.com", Admin: true}
	guestUser := &authFlagUser{ID: 2, Email: "member@example.com", Admin: false}
	store := feature.NewMemoryStore()

	client := laraveltest.New(t, laravel.Options{
		Features:     []feature.Definition{globalFlag, userFlag},
		FeatureStore: store,
		Users:        []laravel.UserProvider{laravel.Users[authFlagUser](authFlagUsers{"1": admin, "2": guestUser})},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[authFlagUser]{})
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/login", func(*web.Request) *web.Response { return web.Text("login") }).Name("login")
				route.Get("/dashboard", func(*web.Request) *web.Response { return web.Text("dash") }).Name("dashboard")
				route.Get("/teams/{team}", func(r *web.Request) *web.Response {
					return web.Text("team:" + r.PathValue("team"))
				}).Name("teams.show")
				route.Get("/secret", func(*web.Request) *web.Response { return web.Text("secret") }).
					Middleware(auth.Authenticate{})
				route.Post("/sign-in", func(r *web.Request) *web.Response {
					if err := auth.Login(r, admin, false); err != nil {
						return web.Fail(err)
					}
					if team := r.URL.Query().Get("team"); team != "" {
						return auth.RedirectIntendedRoute("teams.show", "team", team)
					}
					return auth.RedirectIntendedRoute("dashboard")
				})
				route.Middleware(middleware.RequireFeature(globalFlag)).
					Get("/global-feature", func(*web.Request) *web.Response { return web.Text("global-ok") })
				route.Middleware(middleware.RequireFeature(userFlag).Otherwise(func(*web.Request) *web.Response {
					return web.Redirect("/upgrade")
				})).Get("/beta", func(*web.Request) *web.Response { return web.Text("beta-ok") })
			},
		},
	})

	client.Get("/global-feature").AssertOK().AssertSee("global-ok")

	client.WithoutRedirects().Get("/beta").AssertRedirect("/upgrade")
	client.ActingAs(guestUser).WithoutRedirects().Get("/beta").AssertRedirect("/upgrade")
	client.ActingAs(admin).Get("/beta").AssertOK().AssertSee("beta-ok")

	client.WithoutRedirects().Post("/sign-in?team=7", nil).AssertRedirect("/teams/7")

	browser := client.NewBrowser().WithoutRedirects()
	browser.Get("/secret").AssertRedirect("/login")
	browser.Post("/sign-in", nil).AssertRedirect("/secret")
}
