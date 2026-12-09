package auth

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"

	"go.laravel.com/cookie"
	"go.laravel.com/crypt"
	"go.laravel.com/hash"
	"go.laravel.com/internal/authguard"
	"go.laravel.com/internal/scope"
	"go.laravel.com/session"
	"go.laravel.com/validation"
	"go.laravel.com/web"
)

const (
	// rememberCookie holds a remembered user's ID, remember token, and
	// password fingerprint.
	rememberCookie = "remember_web"
	// fingerprintKey is the session key of the logged-in user's password
	// fingerprint, next to [session.UserIDKey].
	fingerprintKey = "_auth.web.fingerprint"
	failed         = "These credentials do not match our records."
)

// Session is a middleware that authenticates users through the HTTP session.
// Append it to the web middleware group after StartSession, parameterized by
// your user type:
//
//	Middleware: func(m *laravel.Middleware, cfg *config.Config) {
//		m.Web.Append(auth.Session[models.User]{})
//	},
//
// Session resolves users through the [Users] provider registered for U in
// laravel.Options.Users, falling back to [ModelUsers] when none is registered.
//
// The session stores both the user's ID and a signed fingerprint of their
// password hash, so changing a password invalidates all other sessions. When a
// user logs in with remember enabled, Session also issues a 400-day encrypted
// cookie that restores their session after it expires.
//
// Session loads the authenticated user before the handler runs so subsequent
// reads with [User] or r.User cannot fail. Any database error during loading
// fails the request immediately.
type Session[U Authenticatable] struct {
	// Username is the login identifier field used for failed [Attempt]
	// validation errors and as the default [ModelUsers] lookup column. An empty
	// string defaults to "email".
	Username string
}

// Handle loads the session user or remember cookie, attaches the auth guard to
// r, invokes next, and queues any remember-cookie update on the response.
func (m Session[U]) Handle(r *web.Request, next web.Next) *web.Response {
	if !r.HasSession() {
		return web.Fail(fmt.Errorf("auth: Session[%s] needs a session: append it to the web middleware group, after StartSession", typeName[U]()))
	}
	username := cmp.Or(m.Username, "email")
	accounts, err := newAccounts[U](r, username)
	if err != nil {
		return web.Fail(err)
	}
	g := &guard[U]{accounts: accounts, username: username, session: r.Session()}
	if sent, err := r.Cookie(rememberCookie); err == nil {
		var parsed remembered
		if json.Unmarshal([]byte(sent.Value), &parsed) == nil {
			g.sent = &parsed
		}
	}
	user, acting := actingAs[U](r.Context())
	if !acting {
		// The user loads before the handler runs, so a failed query fails
		// the request here and reading the user later can't fail.
		if user, err = g.load(r.Context()); err != nil {
			return web.Fail(err)
		}
	}
	g.acting = acting
	g.set(user)

	res := next(r.WithContext(authguard.With(r.Context(), g)))

	if c := g.queuedCookie(); c != nil {
		res.WithCookie(c)
	}

	return res
}

// Attempt verifies login (such as an email address) and password, logs the
// user into the session, and optionally issues a remember cookie when remember
// is true:
//
//	if err := auth.Attempt(r, form.Email, form.Password, form.Remember); err != nil {
//		return web.Fail(err)
//	}
//
//	return auth.RedirectIntended("/dashboard")
//
// If credentials do not match, Attempt returns a [*web.InputError] with "These
// credentials do not match our records." attached to [Session.Username]
// ("email" by default), so browsers redirect back to the login form. Checking a
// wrong password takes the same time as an unknown identifier.
//
// On success, Attempt regenerates the session ID and upgrades the stored
// password hash if its bcrypt cost factor differs from BCRYPT_ROUNDS. Attempt
// returns an error on routes without [Session], and panics if r has no
// authentication guard.
func Attempt(r *web.Request, login, password string, remember bool) error {
	return currentOf(r.Context()).attempt(r.Context(), login, password, remember)
}

// Validate verifies login and password and returns the matching user without
// starting a session, or nil if the credentials do not match. Pair Validate
// with [Login] when you need custom handling for failed attempts or multi-step
// sign-in flows. Validate upgrades outdated password hashes and works on both
// session and stateless routes using the application's configured [Users]
// provider.
func Validate[U Authenticatable](r *web.Request, login, password string) (*U, error) {
	if g, ok := authguard.Find(r.Context()).(*guard[U]); ok && g.session != nil {
		return g.accounts.validate(r.Context(), login, password)
	}

	return accounts[U]{users: usersOf[U](r, "email"), hasher: hash.From(r)}.validate(r.Context(), login, password)
}

// Login authenticates an existing user into the session without checking a
// password, such as immediately after registration or social login. When
// remember is true, Login also issues a remember cookie. It returns an error
// on routes without [Session], and panics if r has no authentication guard for
// type U.
func Login[U Authenticatable](r *web.Request, user *U, remember bool) error {
	return guardOf[U](r.Context()).login(r.Context(), user, remember)
}

// Logout signs the current user out, rotates their remember token to
// invalidate remember cookies on all devices, clears the remember cookie on
// the response, and invalidates the session (regenerating its ID and CSRF
// token). It returns an error on routes without [Session], and panics if r has
// no authentication guard.
func Logout(r *web.Request) error {
	return currentOf(r.Context()).logout(r.Context())
}

// CheckPassword reports whether password matches the authenticated user's
// stored bcrypt hash. It returns false for guests and panics if r has no
// authentication guard.
func CheckPassword(r *web.Request, password string) bool {
	return currentOf(r.Context()).checkPassword(password)
}

// UpdatePassword hashes password and stores it for the authenticated user. The
// current session stays signed in while every other session and remember cookie
// stops working. Session stores that track sessions by user ID (such as the
// database driver) also delete the user's other sessions immediately. Calling
// UpdatePassword with the user's current password still generates a new hash
// and logs out other devices. It returns [ErrUnauthenticated] for a guest, an
// error on routes without [Session], and panics if r has no authentication
// guard.
func UpdatePassword(r *web.Request, password string) error {
	return currentOf(r.Context()).updatePassword(r.Context(), password)
}

// accounts finds and updates users of type U, and signs and hashes for
// them.
type accounts[U Authenticatable] struct {
	users Users[U]
	// signer signs password fingerprints and reset tokens.
	signer signer
	hasher hash.Hasher
}

// usersOf returns the application's Users for U, or else ModelUsers that
// finds users by the username column.
func usersOf[U Authenticatable](ctx context.Context, username string) Users[U] {
	if app, ok := scope.Find[interface {
		Users(user reflect.Type) (any, bool)
	}](ctx); ok {
		if users, ok := app.Users(reflect.TypeFor[U]()); ok {
			return users.(Users[U])
		}
	}

	return ModelUsers[U]{Username: username}
}

// accountsOf returns the accounts that password resets and email
// verification use: those of the request's auth.Session, or else the
// application's Users with its keys and hasher, on routes that auth.Via
// authenticates or that have no authentication.
func accountsOf[U Authenticatable](r *web.Request) (accounts[U], error) {
	if g, ok := authguard.Find(r).(*guard[U]); ok && g.session != nil {
		return g.accounts, nil
	}

	return newAccounts[U](r, "email")
}

func newAccounts[U Authenticatable](r *web.Request, username string) (accounts[U], error) {
	encrypter, err := crypt.From(r)
	if err != nil {
		return accounts[U]{}, err
	}

	return accounts[U]{users: usersOf[U](r, username), signer: encrypter.Keys(), hasher: hash.From(r)}, nil
}

// validate returns the user whose login and password match, or nil. A user
// whose hash has other rounds than BCRYPT_ROUNDS gets a new one.
func (a accounts[U]) validate(ctx context.Context, login, password string) (*U, error) {
	user, err := a.users.FindForLogin(ctx, login)
	if err != nil {
		return nil, err
	}
	hashed := ""
	if user != nil {
		hashed = (*user).AuthPassword()
	}
	if !a.hasher.CheckLogin(password, hashed) {
		return nil, nil
	}

	if a.hasher.NeedsRehash(hashed) && len(password) <= hash.MaxBytes {
		rehashed, err := a.hasher.Make(password)
		if err != nil {
			return nil, err
		}
		if err := a.users.UpdatePassword(ctx, user, rehashed); err != nil {
			return nil, err
		}

		return a.users.Find(ctx, (*user).AuthIdentifier())
	}

	return user, nil
}

// remembered is the remember cookie's value.
type remembered struct {
	ID          string `json:"id"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
}

// guard is one request's authentication for users of type U.
type guard[U Authenticatable] struct {
	// accounts is the zero value on a guard that auth.Via or WithUser made.
	accounts[U]
	username string
	// session is nil when a request guard authenticated the user on a
	// route without a session.
	session *session.Session
	// sent is the remember cookie the browser sent, or nil.
	sent *remembered
	// acting reports whether WithUser logged the user in, rather than the
	// session or a request guard.
	acting bool

	mu   sync.Mutex
	user *U
	// token is the remember token this request's cookie holds, or "".
	token string
	// queued is the remember cookie this request sets or forgets, or nil.
	queued *http.Cookie
}

func (g *guard[U]) currentUser() *U {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.user == nil {
		return nil
	}
	copied := *g.user

	return &copied
}

// load finds the user whose ID the session holds, or else the one the
// remember cookie names.
func (g *guard[U]) load(ctx context.Context) (*U, error) {
	if id, ok := g.session.Value[string](session.UserIDKey); ok {
		fingerprint, _ := g.session.Value[string](fingerprintKey)
		user, err := g.users.Find(ctx, id)
		if err != nil {
			return nil, err
		}
		if user != nil && g.fingerprintMatches(user, fingerprint) {
			return user, nil
		}

		// The user is gone, or their password changed since this session
		// logged in.
		g.session.Invalidate()
		g.forgetRememberCookie()

		return nil, nil
	}

	if g.sent == nil {
		return nil, nil
	}
	user, err := g.users.Find(ctx, g.sent.ID)
	if err != nil {
		return nil, err
	}
	if user == nil || !g.rememberedBy(user, g.sent) {
		g.forgetRememberCookie()

		return nil, nil
	}

	g.startSession(user)
	g.mu.Lock()
	g.token = g.sent.Token
	g.mu.Unlock()

	return user, nil
}

func (g *guard[U]) rememberedBy(user *U, sent *remembered) bool {
	token := (*user).AuthRememberToken()
	matches := token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(sent.Token)) == 1

	return matches && g.fingerprintMatches(user, sent.Fingerprint)
}

// User returns a copy of the logged-in user, as a *U, for Request.User. The
// Session middleware loaded it before the handler ran.
func (g *guard[U]) User() any {
	return g.currentUser()
}

func (g *guard[U]) set(user *U) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.user = user
}

func (g *guard[U]) userType() string {
	return typeName[U]()
}

func (g *guard[U]) userID() string {
	g.mu.Lock()
	user := g.user
	g.mu.Unlock()

	if user == nil {
		return ""
	}

	return (*user).AuthIdentifier()
}

func (g *guard[U]) attempt(ctx context.Context, login, password string, remember bool) error {
	if err := g.requireSession("Attempt"); err != nil {
		return err
	}
	user, err := g.accounts.validate(ctx, login, password)
	if err != nil {
		return err
	}
	if user == nil {
		return &web.InputError{Fields: validation.Errors{{Field: g.username, Messages: []string{failed}}}}
	}

	return g.login(ctx, user, remember)
}

func (g *guard[U]) login(ctx context.Context, user *U, remember bool) error {
	if err := g.requireSession("Login"); err != nil {
		return err
	}

	if remember {
		token := (*user).AuthRememberToken()
		if token == "" {
			token = newToken()
			if err := g.users.UpdateRememberToken(ctx, user, token); err != nil {
				return err
			}
		}
		g.queueRememberCookie(user, token)
	}

	g.startSession(user)
	copied := *user
	g.set(&copied)

	return nil
}

func (g *guard[U]) logout(ctx context.Context) error {
	if err := g.requireSession("Logout"); err != nil {
		return err
	}
	// A new remember token logs out the user's remember cookies on every
	// device.
	if user := g.currentUser(); user != nil {
		if err := g.users.UpdateRememberToken(ctx, user, newToken()); err != nil {
			return err
		}
	}
	g.forgetRememberCookie()
	g.session.Invalidate()

	g.mu.Lock()
	g.user, g.token = nil, ""
	g.mu.Unlock()

	return nil
}

func (g *guard[U]) checkPassword(password string) bool {
	user := g.currentUser()

	return user != nil && hash.Check(password, (*user).AuthPassword())
}

func (g *guard[U]) updatePassword(ctx context.Context, password string) error {
	if err := g.requireSession("UpdatePassword"); err != nil {
		return err
	}
	user := g.currentUser()
	if user == nil {
		return ErrUnauthenticated
	}
	hashed, err := g.hasher.Make(password)
	if err != nil {
		return err
	}
	if err := g.users.UpdatePassword(ctx, user, hashed); err != nil {
		return err
	}

	fresh, err := g.users.Find(ctx, (*user).AuthIdentifier())
	if err != nil {
		return err
	}
	if fresh == nil {
		return g.logout(ctx)
	}

	// The new fingerprint keeps this session logged in and ends the others.
	g.startSession(fresh)
	g.session.DestroyOtherSessions((*fresh).AuthIdentifier())
	if token := g.rememberToken(fresh); token != "" {
		g.queueRememberCookie(fresh, token)
	}
	g.set(fresh)

	return nil
}

func (g *guard[U]) emailVerified() (verified, loggedIn bool) {
	user := g.currentUser()
	if user == nil {
		return false, false
	}

	verifiable, ok := any(*user).(MustVerifyEmail)
	if !ok {
		panic(fmt.Sprintf("auth: RequireVerifiedEmail reads whether %s verified their email, but %[1]s doesn't implement auth.MustVerifyEmail: add HasVerifiedEmail and EmailForVerification methods with value receivers", typeName[U]()))
	}

	return verifiable.HasVerifiedEmail(), true
}

// startSession gives the session a new ID, so one an attacker planted stops
// working, and stores the user in it.
func (g *guard[U]) startSession(user *U) {
	g.session.Regenerate()
	g.session.Put(session.UserIDKey, (*user).AuthIdentifier())
	g.session.Put(fingerprintKey, g.fingerprint(user))
}

// rememberToken returns the remember token this request's cookie holds for
// the user, or "".
func (g *guard[U]) rememberToken(user *U) string {
	g.mu.Lock()
	token := g.token
	g.mu.Unlock()
	if token != "" {
		return token
	}

	if g.sent != nil && g.sent.ID == (*user).AuthIdentifier() && g.sent.Token == (*user).AuthRememberToken() {
		return g.sent.Token
	}

	return ""
}

func (g *guard[U]) queueRememberCookie(user *U, token string) {
	value, _ := json.Marshal(remembered{ID: (*user).AuthIdentifier(), Token: token, Fingerprint: g.fingerprint(user)})

	g.mu.Lock()
	defer g.mu.Unlock()

	g.token = token
	g.queued = cookie.Forever(rememberCookie, string(value))
}

func (g *guard[U]) forgetRememberCookie() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.sent != nil || g.token != "" {
		g.queued = cookie.Forget(rememberCookie)
	}
}

func (g *guard[U]) queuedCookie() *http.Cookie {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.queued
}

func (g *guard[U]) requireSession(operation string) error {
	if g.session != nil {
		return nil
	}

	return fmt.Errorf("auth: %s needs a session, but this request's user came from a request guard or auth.WithUser: use it on routes that run auth.Session", operation)
}

// fingerprint signs the user's password hash, so a session or remember
// cookie stops working once the hash changes.
func (g *guard[U]) fingerprint(user *U) string {
	return g.signer.sign((*user).AuthPassword())
}

func (g *guard[U]) fingerprintMatches(user *U, fingerprint string) bool {
	return g.signer.verify((*user).AuthPassword(), fingerprint)
}

// A signer holds the application's keys, the current key first. It signs
// with the current key and accepts a signature from any key, so signatures
// keep working after the key rotates.
type signer [][]byte

func (s signer) sign(value string) string {
	return hmacSHA256(s[0], value)
}

func (s signer) verify(value, signature string) bool {
	return slices.ContainsFunc(s, func(key []byte) bool {
		return hmac.Equal([]byte(hmacSHA256(key, value)), []byte(signature))
	})
}

func hmacSHA256(key []byte, value string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))

	return hex.EncodeToString(mac.Sum(nil))
}

func newToken() string {
	return rand.Text() + rand.Text()
}
