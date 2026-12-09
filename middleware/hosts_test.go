package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.laravel.com/config"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func TestOnlyTrustedHostsAreAnswered(t *testing.T) {
	home := func(route *routing.Router) { route.Get("/", text("home")) }

	for _, test := range []struct {
		trust  middleware.TrustHosts
		host   string
		status int
	}{
		{middleware.TrustHosts{}, "example.com", http.StatusOK},
		{middleware.TrustHosts{}, "EXAMPLE.com:8080", http.StatusOK},
		{middleware.TrustHosts{}, "app.example.com", http.StatusOK},
		{middleware.TrustHosts{}, "evil.test", http.StatusBadRequest},
		{middleware.TrustHosts{}, "evilexample.com", http.StatusBadRequest},
		{middleware.TrustHosts{Hosts: []string{"shop.test", "*.Shop.test"}}, "shop.test", http.StatusOK},
		{middleware.TrustHosts{Hosts: []string{"shop.test", "*.Shop.test"}}, "eu.shop.test", http.StatusOK},
		{middleware.TrustHosts{Hosts: []string{"shop.test", "*.Shop.test"}}, "example.com", http.StatusBadRequest},
		{middleware.TrustHosts{Hosts: []string{"*.shop.test"}}, "shop.test", http.StatusBadRequest},
		{middleware.TrustHosts{Hosts: []string{"*"}}, "evil.test", http.StatusOK},
	} {
		cfg := settings()
		cfg.App.Env = config.Production
		cfg.App.URL = "https://example.com"

		res := serve(t, cfg, home, test.trust).Do(httptest.NewRequest(http.MethodGet, "http://"+test.host+"/", nil))
		if res.Status != test.status {
			t.Errorf("%+v answered %s with a %d, want %d", test.trust, test.host, res.Status, test.status)
		}
	}
}

func TestEveryRoutedHostIsTrustedOnLaravelCloudUnlessHostsAreListed(t *testing.T) {
	for _, test := range []struct {
		trust         middleware.TrustHosts
		host          string
		forwardedHost string
		status        int
	}{
		{middleware.TrustHosts{}, "other.test", "", http.StatusOK},
		{middleware.TrustHosts{}, "example.com", "evil.test", http.StatusBadRequest},
		{middleware.TrustHosts{Hosts: []string{"shop.test"}}, "other.test", "", http.StatusBadRequest},
	} {
		cfg := settings()
		cfg.App.Env = config.Production
		cfg.App.URL = "https://example.com"
		cfg.App.Cloud = true
		router := routing.New()
		router.Get("/", text("home"))
		handler, err := router.Handler()
		if err != nil {
			t.Fatal(err)
		}
		kernel := newKernel(cfg, handler.Through(test.trust), router.Lookup)
		kernel.Proxies, _ = web.ParseProxies("*")

		req := httptest.NewRequest(http.MethodGet, "http://"+test.host+"/", nil)
		if test.forwardedHost != "" {
			req.Header.Set("X-Forwarded-Host", test.forwardedHost)
		}
		res := webtest.New(t, kernel).Do(req)
		if res.Status != test.status {
			t.Errorf("%+v answered %s forwarded for %q on Laravel Cloud with a %d, want %d", test.trust, test.host, test.forwardedHost, res.Status, test.status)
		}
	}
}

func TestAnUntrustedHostIsNamed(t *testing.T) {
	cfg := settings()
	cfg.App.Env = config.Production
	cfg.App.URL = "https://example.com"
	client := serve(t, cfg, func(route *routing.Router) {}, middleware.TrustHosts{})

	client.WithHeader("Accept", "application/json").
		Do(httptest.NewRequest(http.MethodGet, "http://evil.test/", nil)).
		AssertStatus(http.StatusBadRequest).
		AssertJSON(map[string]any{"message": "The host `evil.test` isn't trusted."})
}

func TestHostsAreNotCheckedInLocalAndTesting(t *testing.T) {
	for _, env := range []config.Environment{config.Local, config.Testing} {
		cfg := settings()
		cfg.App.Env = env
		cfg.App.URL = "https://example.com"
		client := serve(t, cfg, func(route *routing.Router) { route.Get("/", text("home")) }, middleware.TrustHosts{})

		client.Do(httptest.NewRequest(http.MethodGet, "http://evil.test/", nil)).AssertOK()
	}
}
