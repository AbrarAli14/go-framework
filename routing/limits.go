package routing

import (
	"cmp"
	"fmt"
	"time"

	"go.laravel.com/web"
)

// defaultTimeout is how long a route may take to answer unless it or its
// router says otherwise.
const defaultTimeout = 30 * time.Second

// noTimeout marks a route that may take as long as it likes. Zero is taken:
// it means the route inherits its router's timeout.
const noTimeout time.Duration = -1

// Limits returns a derived [Router] that overrides request body limits for
// routes registered through it. Zero fields inherit the current limit, and
// [web.NoLimit] (or any negative value) removes the limit:
//
//	uploads := route.Limits(web.Limits{Uploads: 512 << 20})
//	uploads.Post("/videos", videos.Store)
func (rt *Router) Limits(limits web.Limits) *Router {
	scoped := rt.derive()
	scoped.scope.limits = override(rt.scope.limits, limits)

	return scoped
}

// Timeout returns a derived [Router] whose routes respond with 503 Service
// Unavailable if they exceed timeout. Pass zero or a negative duration to
// disable the timeout.
func (rt *Router) Timeout(timeout time.Duration) *Router {
	scoped := rt.derive()
	scoped.scope.timeout = normalizeTimeout(timeout)

	return scoped
}

// Limits overrides request body limits for this route. Zero fields inherit the
// router's limit, and [web.NoLimit] (or any negative value) removes the limit.
func (route *Route) Limits(limits web.Limits) *Route {
	route.limits = override(route.limits, limits)

	return route
}

// Timeout overrides the handler timeout for this route, responding with 503
// Service Unavailable if exceeded. Pass zero or a negative duration to disable
// the timeout, such as for long downloads or event streams.
//
// When the timeout fires, Laravel cancels the request context. Pass r to
// blocking calls so your handler stops promptly on cancellation.
func (route *Route) Timeout(timeout time.Duration) *Route {
	route.timeout = normalizeTimeout(timeout)

	return route
}

func normalizeTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return noTimeout
	}

	return timeout
}

// override returns base with the fields that limits sets.
func override(base, limits web.Limits) web.Limits {
	return web.Limits{
		Body:    cmp.Or(limits.Body, base.Body),
		Uploads: cmp.Or(limits.Uploads, base.Uploads),
		Fields:  cmp.Or(limits.Fields, base.Fields),
		Files:   cmp.Or(limits.Files, base.Files),
	}
}

// within returns handler, answering with a 503 when it takes longer than
// the route's timeout or is still running at the server's shutdown deadline.
func (route *Route) within(handler web.Handler) web.Handler {
	timeout := cmp.Or(route.timeout, defaultTimeout)
	if timeout == noTimeout {
		return handler
	}

	return handler.Within(timeout, fmt.Errorf("routing: %s took longer than %s to answer", route, timeout))
}
