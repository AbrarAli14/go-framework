package laraveltest_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

type alerts struct {
	URL   string
	Tries int
	HTTP  *httpclient.Client
}

func (a alerts) post(ctx context.Context, text string) error {
	_, err := a.HTTP.JSON(map[string]any{"text": text, "tries": a.Tries}).Post(ctx, a.URL)

	return err
}

type appServices struct {
	Alerts alerts
}

func servicesFrom(ctx context.Context) *appServices {
	return laravel.ServicesOf[*appServices](ctx)
}

func newServices(env *config.Env, app *laravel.App) appServices {
	return appServices{Alerts: alerts{
		URL:   env.String("ALERTS_URL", "https://alerts.example.com/default"),
		Tries: env.Int("ALERTS_TRIES", 1),
		HTTP:  httpclient.EnsureSuccessful(),
	}}
}

func alerting() laravel.Options {
	return laravel.Options{
		Services: laravel.BuildServices(newServices),
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/alerts", func(r *web.Request) *web.Response {
				if err := servicesFrom(r).Alerts.post(r, "down"); err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
		}},
	}
}

func TestTheApplicationsServicesAreBuiltFromTheTestsEnvironment(t *testing.T) {
	client := laraveltest.New(t, alerting())
	hooks := httpclienttest.New(client).Respond("*", httpclienttest.Status(200)).PreventStrayRequests()

	client.PostJSON("/api/alerts", nil).AssertNoContent()

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.URL == "https://alerts.example.com/default" && req.Data()["text"] == "down"
	})

	client = laraveltest.New(t, alerting(), laraveltest.Env(map[string]string{
		"ALERTS_URL":   "https://hooks.example.com/ops",
		"ALERTS_TRIES": "3",
	}))
	hooks = httpclienttest.New(client).Respond("*", httpclienttest.Status(200)).PreventStrayRequests()

	client.PostJSON("/api/alerts", nil).AssertNoContent()

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.URL == "https://hooks.example.com/ops" && req.Data()["tries"] == float64(3)
	})
}

func TestATestChangesOneOfTheBuiltServices(t *testing.T) {
	client := laraveltest.New(t, alerting())
	servicesFrom(client.Context()).Alerts.URL = "https://hooks.example.com/test"
	hooks := httpclienttest.New(client).Respond("*", httpclienttest.Status(200)).PreventStrayRequests()

	client.PostJSON("/api/alerts", nil).AssertNoContent()

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.URL == "https://hooks.example.com/test" && req.Data()["tries"] == float64(1)
	})
}

func TestAnInvalidVariableThatTheServicesReadStopsTheApplication(t *testing.T) {
	options := alerting()
	options.Config = laraveltest.Config()
	options.Env = config.NewEnv(map[string]string{"ALERTS_TRIES": "many"})

	_, err := laravel.New(options)
	if err == nil || !strings.Contains(err.Error(), "ALERTS_TRIES") {
		t.Errorf("laravel.New returned %v, want an error that names ALERTS_TRIES", err)
	}
}

type alertJob struct {
	Text string
}

func (j alertJob) Handle(ctx context.Context) error {
	return servicesFrom(ctx).Alerts.post(ctx, j.Text)
}

func TestAttemptRunsAJobOnTheTestsApplication(t *testing.T) {
	options := alerting()
	options.Jobs = []any{alertJob{}}
	client := laraveltest.New(t, options)
	hooks := httpclienttest.New(client).Respond("*", httpclienttest.Status(200)).PreventStrayRequests()

	client.Attempt(alertJob{Text: "Billing API is down"}).AssertSucceeded()

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Data()["text"] == "Billing API is down"
	})

	failing := laraveltest.New(t, options)
	httpclienttest.New(failing).Respond("*", httpclienttest.Status(500))
	failing.Attempt(alertJob{Text: "Billing API is down"}).AssertFailed()
}

func TestQueueSendsJobsToTheNamedConnectionInPlaceOfSync(t *testing.T) {
	options := alerting()
	options.Jobs = []any{alertJob{}}

	client := laraveltest.New(t, options)
	synced := httpclienttest.New(client).Respond("*", httpclienttest.Status(200))
	if _, err := queue.Dispatch(client.Context(), alertJob{Text: "Billing API is down"}); err != nil {
		t.Fatal(err)
	}
	synced.AssertSentCount(1)

	client = laraveltest.New(t, options, laraveltest.Queue("discard"))
	discarded := httpclienttest.New(client).Respond("*", httpclienttest.Status(200))
	if _, err := queue.Dispatch(client.Context(), alertJob{Text: "Billing API is down"}); err != nil {
		t.Fatal(err)
	}
	discarded.AssertNothingSent()
}

func TestConfigureChangesTheTestConfiguration(t *testing.T) {
	options := laravel.Options{Configure: func(cfg *config.Config, env *config.Env) {
		cfg.Filesystems.Disks["documents"] = config.LocalDisk{Root: env.String("DOCUMENTS_ROOT", "storage/app/documents")}
	}}

	client := laraveltest.New(t, options, laraveltest.Env(map[string]string{"DOCUMENTS_ROOT": "storage/app/contracts"}))

	cfg := config.From(client.Context())
	if cfg.App.Env != config.Testing {
		t.Errorf("the environment is %q, want %q", cfg.App.Env, config.Testing)
	}
	if disk, ok := cfg.Filesystems.Disks["documents"].(config.LocalDisk); !ok || disk.Root != "storage/app/contracts" {
		t.Errorf("the documents disk is %#v, want a local disk rooted at storage/app/contracts", cfg.Filesystems.Disks["documents"])
	}
}

func TestAnInvalidVariableThatConfigureReadsStopsTheApplication(t *testing.T) {
	options := laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(map[string]string{"REPORTING_POOL": "many"}),
		Configure: func(cfg *config.Config, env *config.Env) {
			cfg.Database.Connections = map[string]config.Connection{"reporting": {MaxConnections: env.Int("REPORTING_POOL", 10)}}
		},
	}

	_, err := laravel.New(options)
	if err == nil || !strings.Contains(err.Error(), "REPORTING_POOL") {
		t.Errorf("laravel.New returned %v, want an error that names REPORTING_POOL", err)
	}
}

type envCheckedPackage struct{}

func (envCheckedPackage) Register(app *laravel.Registrar) error {
	if app.Env().String("REQUIRED_PACKAGE_TOKEN", "") == "" {
		return errors.New("REQUIRED_PACKAGE_TOKEN is required")
	}

	return nil
}

func TestEnvAppliesBeforeRefreshDatabaseRegistersPackages(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Database.URL = "sqlite::memory:"
	options := laravel.Options{
		Config:   cfg,
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{envCheckedPackage{}},
	}

	laraveltest.New(t, options, laraveltest.RefreshDatabase, laraveltest.Env(map[string]string{
		"REQUIRED_PACKAGE_TOKEN": "secret",
	}))
}

type customQueuePackage struct{}

func (customQueuePackage) Register(app *laravel.Registrar) error {
	app.QueueConnection("custom", queue.Connection{Driver: queue.DiscardDriver, Queue: "default"})

	return nil
}

func TestQueueSelectsAPackagesQueueConnection(t *testing.T) {
	options := alerting()
	options.Jobs = []any{alertJob{}}
	options.Packages = []laravel.Package{customQueuePackage{}}

	client := laraveltest.New(t, options, laraveltest.Queue("custom"))
	discarded := httpclienttest.New(client).Respond("*", httpclienttest.Status(200))
	if _, err := queue.Dispatch(client.Context(), alertJob{Text: "Billing API is down"}); err != nil {
		t.Fatal(err)
	}
	discarded.AssertNothingSent()
}

func TestFakeDiskFakesADiskThatConfigureAdds(t *testing.T) {
	root := t.TempDir()
	options := laravel.Options{Configure: func(cfg *config.Config, env *config.Env) {
		cfg.Filesystems.Disks["vault"] = config.LocalDisk{Root: root, Mount: "/vault-files", Public: true}
	}}

	client := laraveltest.New(t, options, laraveltest.FakeDisk("vault"))
	if err := client.Disk("vault").Put(client.Context(), "probe.txt", []byte("probe")); err != nil {
		t.Fatal(err)
	}

	client.Disk("vault").AssertContents("probe.txt", "probe")
	client.Get("/vault-files/probe.txt").AssertOK().AssertSee("probe")
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Errorf("the vault disk's real root holds %v (%v), want nothing", entries, err)
	}
}

func TestQueueOverridesTheConnectionThatConfigureSelects(t *testing.T) {
	options := alerting()
	options.Jobs = []any{alertJob{}}
	options.Configure = func(cfg *config.Config, env *config.Env) {
		cfg.Queue.Default = "sync"
	}

	client := laraveltest.New(t, options, laraveltest.Queue("discard"))
	discarded := httpclienttest.New(client).Respond("*", httpclienttest.Status(200))
	if _, err := queue.Dispatch(client.Context(), alertJob{Text: "Billing API is down"}); err != nil {
		t.Fatal(err)
	}
	discarded.AssertNothingSent()
}
