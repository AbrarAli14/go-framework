package laraveltest

import (
	"context"
	"slices"

	"go.laravel.com/auth"
	"go.laravel.com/auth/social"
	"go.laravel.com/webtest"
)

// ActingAs returns a copy of c whose requests run authenticated as user,
// bypassing passwords, sessions, and route request guards:
//
//	client.ActingAs(&user).Get("/dashboard").AssertOK()
//
// The returned client shares cookies with c. Session operations still work on
// routes using [auth.Session], so the user can log out during a request. Its
// [Client.Context] also carries user for direct calls in tests:
//
//	err := billing.ChargeCart(client.ActingAs(&user).Context())
func (c *Client) ActingAs[U auth.Authenticatable](user *U) *Client {
	return c.WithContext(func(ctx context.Context) context.Context {
		return auth.WithUser(ctx, user)
	})
}

// FakeSocial returns a copy of c that stubs OAuth logins for provider with
// [social.Fake]. Redirects go to https://social.fake/{provider}/authorize, and
// [social.User] in the callback returns profile:
//
//	google := client.FakeSocial(social.Google, &social.Profile{ID: "google-123", Email: "taylor@laravel.com", EmailVerified: true})
//	google.Get("/auth/google/callback").AssertRedirect("/dashboard")
//
// The returned client shares cookies with c.
func (c *Client) FakeSocial(provider social.Provider, profile *social.Profile) *Client {
	return c.WithContext(func(ctx context.Context) context.Context {
		return social.Fake(ctx, provider, profile)
	})
}

// FakeSocialDenied returns a copy of c that stubs OAuth logins for provider
// with [social.FakeDenied] so [social.User] fails with [social.ErrDenied], as
// when a user cancels authorization. The returned client shares cookies with
// c.
func (c *Client) FakeSocialDenied(provider social.Provider) *Client {
	return c.WithContext(func(ctx context.Context) context.Context {
		return social.FakeDenied(ctx, provider)
	})
}

// WithHeader returns a copy of c that includes header key with value on every
// request, matching [webtest.Client.WithHeader] while preserving the
// [*Client] type for chaining with [Client.ActingAs] or [Client.Travel]. The
// returned client shares cookies with c.
func (c *Client) WithHeader(key, value string) *Client {
	return c.with(c.Client.WithHeader(key, value))
}

// WithToken returns a copy of c that sends token as a Bearer token in the
// Authorization header, matching [webtest.Client.WithToken]. The returned
// client shares cookies with c.
func (c *Client) WithToken(token string) *Client {
	return c.with(c.Client.WithToken(token))
}

// From returns a copy of c whose requests set the Referer header to page,
// matching [webtest.Client.From]. The returned client shares cookies with c.
func (c *Client) From(page string) *Client {
	return c.with(c.Client.From(page))
}

// WithIP returns a copy of c whose requests originate from ip, matching
// [webtest.Client.WithIP]. The returned client shares cookies with c.
func (c *Client) WithIP(ip string) *Client {
	return c.with(c.Client.WithIP(ip))
}

// WithCookie returns a copy of c that sends cookie name with value on every
// request, matching [webtest.Client.WithCookie]. The returned client shares
// cookies with c.
func (c *Client) WithCookie(name, value string) *Client {
	return c.with(c.Client.WithCookie(name, value))
}

// WithoutRedirects returns a copy of c that returns redirect responses as-is
// instead of following them, matching [webtest.Client.WithoutRedirects]. The
// returned client shares cookies with c.
func (c *Client) WithoutRedirects() *Client {
	return c.with(c.Client.WithoutRedirects())
}

// WithContext returns a copy of c that applies change to both every request's
// context (as [webtest.Client.WithContext] does) and [Client.Context], so code
// called directly in the test sees the same context values. The returned
// client shares cookies with c.
func (c *Client) WithContext(change func(ctx context.Context) context.Context) *Client {
	clone := *c
	clone.Client = c.Client.WithContext(change)
	clone.contexts = append(slices.Clip(c.contexts), change)

	return &clone
}

func (c *Client) with(client *webtest.Client) *Client {
	clone := *c
	clone.Client = client

	return &clone
}

// NewBrowser returns a client targeting the same test application with its own
// empty cookie jar, as if opening a second browser or device in the same test:
//
//	client.Post("/login", form)
//	phone := client.NewBrowser()
//	phone.Post("/login", form)
//
// The new client shares c's application, database transaction, clock, and
// fakes, but none of c's cookies, headers, context modifiers, or
// [Client.ActingAs] user.
func (c *Client) NewBrowser() *Client {
	clone := *c
	clone.Client = c.Client.NewBrowser()
	clone.contexts = nil

	return &clone
}
