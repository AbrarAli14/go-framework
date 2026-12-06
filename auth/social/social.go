// Package social authenticates users through Google, GitHub, Microsoft, and
// the providers an application adds, using OAuth and OpenID Connect.
//
// [Redirect] starts the login flow by sending the user to the provider, and
// [User] validates the callback and returns the user's [Profile]. Your
// application then finds or creates its local user record from the profile and
// signs them in with auth.Login.
//
// Both routes require a session, so register them in the web middleware group:
//
//	route.Get("/auth/{provider}/redirect", func(r *web.Request) *web.Response {
//		return social.Redirect(r, social.Provider(r.PathValue("provider")))
//	})
//	route.Get("/auth/{provider}/callback", func(r *web.Request) *web.Response {
//		profile, err := social.User(r, social.Provider(r.PathValue("provider")))
//		if err != nil {
//			return web.Fail(err)
//		}
//		// Find or create the user by profile.Provider and profile.ID, then
//		// sign them in with auth.Login.
//	})
//
// An application adds other providers, such as GitLab or Okta, as [OAuth2]
// providers in laravel.Options.SocialProviders.
package social

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/inertia"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

// Provider names a social authentication provider: [Google], [GitHub],
// [Microsoft], or an [OAuth2] provider the application or a package adds.
// Converting a route parameter directly to Provider is safe, because
// [Redirect] and [User] reject any other name with HTTP 404.
type Provider string

const (
	// Google authenticates Google accounts through OpenID Connect.
	Google Provider = "google"
	// GitHub authenticates GitHub accounts through OAuth.
	GitHub Provider = "github"
	// Microsoft authenticates Microsoft work, school, and personal accounts
	// through OpenID Connect.
	Microsoft Provider = "microsoft"
)

// Profile holds the identity and tokens returned by a [Provider] after a
// successful social login.
type Profile struct {
	// Provider is the provider that authenticated the user.
	Provider Provider
	// ID is the user's stable identifier at the provider. Match accounts by
	// Provider and ID rather than by email address alone.
	ID string
	// Name is the user's full display name, if provided.
	Name string
	// Nickname is the user's username, such as their GitHub username.
	// Google and Microsoft leave it empty.
	Nickname string
	// Email is the user's email address as reported by the provider, whether
	// or not it is verified. Use [Profile.VerifiedEmail] when matching
	// existing accounts.
	Email string
	// EmailVerified reports whether the provider verified that the user owns
	// Email.
	EmailVerified bool
	// Avatar is the URL of the user's profile picture. Microsoft leaves it
	// empty.
	Avatar string
	// Token holds the OAuth tokens issued for calling the provider's API as
	// the user.
	Token Token
	// Raw contains the full provider payload: ID token claims for Google and
	// Microsoft, the /user JSON response for GitHub, or what an [OAuth2]
	// provider's User function sets.
	Raw map[string]any
}

// VerifiedEmail returns [Profile.Email] when [Profile.EmailVerified] is true,
// or an empty string otherwise. Link existing local accounts only by a
// verified email address so an unverified address cannot claim another user's
// account.
func (p *Profile) VerifiedEmail() string {
	if !p.EmailVerified {
		return ""
	}

	return p.Email
}

// Token holds the OAuth access and refresh tokens returned by a [Provider].
// Formatting a Token redacts its secrets, but encoding it as JSON does not, so
// encrypt it before persisting it to storage.
type Token struct {
	// Access is the OAuth access token.
	Access string `json:"access"`
	// Refresh is the OAuth refresh token, if the provider issued one.
	Refresh string `json:"refresh,omitempty"`
	// ExpiresAt is when Access expires, or the zero time if the provider did
	// not report an expiration.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Scopes lists the OAuth scopes granted by the user.
	Scopes []string `json:"scopes"`
}

// String formats t with its access and refresh tokens redacted.
func (t Token) String() string {
	return fmt.Sprintf("{Access:[redacted] Refresh:%s ExpiresAt:%s Scopes:%v}", redacted(t.Refresh), t.ExpiresAt, t.Scopes)
}

// GoString formats t for %#v with its access and refresh tokens redacted.
func (t Token) GoString() string {
	return "social.Token" + t.String()
}

func redacted(secret string) string {
	if secret == "" {
		return `""`
	}

	return "[redacted]"
}

var (
	// ErrNotConfigured is returned when a provider's client ID or client
	// secret is not configured. It responds with HTTP 404 Not Found without
	// exposing configuration details, while logging a warning naming the
	// missing environment variables.
	ErrNotConfigured = &web.Error{Status: http.StatusNotFound}
	// ErrDenied is the HTTP 403 error returned by [User] when the user cancels
	// authorization at the provider.
	ErrDenied = &web.Error{Status: http.StatusForbidden, Message: "The login was cancelled."}
	// ErrInvalidState is the HTTP 403 error returned by [User] when the callback
	// state does not match a pending login started by the current session,
	// such as a replayed or expired callback URL.
	ErrInvalidState = &web.Error{Status: http.StatusForbidden, Message: "The login has expired. Please try again."}
)

// ProviderError is returned by [User] when a provider fails, rejects the token
// exchange, or returns a response that fails validation. It responds with HTTP
// 502 Bad Gateway and reports [ProviderError.Reason] to the application log.
type ProviderError struct {
	// Provider is the provider that returned the error.
	Provider Provider
	// Reason describes the provider failure for server logs.
	Reason string
}

// Error returns a message describing the provider failure.
func (e *ProviderError) Error() string {
	return "social: " + e.Reason
}

// StatusCode returns HTTP 502 Bad Gateway.
func (e *ProviderError) StatusCode() int {
	return http.StatusBadGateway
}

func providerError(provider Provider, format string, args ...any) error {
	return &ProviderError{Provider: provider, Reason: fmt.Sprintf(format, args...)}
}

// Options customizes the authorization redirect sent by [RedirectWith].
type Options struct {
	// Scopes lists additional OAuth scopes to request alongside the provider's
	// defaults, such as "repo" for GitHub repository access.
	Scopes []string
	// Params adds extra query parameters to the provider's authorization URL,
	// such as "prompt" or "login_hint". [RedirectWith] panics if Params sets
	// any parameter managed by social login: client_id, redirect_uri,
	// response_type, scope, state, code_challenge, or code_challenge_method.
	Params url.Values
}

// reserved are the parameters social login sets on the authorization URL.
var reserved = []string{"client_id", "redirect_uri", "response_type", "scope", "state", "code_challenge", "code_challenge_method"}

// Redirect redirects the user to provider to sign in with the provider's
// default profile and email scopes. On Inertia visits (such as a <Link>), it
// responds with HTTP 409 and X-Inertia-Location so the browser performs a full
// page visit to the provider.
//
// Redirect fails with [ErrNotConfigured] if the provider's credentials are not
// set, aborts with HTTP 404 for unknown providers, and panics if r has no
// session.
func Redirect(r *web.Request, provider Provider) *web.Response {
	return RedirectWith(r, provider, Options{})
}

// RedirectWith starts a social login redirect like [Redirect], adding the
// extra scopes and authorization parameters in options:
//
//	return social.RedirectWith(r, social.GitHub, social.Options{Scopes: []string{"repo"}})
//
// It panics if [Options.Params] sets a reserved OAuth parameter or if r has no
// session.
func RedirectWith(r *web.Request, provider Provider, options Options) *web.Response {
	for name := range options.Params {
		if slices.Contains(reserved, name) {
			panic(fmt.Sprintf("social: social login sets the %s parameter itself", name))
		}
	}
	driver, ok := driverOf(r, provider)
	if !ok {
		return web.Abort(http.StatusNotFound)
	}
	if _, faked := fakeOf(r.Context(), provider); faked {
		return inertia.Location("https://social.fake/" + string(provider) + "/authorize")
	}
	flow, err := flowOf(r, provider, driver)
	if err != nil {
		return web.Fail(err)
	}
	login := pendingLogin{State: rand.Text(), Verifier: rand.Text() + rand.Text(), CallbackURL: callbackURL(r, provider, &flow.client)}
	authorize, err := flow.authorization(login, options)
	if err != nil {
		return web.Fail(providerError(provider, "%s's authorization URL is invalid: %v", provider.label(), err))
	}

	r.Session().Put(sessionKey(provider), login)

	return inertia.Location(authorize)
}

// authorization returns the URL at which the provider asks the user to
// approve login, with the scopes and parameters in options.
func (f *flow) authorization(login pendingLogin, options Options) (string, error) {
	authorize, err := url.Parse(f.authorizeURL)
	if err != nil {
		return "", err
	}
	scopes := slices.Clone(f.scopes)
	for _, scope := range options.Scopes {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	challenge := sha256.Sum256([]byte(login.Verifier))
	// The authorization URL may carry parameters of its own, such as a
	// tenant, which the login's parameters join.
	query := authorize.Query()
	for name, values := range options.Params {
		query[name] = values
	}
	for name, value := range map[string]string{
		"client_id":             f.client.ClientID,
		"redirect_uri":          login.CallbackURL,
		"response_type":         "code",
		"scope":                 strings.Join(scopes, " "),
		"state":                 login.State,
		"code_challenge":        base64.RawURLEncoding.EncodeToString(challenge[:]),
		"code_challenge_method": "S256",
	} {
		query.Set(name, value)
	}
	authorize.RawQuery = query.Encode()

	return authorize.String(), nil
}

// User validates the OAuth callback on r, exchanges the authorization code for
// tokens, and returns the user's [Profile]. Each login state is consumed on
// first use so callbacks cannot be replayed.
//
// User returns [ErrDenied] if the user cancelled at the provider,
// [ErrInvalidState] if the callback does not match a pending login in the
// session, [ErrNotConfigured] if the provider's credentials are not set, a
// [*ProviderError] if the provider fails or returns an untrusted response, or
// an HTTP 404 [*web.Error] for an unknown provider. It panics if r has no
// session.
func User(r *web.Request, provider Provider) (*Profile, error) {
	driver, ok := driverOf(r, provider)
	if !ok {
		return nil, &web.Error{Status: http.StatusNotFound}
	}
	if fake, faked := fakeOf(r.Context(), provider); faked {
		return fake.profile, fake.err
	}
	flow, err := flowOf(r, provider, driver)
	if err != nil {
		return nil, err
	}
	login, code, err := callback(r, provider)
	if err != nil {
		return nil, err
	}

	issued, err := exchange(r, provider, flow, login, code)
	if err != nil {
		return nil, err
	}
	profile, err := flow.profile(r, issued)
	if err != nil {
		return nil, err
	}
	profile.Provider, profile.Token = provider, issued.token()

	return profile, nil
}

// A pendingLogin is a login waiting for its callback, kept in the session.
type pendingLogin struct {
	State       string `json:"state"`
	Verifier    string `json:"verifier"`
	CallbackURL string `json:"callback_url"`
}

// callback checks the callback's state against the session's pending login,
// consumes the pending login once its state matches, and returns the login
// with the callback's code.
func callback(r *web.Request, provider Provider) (pendingLogin, string, error) {
	s := r.Session()
	login, ok := s.Value[pendingLogin](sessionKey(provider))
	query := r.URL.Query()

	if !ok || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(login.State)) != 1 {
		return pendingLogin{}, "", ErrInvalidState
	}
	s.Forget(sessionKey(provider))

	if reason := query.Get("error"); reason != "" {
		if reason == "access_denied" {
			return pendingLogin{}, "", ErrDenied
		}
		if description := query.Get("error_description"); description != "" {
			reason += ": " + description
		}

		return pendingLogin{}, "", providerError(provider, "%s returned %s to the callback", provider.label(), reason)
	}

	code := query.Get("code")
	if code == "" {
		return pendingLogin{}, "", ErrInvalidState
	}

	return login, code, nil
}

// flowOf returns how provider logs users in, or ErrNotConfigured with a
// warning that says what to set.
func flowOf(r *web.Request, provider Provider, driver driver) (*flow, error) {
	flow, err := driver(r, provider)
	if missing, ok := errors.AsType[*notConfigured](err); ok {
		slog.WarnContext(r, missing.warning)

		return nil, ErrNotConfigured
	}

	return flow, err
}

func callbackURL(r *web.Request, provider Provider, client *config.OAuthClient) string {
	if client.RedirectURI != "" {
		return urls.To(r, client.RedirectURI)
	}

	return urls.To(r, "/auth/"+string(provider)+"/callback")
}

func sessionKey(provider Provider) string {
	return "_social." + string(provider)
}

type fakeKey struct{}

type fake struct {
	profile *Profile
	err     error
}

// Fake returns a copy of ctx that short-circuits social login for provider in
// tests. [Redirect] redirects to https://social.fake/{provider}/authorize, and
// [User] returns a copy of profile with its Provider field set, without
// requiring a session or OAuth credentials. laraveltest's FakeSocial uses Fake:
//
//	client.FakeSocial(social.Google, &social.Profile{ID: "google-123", Email: "taylor@laravel.com", EmailVerified: true})
func Fake(ctx context.Context, provider Provider, profile *Profile) context.Context {
	faked := *profile
	faked.Provider = provider

	return withFake(ctx, provider, fake{profile: &faked})
}

// FakeDenied returns a copy of ctx that short-circuits social login for
// provider like [Fake], causing [User] to return [ErrDenied] as if the user
// cancelled authorization at the provider.
func FakeDenied(ctx context.Context, provider Provider) context.Context {
	return withFake(ctx, provider, fake{err: ErrDenied})
}

func withFake(ctx context.Context, provider Provider, outcome fake) context.Context {
	// A copy leaves the contexts that already hold fakes as they are.
	outer, _ := ctx.Value(fakeKey{}).(map[Provider]fake)
	fakes := maps.Clone(outer)
	if fakes == nil {
		fakes = map[Provider]fake{}
	}
	fakes[provider] = outcome

	return context.WithValue(ctx, fakeKey{}, fakes)
}

func fakeOf(ctx context.Context, provider Provider) (fake, bool) {
	fakes, _ := ctx.Value(fakeKey{}).(map[Provider]fake)
	outcome, ok := fakes[provider]

	return outcome, ok
}
