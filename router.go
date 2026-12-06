package laravel

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/workflow"
)

// newRouter returns the application's router: the web, API, and bare
// routes and channels of its packages, then its own, each group behind its
// middleware, followed by Laravel's routes for storage disks, workflows,
// static files, and the packages' assets.
func newRouter(cfg *config.Config, m *Middleware, packages *Registrar, options Options) *routing.Router {
	router := routing.New()
	webRoutes, apiRoutes := slices.Clone(packages.web), slices.Clone(packages.api)
	if options.Routes.Web != nil {
		webRoutes = append(webRoutes, options.Routes.Web)
	}
	if options.Routes.API != nil {
		apiRoutes = append(apiRoutes, options.Routes.API)
	}
	webGroup := router.Middleware(m.Web...)
	for _, routes := range webRoutes {
		routes(webGroup, cfg)
	}
	if len(apiRoutes) > 0 {
		prefix := "/" + strings.Trim(cmp.Or(options.Routes.APIPrefix, "/api"), "/")
		api := router.Prefix(prefix).Middleware(m.API...).JSON()
		for _, routes := range apiRoutes {
			routes(api, cfg)
		}
		// A path under the prefix that matches no route is a JSON 404, as the
		// errors of matched API routes are. A fallback of the app's own
		// comes first.
		api.Fallback(notFound)
	}
	for _, routes := range packages.bare {
		routes(router, cfg)
	}
	if options.Routes.Bare != nil {
		options.Routes.Bare(router, cfg)
	}

	channelRoutes := slices.Clone(packages.channels)
	if options.Routes.Channels != nil {
		channelRoutes = append(channelRoutes, options.Routes.Channels)
	}
	if len(channelRoutes) > 0 {
		channels := &routing.Channels{}
		for _, routes := range channelRoutes {
			routes(channels)
		}
		webGroup.Post("/broadcasting/auth", channels.Authorize)
	}
	mountDisks(router, cfg.Filesystems)
	if len(packages.workflows)+len(options.Workflows) > 0 {
		workflow.Routes(router)
	}

	router.Static(cfg.App.PublicPath())
	for namespace, files := range packages.assets {
		router.Assets(namespace, files)
	}

	return router
}

// hiddenByHealth reports the routes that the health check answers in place
// of, since it runs before routing.
func hiddenByHealth(router *routing.Router, health string) error {
	var hidden []error
	for _, route := range router.Routes() {
		answersGet := len(route.Methods) == 0 || slices.Contains(route.Methods, http.MethodGet) || slices.Contains(route.Methods, http.MethodHead)
		if route.URI == health && answersGet {
			methods := cmp.Or(strings.Join(route.Methods, "|"), "ANY")
			hidden = append(hidden, fmt.Errorf("laravel: %s %s can't be reached, since the health check answers %s: give one of them another path", methods, health, health))
		}
	}

	return errors.Join(hidden...)
}

func notFound(*web.Request) *web.Response {
	return web.Abort(http.StatusNotFound)
}
