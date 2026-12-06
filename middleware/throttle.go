package middleware

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/auth"
	"go.laravel.com/rate"
	"go.laravel.com/web"
)

// Throttle limits how many requests each client can make to a route or group,
// tracking counts in the application's cache via [rate.Attempt]:
//
//	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(60)}).
//		Post("/messages", messages.Store)
//
// Signed-in users are keyed by user ID across all devices and IP addresses.
// Guests are keyed by IP address as resolved by trusted proxies. Because user
// identity comes from [auth.Session] or [auth.Via], attach Throttle after
// [auth.Via] on routes that use a request guard.
//
// Requests over the limit do not reach the handler and instead receive a 429
// Too Many Requests response with a Retry-After header. Every response
// includes X-RateLimit-Limit and X-RateLimit-Remaining headers. Routes with
// identical limits share a client's counter unless their throttles specify
// different Bucket values.
type Throttle struct {
	// Limit is the primary rate limit for each client. The zero [rate.Limit]
	// defaults to 60 requests per minute.
	Limit rate.Limit
	// And specifies additional limits that each request must also satisfy,
	// such as rate.PerDay(1000) alongside a per-minute Limit. If any limit is
	// exceeded, the request consumes no capacity from any of them.
	And []rate.Limit
	// Bucket isolates a route or group under its own counter instead of
	// sharing counters with other routes that have the same limits. Because
	// the bucket name identifies the counter without encoding the limits,
	// usage carries over when a client's limit changes (such as a plan
	// upgrade).
	Bucket string
	// By overrides the default user or IP key with a custom rate-limit key,
	// such as "team:42" to share one limit across an entire team.
	By string
	// Global shares a single counter across all clients instead of tracking
	// each client separately, taking precedence over By. Pair Global with a
	// Bucket name so unrelated global throttles do not share a counter.
	Global bool
}

// ThrottlePerSecond returns a [Throttle] allowing max requests per second.
func ThrottlePerSecond(max int) Throttle { return Throttle{Limit: rate.PerSecond(max)} }

// ThrottlePerMinute returns a [Throttle] allowing max requests per minute.
func ThrottlePerMinute(max int) Throttle { return Throttle{Limit: rate.PerMinute(max)} }

// ThrottlePerHour returns a [Throttle] allowing max requests per hour.
func ThrottlePerHour(max int) Throttle { return Throttle{Limit: rate.PerHour(max)} }

// ThrottlePerDay returns a [Throttle] allowing max requests per day.
func ThrottlePerDay(max int) Throttle { return Throttle{Limit: rate.PerDay(max)} }

// ThrottlePer returns a [Throttle] allowing max requests per window.
func ThrottlePer(max int, every time.Duration) Throttle { return Throttle{Limit: rate.Per(max, every)} }

// WithBucket returns a copy of m isolated under the named bucket.
func (m Throttle) WithBucket(name string) Throttle {
	m.Bucket = name

	return m
}

// WithKey returns a copy of m that counts requests under the custom key by
// instead of the signed-in user or client IP.
func (m Throttle) WithKey(by string) Throttle {
	m.By = by

	return m
}

// WithLimits returns a copy of m enforcing additional rate limits alongside
// m.Limit.
func (m Throttle) WithLimits(limits ...rate.Limit) Throttle {
	m.And = slices.Concat(m.And, limits)

	return m
}

// Globally returns a copy of m sharing a single counter across all clients.
func (m Throttle) Globally() Throttle {
	m.Global = true

	return m
}

// Handle checks the request against m.Limit and m.And, fails with
// [*rate.TooManyAttemptsError] when exceeded, or runs next and attaches
// X-RateLimit-Limit and X-RateLimit-Remaining headers to the response.
func (m Throttle) Handle(r *web.Request, next web.Next) *web.Response {
	limit := m.Limit
	if limit == (rate.Limit{}) {
		limit = rate.PerMinute(60)
	}

	quota, err := rate.Attempt(r, m.key(r, limit), limit, m.And...)
	if err != nil {
		return web.Fail(err)
	}

	res := next(r)

	// An inner throttle, or the handler's own rate limit, may have left
	// fewer requests than this one, and the client should see the fewest.
	if reported, err := strconv.Atoi(res.Header.Get("X-RateLimit-Remaining")); err == nil && reported <= quota.Remaining {
		return res
	}
	res.Header.Set("X-RateLimit-Limit", strconv.Itoa(quota.Limit))
	res.Header.Set("X-RateLimit-Remaining", strconv.Itoa(quota.Remaining))

	return res
}

// key names whose requests count together.
func (m Throttle) key(r *web.Request, limit rate.Limit) string {
	var key strings.Builder
	key.WriteString("throttle")
	if m.Bucket != "" {
		key.WriteString("|bucket:")
		key.WriteString(strconv.Quote(m.Bucket))
	} else {
		key.WriteByte(':')
		key.WriteString(limit.String())
		for _, more := range m.And {
			key.WriteByte(':')
			key.WriteString(more.String())
		}
	}
	switch {
	case m.Global:
		key.WriteString("|global")
	case m.By != "":
		key.WriteString("|by:")
		key.WriteString(strconv.Quote(m.By))
	default:
		if user := auth.ID(r); user != "" {
			key.WriteString("|user:")
			key.WriteString(user)
		} else {
			key.WriteString("|ip:")
			key.WriteString(r.IP())
		}
	}

	return key.String()
}
