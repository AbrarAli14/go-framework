package social_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/auth/social"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func routes(route *routing.Router, cfg *config.Config) {
	route.Get("/auth/{provider}/redirect", func(r *web.Request) *web.Response {
		provider := social.Provider(r.PathValue("provider"))
		if r.URL.Query().Has("repos") {
			return social.RedirectWith(r, provider, social.Options{Scopes: []string{"user:email", "repo"}, Params: url.Values{"allow_signup": {"false"}}})
		}

		return social.Redirect(r, provider)
	})
	route.Get("/auth/{provider}/callback", func(r *web.Request) *web.Response {
		profile, err := social.User(r, social.Provider(r.PathValue("provider")))
		if err != nil {
			return web.Fail(err)
		}

		return web.JSON(profile)
	})
}

// newClient returns a client for an application with every provider
// configured, whose requests to the providers go to provider.
func newClient(t *testing.T, tenant string, provider *fakeProvider) (*laraveltest.Client, *laraveltest.Client) {
	cfg := laraveltest.Config()
	cfg.Social = config.Social{
		Google:          &config.OAuthClient{ClientID: "google-client", ClientSecret: "google-secret"},
		GitHub:          &config.OAuthClient{ClientID: "github-client", ClientSecret: "github-secret", RedirectURI: "/auth/github/callback"},
		Microsoft:       &config.OAuthClient{ClientID: "microsoft-client", ClientSecret: "microsoft-secret"},
		MicrosoftTenant: tenant,
	}
	client := laraveltest.New(t, laravel.Options{Config: cfg, Routes: laravel.Routes{Web: routes}})

	return client, client.WithContext(func(ctx context.Context) context.Context {
		return social.WithTransport(ctx, provider)
	})
}

// A fakeProvider answers the token endpoints and GitHub's API, and checks
// the token exchange against the login the redirect started.
type fakeProvider struct {
	challenge string
	claims    map[string]any
	user      map[string]any
	emails    []map[string]any
	exchanged url.Values
	tokenURL  string
}

func (p *fakeProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	switch {
	case req.Method == http.MethodPost:
		p.tokenURL = req.URL.String()
		_ = req.ParseForm()
		p.exchanged = req.PostForm
		verifier := sha256.Sum256([]byte(req.PostForm.Get("code_verifier")))
		if req.PostForm.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(verifier[:]) != p.challenge {
			rec.WriteHeader(http.StatusBadRequest)
			_ = json.MarshalWrite(rec, map[string]string{"error": "invalid_grant", "error_description": "Bad code or verifier."})
			break
		}
		_ = json.MarshalWrite(rec, map[string]any{"access_token": "access-123", "refresh_token": "refresh-456", "expires_in": 3600, "scope": "openid email", "id_token": idToken(p.claims)})
	case req.URL.Path == "/user":
		_ = json.MarshalWrite(rec, p.user)
	case req.URL.Path == "/user/emails":
		_ = json.MarshalWrite(rec, p.emails)
	default:
		rec.WriteHeader(http.StatusNotFound)
	}

	return rec.Result(), nil
}

func idToken(claims map[string]any) string {
	payload, _ := json.Marshal(claims)

	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

// logIn follows the redirect's login through the callback and returns the
// callback's response.
func logIn(t *testing.T, client *laraveltest.Client, provider *fakeProvider, redirect, callback string) *webtest.Response {
	t.Helper()

	location := client.Get(redirect).AssertStatus(http.StatusFound).Header.Get("Location")
	authorize, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	provider.challenge = authorize.Query().Get("code_challenge")

	return client.Get(callback + "?" + url.Values{"state": {authorize.Query().Get("state")}, "code": {"the-code"}}.Encode())
}

func profileOf(t *testing.T, res *webtest.Response) social.Profile {
	t.Helper()

	return res.AssertOK().JSON[social.Profile]()
}

func TestGoogleLoginsReturnTheIDTokensProfile(t *testing.T) {
	provider := &fakeProvider{claims: map[string]any{
		"iss": "https://accounts.google.com", "aud": "google-client", "sub": "google-123",
		"name": "Taylor Otwell", "email": "taylor@laravel.com", "email_verified": true, "picture": "https://example.com/taylor.png", "hd": "laravel.com",
	}}
	_, client := newClient(t, "common", provider)

	location := client.Get("/auth/google/redirect").AssertStatus(http.StatusFound).Header.Get("Location")
	authorize, _ := url.Parse(location)
	query := authorize.Query()
	if authorize.Host != "accounts.google.com" || query.Get("client_id") != "google-client" || query.Get("redirect_uri") != "http://example.com/auth/google/callback" ||
		query.Get("scope") != "openid email profile" || query.Get("response_type") != "code" || query.Get("code_challenge_method") != "S256" || len(query.Get("state")) < 20 {
		t.Fatalf("the authorization URL is %s", location)
	}

	res := logIn(t, client, provider, "/auth/google/redirect", "/auth/google/callback")
	profile := profileOf(t, res)
	if profile.Provider != social.Google || profile.ID != "google-123" || profile.Name != "Taylor Otwell" || profile.VerifiedEmail() != "taylor@laravel.com" ||
		profile.Avatar != "https://example.com/taylor.png" || profile.Raw["hd"] != "laravel.com" {
		t.Errorf("the profile is %+v", profile)
	}
	if diff := cmp.Diff([]string{"openid", "email"}, profile.Token.Scopes); profile.Token.Access != "access-123" || profile.Token.Refresh != "refresh-456" || profile.Token.ExpiresAt.IsZero() || diff != "" {
		t.Errorf("the token is %#v", profile.Token)
	}
	if provider.exchanged.Get("client_secret") != "google-secret" || provider.exchanged.Get("redirect_uri") != "http://example.com/auth/google/callback" {
		t.Errorf("the token exchange sent %v", provider.exchanged)
	}
	if strings.Contains(profile.Token.String(), "access-123") || strings.Contains(profile.Token.GoString(), "refresh-456") {
		t.Errorf("printing the token shows it: %s", profile.Token)
	}

	client.Get("/auth/google/callback?" + res.Request.URL.RawQuery).AssertForbidden().AssertSee("The login has expired. Please try again.")
}

func TestCallbacksThatDontMatchTheLoginFail(t *testing.T) {
	claims := map[string]any{"iss": "https://accounts.google.com", "aud": "google-client", "sub": "google-123"}
	tests := []struct {
		name     string
		callback func(state string) string
		status   int
		message  string
	}{
		{"another state", func(string) string { return "?state=forged&code=the-code" }, http.StatusForbidden, "The login has expired. Please try again."},
		{"no code", func(state string) string { return "?state=" + state }, http.StatusForbidden, "The login has expired. Please try again."},
		{"a cancelled login", func(state string) string { return "?state=" + state + "&error=access_denied" }, http.StatusForbidden, "The login was cancelled."},
		{"a provider error", func(state string) string { return "?state=" + state + "&error=server_error" }, http.StatusBadGateway, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, client := newClient(t, "common", &fakeProvider{claims: claims})
			authorize, _ := url.Parse(client.Get("/auth/google/redirect").Header.Get("Location"))

			res := client.Get("/auth/google/callback" + test.callback(authorize.Query().Get("state"))).AssertStatus(test.status)
			if test.message != "" {
				res.AssertSee(test.message)
			}
		})
	}

	t.Run("a callback without a redirect", func(t *testing.T) {
		_, client := newClient(t, "common", &fakeProvider{claims: claims})

		client.Get("/auth/google/callback?state=&code=the-code").AssertForbidden()
	})

	t.Run("an unsolicited error without a matching state", func(t *testing.T) {
		_, client := newClient(t, "common", &fakeProvider{claims: claims})

		res := client.Get("/auth/google/callback?error=server_error&error_description=forged").
			AssertForbidden().
			AssertSee("The login has expired. Please try again.")
		if len(res.Reported) != 0 {
			t.Errorf("reported %v for an unsolicited callback error, want none", res.Reported)
		}
	})

	t.Run("a replayed cancelled callback", func(t *testing.T) {
		_, client := newClient(t, "common", &fakeProvider{claims: claims})
		authorize, _ := url.Parse(client.Get("/auth/google/redirect").Header.Get("Location"))
		cancelled := "/auth/google/callback?state=" + authorize.Query().Get("state") + "&error=access_denied"

		client.Get(cancelled).AssertForbidden().AssertSee("The login was cancelled.")
		client.Get(cancelled).AssertForbidden().AssertSee("The login has expired. Please try again.")
	})

	t.Run("a forged state leaves the pending login intact", func(t *testing.T) {
		provider := &fakeProvider{claims: claims}
		_, client := newClient(t, "common", provider)
		authorize, _ := url.Parse(client.Get("/auth/google/redirect").Header.Get("Location"))
		provider.challenge = authorize.Query().Get("code_challenge")

		client.Get("/auth/google/callback?state=forged&code=the-code").AssertForbidden()
		client.Get("/auth/google/callback?" + url.Values{"state": {authorize.Query().Get("state")}, "code": {"the-code"}}.Encode()).AssertOK()
	})
}

func TestProvidersThatCantBeTrustedFailTheLogin(t *testing.T) {
	tests := []struct {
		name     string
		provider social.Provider
		tenant   string
		claims   map[string]any
		reason   string
	}{
		{"another audience", social.Google, "common", map[string]any{"iss": "https://accounts.google.com", "aud": "someone-else", "sub": "1"}, `unexpected aud: "someone-else"`},
		{"another issuer", social.Google, "common", map[string]any{"iss": "https://evil.example", "aud": "google-client", "sub": "1"}, "unexpected iss"},
		{"another tenant's issuer", social.Microsoft, "common", map[string]any{"iss": "https://login.microsoftonline.com/other/v2.0", "aud": "microsoft-client", "tid": "tenant-1", "oid": "1"}, "unexpected iss"},
		{"no subject", social.Google, "common", map[string]any{"iss": "https://accounts.google.com", "aud": []any{"other", "google-client"}}, "has no sub"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := &fakeProvider{claims: test.claims}
			_, client := newClient(t, test.tenant, provider)

			res := logIn(t, client, provider, "/auth/"+string(test.provider)+"/redirect", "/auth/"+string(test.provider)+"/callback").AssertStatus(http.StatusBadGateway)
			if len(res.Reported) != 1 || !strings.Contains(res.Reported[0].Error(), test.reason) {
				t.Errorf("reported %v, want an error that says %q", res.Reported, test.reason)
			}
		})
	}

	t.Run("a refused exchange", func(t *testing.T) {
		provider := &fakeProvider{}
		_, client := newClient(t, "common", provider)
		authorize, _ := url.Parse(client.Get("/auth/google/redirect").Header.Get("Location"))
		provider.challenge = "not-the-challenge"

		res := client.Get("/auth/google/callback?" + url.Values{"state": {authorize.Query().Get("state")}, "code": {"the-code"}}.Encode()).AssertStatus(http.StatusBadGateway)
		if len(res.Reported) != 1 || !strings.Contains(res.Reported[0].Error(), "HTTP 400 and invalid_grant: Bad code or verifier.") {
			t.Errorf("reported %v", res.Reported)
		}
	})
}

func TestMicrosoftVerifiesWorkAddressesOnlyWithTheirClaim(t *testing.T) {
	tests := []struct {
		name     string
		tenant   string
		edov     any
		verified bool
	}{
		{"a personal account", "9188040d-6c67-4c5b-b112-36a304b66dad", nil, true},
		{"a work account without the claim", "tenant-1", nil, false},
		{"a work account with the claim", "tenant-1", "1", true},
		{"a work account whose claim is false", "tenant-1", false, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claims := map[string]any{
				"iss": "https://login.microsoftonline.com/" + test.tenant + "/v2.0", "aud": "microsoft-client", "tid": test.tenant,
				"oid": "microsoft-123", "name": "Taylor", "email": "taylor@laravel.com",
			}
			if test.edov != nil {
				claims["xms_edov"] = test.edov
			}
			provider := &fakeProvider{claims: claims}
			_, client := newClient(t, "organizations", provider)

			profile := profileOf(t, logIn(t, client, provider, "/auth/microsoft/redirect", "/auth/microsoft/callback"))
			if profile.ID != "microsoft-123" || profile.Email != "taylor@laravel.com" || profile.EmailVerified != test.verified {
				t.Errorf("the profile is %+v, want verified %t", profile, test.verified)
			}
			if provider.tokenURL != "https://login.microsoftonline.com/organizations/oauth2/v2.0/token" {
				t.Errorf("exchanged the code at %s, want the configured tenant's endpoint", provider.tokenURL)
			}
		})
	}
}

func TestGitHubLoginsReadThePrimaryAddressFromTheEmailsAPI(t *testing.T) {
	provider := &fakeProvider{
		user: map[string]any{"id": 1234567, "login": "taylorotwell", "name": "Taylor Otwell", "email": "public@laravel.com", "avatar_url": "https://example.com/t.png", "company": "Laravel"},
		emails: []map[string]any{
			{"email": "old@laravel.com", "primary": false, "verified": true},
			{"email": "taylor@laravel.com", "primary": true, "verified": true},
		},
	}
	_, client := newClient(t, "common", provider)

	authorize, _ := url.Parse(client.Get("/auth/github/redirect?repos").Header.Get("Location"))
	if query := authorize.Query(); authorize.Host != "github.com" || query.Get("scope") != "read:user user:email repo" || query.Get("allow_signup") != "false" {
		t.Errorf("the authorization URL is %s", authorize)
	}

	profile := profileOf(t, logIn(t, client, provider, "/auth/github/redirect", "/auth/github/callback"))
	if profile.ID != "1234567" || profile.Nickname != "taylorotwell" || profile.VerifiedEmail() != "taylor@laravel.com" || profile.Raw["company"] != "Laravel" {
		t.Errorf("the profile is %+v", profile)
	}

	provider.emails = nil
	profile = profileOf(t, logIn(t, client, provider, "/auth/github/redirect", "/auth/github/callback"))
	if profile.Email != "public@laravel.com" || profile.VerifiedEmail() != "" {
		t.Errorf("without the emails API, the email is %q, verified %t; want the public address, unverified", profile.Email, profile.EmailVerified)
	}
}

func TestOnlyConfiguredProvidersLogUsersIn(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{Web: routes}})

	client.Get("/auth/google/redirect").AssertNotFound().AssertDontSee("GOOGLE")
	client.Get("/auth/google/callback").AssertNotFound()
	client.Get("/auth/twitter/redirect").AssertNotFound()
}

func TestInertiaVisitsLeaveForTheProviderWithAFullPageLoad(t *testing.T) {
	_, client := newClient(t, "common", &fakeProvider{})

	res := client.WithHeader("X-Inertia", "true").Get("/auth/google/redirect").AssertStatus(http.StatusConflict)
	if location := res.Header.Get("X-Inertia-Location"); !strings.HasPrefix(location, "https://accounts.google.com/o/oauth2/v2/auth?") {
		t.Errorf("X-Inertia-Location is %q", location)
	}
}

func TestFakesSkipTheProvider(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{Web: routes}})
	google := client.FakeSocial(social.Google, &social.Profile{ID: "google-123", Email: "taylor@laravel.com", EmailVerified: true})

	google.Get("/auth/google/redirect").AssertRedirect("https://social.fake/google/authorize")
	profile := profileOf(t, google.Get("/auth/google/callback"))
	if profile.Provider != social.Google || profile.VerifiedEmail() != "taylor@laravel.com" {
		t.Errorf("the profile is %+v", profile)
	}

	both := google.FakeSocialDenied(social.Microsoft)
	both.Get("/auth/microsoft/callback").AssertForbidden().AssertSee("The login was cancelled.")
	both.Get("/auth/google/callback").AssertOK()
	google.Get("/auth/microsoft/callback").AssertNotFound()
}

func TestTokensExpireByTheApplicationsClock(t *testing.T) {
	provider := &fakeProvider{claims: map[string]any{"iss": "https://accounts.google.com", "aud": "google-client", "sub": "google-123"}}
	app, client := newClient(t, "common", provider)
	at := time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC)
	app.TravelTo(at)

	profile := profileOf(t, logIn(t, client, provider, "/auth/google/redirect", "/auth/google/callback"))

	if want := at.Add(time.Hour); !profile.Token.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt = %s, want %s, an hour after the application's clock", profile.Token.ExpiresAt, want)
	}
}
