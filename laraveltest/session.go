package laraveltest

import (
	"slices"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/cookie"
	"go.laravel.com/crypt"
	"go.laravel.com/middleware"
	"go.laravel.com/session"
)

// WithSession seeds a new session containing data, stores its session cookie
// on the client's shared cookie jar, and returns c for chaining. Keys support
// dot notation just like [session.Session.Put]:
//
//	client.WithSession(map[string]any{"coupon": "WELCOME10"}).
//		Post("/orders", nil).
//		AssertSessionMissing("coupon")
//
// Because the cookie is written to the shared jar, every client derived from
// the same [New] call sends this session until replaced. WithSession fails the
// test if the application does not include [middleware.StartSession] or uses
// the cookie session driver instead of a server-side store (such as the memory
// store configured by [Config]).
func (c *Client) WithSession(data map[string]any) *Client {
	c.t.Helper()

	switch {
	case !c.sessions.found:
		c.t.Fatal("laraveltest: WithSession needs the StartSession middleware, which the web middleware group starts with")
	case c.sessions.store == nil:
		c.t.Fatal("laraveltest: WithSession needs a session store, but SESSION_DRIVER is cookie: test with the memory driver, which laraveltest.Config sets")
	}

	s := session.New("", nil)
	for key, value := range data {
		s.Put(key, value)
	}

	encrypter, err := crypt.New(c.cfg.App.Key, c.cfg.App.Cipher, c.cfg.App.PreviousKeys...)
	if err != nil {
		c.t.Fatal(err)
	}
	payload := s.Encode()
	if c.cfg.Session.Encrypt {
		payload = []byte(encrypter.EncryptString(string(payload)))
	}
	if err := c.sessions.store.Write(c.Context(), s.ID(), payload, session.Write{}); err != nil {
		c.t.Fatal(err)
	}

	value := s.ID()
	if c.sessions.encrypted(c.cfg) {
		value = cookie.Encrypt(encrypter, c.cfg.Session.Cookie, value)
	}
	c.Client.SetCookie(c.cfg.Session.Cookie, value)

	return c
}

// sessionMiddleware is what WithSession needs to know about the
// application's web middleware.
type sessionMiddleware struct {
	// found reports whether the middleware starts sessions, and store is
	// where StartSession keeps them, or nil for cookie sessions.
	found bool
	store session.Store
	// encryptCookies is the middleware that encrypts cookies, if any.
	encryptCookies *middleware.EncryptCookies
}

// capture returns an Options.Middleware that runs change, then records the
// session middleware the application ends up with.
func (s *sessionMiddleware) capture(change func(m *laravel.Middleware, cfg *config.Config)) func(m *laravel.Middleware, cfg *config.Config) {
	return func(m *laravel.Middleware, cfg *config.Config) {
		if change != nil {
			change(m, cfg)
		}

		for _, mw := range slices.Concat(m.Global, m.Web) {
			switch mw := mw.(type) {
			case middleware.StartSession:
				s.found, s.store = true, mw.Store
			case *middleware.StartSession:
				s.found, s.store = true, mw.Store
			case middleware.EncryptCookies:
				s.encryptCookies = &mw
			case *middleware.EncryptCookies:
				s.encryptCookies = mw
			}
		}
	}
}

func (s sessionMiddleware) encrypted(cfg *config.Config) bool {
	return s.encryptCookies != nil && !slices.Contains(s.encryptCookies.Except, cfg.Session.Cookie)
}
