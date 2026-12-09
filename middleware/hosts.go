package middleware

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"go.laravel.com/config"
	"go.laravel.com/web"
)

// TrustHosts rejects requests whose Host header does not match an allowed host
// with a 400 Bad Request response. Without TrustHosts, a forged Host header
// can poison generated URLs, such as password-reset links.
//
// Host checks are skipped in the local and testing environments.
type TrustHosts struct {
	// Hosts lists trusted host patterns: "example.com" matches that exact
	// host, "*.example.com" matches any subdomain, and "*" matches every host.
	// When empty, TrustHosts trusts the host in APP_URL and its subdomains. On
	// Laravel Cloud, it also trusts every host that Laravel Cloud routes to the
	// application, but not a host from X-Forwarded-Host.
	Hosts []string
}

// Handle aborts with 400 Bad Request when r's host isn't trusted.
func (m TrustHosts) Handle(r *web.Request, next web.Next) *web.Response {
	cfg := config.From(r)
	if cfg.App.Env == config.Local || cfg.App.Env == config.Testing {
		return next(r)
	}
	// Laravel Cloud routes only the environment's own domains here, but the
	// visitor may still forge X-Forwarded-Host.
	if cfg.App.Cloud && len(m.Hosts) == 0 && r.Header.Get("X-Forwarded-Host") == "" {
		return next(r)
	}

	host := strings.ToLower(r.Hostname())
	if !m.trusts(host, cfg.App.URL) {
		return web.Abortf(http.StatusBadRequest, "The host `%s` isn't trusted.", host)
	}

	return next(r)
}

func (m TrustHosts) trusts(host, appURL string) bool {
	patterns := m.Hosts
	if len(patterns) == 0 {
		app := appHost(appURL)
		return app == "*" || host == app || isSubdomain(host, app)
	}

	return slices.ContainsFunc(patterns, func(pattern string) bool {
		pattern = strings.ToLower(pattern)
		if parent, ok := strings.CutPrefix(pattern, "*."); ok {
			return isSubdomain(host, parent)
		}

		return pattern == "*" || pattern == host
	})
}

// appHost returns the lowercase host of appURL, parsing each URL once.
func appHost(appURL string) string {
	if host, ok := appHosts.Load(appURL); ok {
		return host.(string)
	}
	var host string
	if parsed, err := url.Parse(appURL); err == nil {
		host = strings.ToLower(parsed.Hostname())
	}
	appHosts.Store(appURL, host)

	return host
}

// appHosts holds the host of each APP_URL that appHost has parsed.
var appHosts sync.Map

func isSubdomain(host, parent string) bool {
	subdomain, ok := strings.CutSuffix(host, "."+parent)

	return ok && subdomain != "" && parent != ""
}
