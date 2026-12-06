package social_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/auth/social"
	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/laraveltest"
	"go.laravel.com/webtest"
)

// An oauthServer is a provider on a local HTTP server. Its token endpoint
// checks the client and the PKCE verifier, and its user info and API
// endpoints send the user's profile to the access token it issued.
type oauthServer struct {
	*httptest.Server
	// profile is what the user info and API endpoints send.
	profile map[string]any

	challenge string
	exchanged url.Values
	bearer    string
}

func newOAuthServer(t *testing.T) *oauthServer {
	s := &oauthServer{}
	mux := http.NewServeMux()
	token := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		s.exchanged = r.PostForm
		verifier := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		switch {
		case r.PostForm.Get("client_id") != "gitlab-client" || r.PostForm.Get("client_secret") != "gitlab-secret":
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.MarshalWrite(w, map[string]string{"error": "invalid_client"})
		case r.PostForm.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(verifier[:]) != s.challenge:
			w.WriteHeader(http.StatusBadRequest)
			_ = json.MarshalWrite(w, map[string]string{"error": "invalid_grant"})
		default:
			_ = json.MarshalWrite(w, map[string]any{"access_token": "access-123", "token_type": "Bearer", "expires_in": 7200, "scope": "read_user openid"})
		}
	}
	mux.HandleFunc("POST /oauth/token", token)
	mux.HandleFunc("POST /login/oauth/access_token", token)
	profile := func(w http.ResponseWriter, r *http.Request) {
		s.bearer = r.Header.Get("Authorization")
		if s.bearer != "Bearer access-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.MarshalWrite(w, s.profile)
	}
	mux.HandleFunc("GET /oauth/userinfo", profile)
	mux.HandleFunc("GET /api/v3/user", profile)
	mux.HandleFunc("GET /api/v3/user/emails", func(w http.ResponseWriter, r *http.Request) {
		_ = json.MarshalWrite(w, []map[string]any{{"email": "taylor@laravel.com", "primary": true, "verified": true}})
	})
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)

	return s
}

// gitlab returns a provider that logs users in through s, reading their
// profile from its user info endpoint.
func (s *oauthServer) gitlab() social.OAuth2 {
	return social.OAuth2{
		AuthorizeURL: s.URL + "/oauth/authorize?tenant=acme",
		TokenURL:     s.URL + "/oauth/token",
		Scopes:       []string{"read_user", "openid"},
		ClientID:     "gitlab-client",
		ClientSecret: "gitlab-secret",
		User:         social.UserInfo(s.URL + "/oauth/userinfo"),
	}
}

// logInAt follows a login with a provider through s, from the redirect to
// the callback, and returns the authorization URL and the callback's
// response.
func (s *oauthServer) logInAt(t *testing.T, client *laraveltest.Client, provider string) (*url.URL, *webtest.Response) {
	t.Helper()

	authorize, err := url.Parse(client.Get("/auth/" + provider + "/redirect").AssertStatus(http.StatusFound).Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	s.challenge = authorize.Query().Get("code_challenge")
	callback := url.Values{"state": {authorize.Query().Get("state")}, "code": {"the-code"}}

	return authorize, client.Get("/auth/" + provider + "/callback?" + callback.Encode())
}

func withProviders(t *testing.T, providers map[social.Provider]social.OAuth2) *laraveltest.Client {
	return laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{Web: routes}, SocialProviders: providers})
}

func TestOAuth2ProvidersLogUsersInThroughTheirEndpoints(t *testing.T) {
	server := newOAuthServer(t)
	server.profile = map[string]any{
		"sub": "4242", "name": "Taylor Otwell", "preferred_username": "taylor",
		"email": "taylor@laravel.com", "email_verified": true, "picture": "https://example.com/t.png", "groups": []any{"laravel"},
	}
	client := withProviders(t, map[social.Provider]social.OAuth2{"gitlab": server.gitlab()})

	authorize, res := server.logInAt(t, client, "gitlab")
	query := authorize.Query()
	if authorize.Host != strings.TrimPrefix(server.URL, "http://") || authorize.Path != "/oauth/authorize" || query.Get("tenant") != "acme" ||
		query.Get("client_id") != "gitlab-client" || query.Get("scope") != "read_user openid" || query.Get("redirect_uri") != "http://example.com/auth/gitlab/callback" ||
		query.Get("response_type") != "code" || query.Get("code_challenge_method") != "S256" || len(query.Get("state")) < 20 {
		t.Fatalf("the authorization URL is %s", authorize)
	}

	profile := profileOf(t, res)
	if profile.Provider != "gitlab" || profile.ID != "4242" || profile.Name != "Taylor Otwell" || profile.Nickname != "taylor" ||
		profile.VerifiedEmail() != "taylor@laravel.com" || profile.Avatar != "https://example.com/t.png" ||
		profile.Token.Access != "access-123" || profile.Token.ExpiresAt.IsZero() {
		t.Errorf("the profile is %+v", profile)
	}
	if groups, _ := profile.Raw["groups"].([]any); len(groups) != 1 || groups[0] != "laravel" {
		t.Errorf("Raw is %v, want the user info's claims", profile.Raw)
	}
	if server.exchanged.Get("redirect_uri") != "http://example.com/auth/gitlab/callback" || server.bearer != "Bearer access-123" {
		t.Errorf("the token exchange sent %v, and the user info request sent Authorization %q", server.exchanged, server.bearer)
	}

	client.Get("/auth/gitlab/callback?" + res.Request.URL.RawQuery).AssertForbidden().AssertSee("The login has expired. Please try again.")
	client.Get("/auth/gitlab/callback?state=forged&code=the-code").AssertForbidden()
}

func TestOAuth2ProvidersReadTheProfileWithTheirUserFunction(t *testing.T) {
	server := newOAuthServer(t)
	server.profile = map[string]any{"id": "80351110224678912", "username": "taylor", "verified": true, "email": "taylor@laravel.com"}
	var given social.Token
	discord := server.gitlab()
	discord.User = func(ctx context.Context, token social.Token) (*social.Profile, error) {
		given = token
		res, err := httpclient.Token(token.Access).EnsureSuccessful().Get(ctx, server.URL+"/oauth/userinfo")
		if err != nil {
			return nil, err
		}
		type discordUser struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			Email    string `json:"email"`
			Verified bool   `json:"verified"`
		}
		user, err := res.JSON[discordUser]()
		if err != nil {
			return nil, err
		}

		return &social.Profile{Provider: "someone-else", ID: user.ID, Nickname: user.Username, Email: user.Email, EmailVerified: user.Verified}, nil
	}
	client := withProviders(t, map[social.Provider]social.OAuth2{"discord": discord})

	_, res := server.logInAt(t, client, "discord")
	profile := profileOf(t, res)
	if profile.Provider != "discord" || profile.ID != "80351110224678912" || profile.Nickname != "taylor" || profile.VerifiedEmail() != "taylor@laravel.com" ||
		profile.Token.Access != "access-123" {
		t.Errorf("the profile is %+v", profile)
	}
	if given.Access != "access-123" {
		t.Errorf("User got %#v", given)
	}
}

func TestOAuth2ProvidersThatFailFailTheLogin(t *testing.T) {
	tests := []struct {
		name    string
		profile map[string]any
		user    func(ctx context.Context, token social.Token) (*social.Profile, error)
		reason  string
	}{
		{"an error", nil, func(context.Context, social.Token) (*social.Profile, error) { return nil, errors.New("rate limited") }, "rate limited"},
		{"no ID", nil, func(context.Context, social.Token) (*social.Profile, error) {
			return &social.Profile{Email: "taylor@laravel.com"}, nil
		}, "has no ID"},
		{"no profile", nil, func(context.Context, social.Token) (*social.Profile, error) { return nil, nil }, "has no ID"},
		{"user info without a sub", map[string]any{"name": "No Subject"}, nil, "no sub"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newOAuthServer(t)
			server.profile = test.profile
			provider := server.gitlab()
			if test.user != nil {
				provider.User = test.user
			}
			client := withProviders(t, map[social.Provider]social.OAuth2{"gitlab": provider})

			_, res := server.logInAt(t, client, "gitlab")
			reported := res.AssertStatus(http.StatusBadGateway).Reported
			if len(reported) != 1 || !strings.Contains(reported[0].Error(), test.reason) {
				t.Errorf("reported %v, want an error that says %q", reported, test.reason)
			}
		})
	}

	t.Run("a refused exchange", func(t *testing.T) {
		server := newOAuthServer(t)
		provider := server.gitlab()
		provider.ClientSecret = "wrong"
		client := withProviders(t, map[social.Provider]social.OAuth2{"gitlab": provider})

		_, res := server.logInAt(t, client, "gitlab")
		if reported := res.AssertStatus(http.StatusBadGateway).Reported; len(reported) != 1 || !strings.Contains(reported[0].Error(), "invalid_client") {
			t.Errorf("reported %v", reported)
		}
	})
}

func TestGitHubEnterpriseLogsUsersInThroughItsServer(t *testing.T) {
	server := newOAuthServer(t)
	server.profile = map[string]any{"id": 7, "login": "taylor", "name": "Taylor Otwell"}
	cfg := laraveltest.Config()
	cfg.Social.GitHub = &config.OAuthClient{ClientID: "gitlab-client", ClientSecret: "gitlab-secret"}
	cfg.Social.GitHubURL = server.URL
	client := laraveltest.New(t, laravel.Options{Config: cfg, Routes: laravel.Routes{Web: routes}})

	authorize, res := server.logInAt(t, client, "github")
	if authorize.Host != strings.TrimPrefix(server.URL, "http://") || authorize.Path != "/login/oauth/authorize" {
		t.Errorf("the authorization URL is %s", authorize)
	}
	profile := profileOf(t, res)
	if profile.ID != "7" || profile.Nickname != "taylor" || profile.VerifiedEmail() != "taylor@laravel.com" {
		t.Errorf("the profile is %+v", profile)
	}
}

func TestOnlyRegisteredProvidersAreFound(t *testing.T) {
	unconfigured := social.OAuth2{AuthorizeURL: "https://gitlab.example.com/oauth/authorize", User: social.UserInfo("https://gitlab.example.com/oauth/userinfo")}
	client := withProviders(t, map[social.Provider]social.OAuth2{"gitlab": unconfigured})

	client.Get("/auth/gitlab/redirect").AssertNotFound()
	client.Get("/auth/gitlab/callback").AssertNotFound()
	client.Get("/auth/okta/redirect").AssertNotFound()

	gitlab := client.FakeSocial("gitlab", &social.Profile{ID: "4242"})
	gitlab.Get("/auth/gitlab/redirect").AssertRedirect("https://social.fake/gitlab/authorize")
	if profile := profileOf(t, gitlab.Get("/auth/gitlab/callback")); profile.Provider != "gitlab" || profile.ID != "4242" {
		t.Errorf("the profile is %+v", profile)
	}
	client.FakeSocial("okta", &social.Profile{ID: "1"}).Get("/auth/okta/callback").AssertNotFound()
}

type socialPackage struct {
	name     social.Provider
	provider social.OAuth2
}

func (p socialPackage) Register(app *laravel.Registrar) error {
	app.SocialProvider(p.name, p.provider)

	return nil
}

func TestPackagesAddProvidersThatTheApplicationMayReplace(t *testing.T) {
	server := newOAuthServer(t)
	server.profile = map[string]any{"sub": "4242"}
	unused := social.OAuth2{AuthorizeURL: "https://unused.example/authorize", ClientID: "unused", User: social.UserInfo("https://unused.example/userinfo")}

	client := laraveltest.New(t, laravel.Options{
		Config: laraveltest.Config(), Routes: laravel.Routes{Web: routes},
		Packages:        []laravel.Package{socialPackage{"gitlab", server.gitlab()}, socialPackage{"okta", unused}},
		SocialProviders: map[social.Provider]social.OAuth2{"okta": server.gitlab()},
	})

	for _, provider := range []string{"gitlab", "okta"} {
		_, res := server.logInAt(t, client, provider)
		if profile := profileOf(t, res); profile.Provider != social.Provider(provider) || profile.ID != "4242" {
			t.Errorf("the %s profile is %+v", provider, profile)
		}
	}
}

func TestProvidersNeedAUserFunctionAndANameOfTheirOwn(t *testing.T) {
	provider := social.OAuth2{AuthorizeURL: "https://gitlab.com/oauth/authorize", User: social.UserInfo("https://gitlab.com/oauth/userinfo")}
	tests := []struct {
		name    string
		options laravel.Options
		want    string
	}{
		{"Laravel's", laravel.Options{Packages: []laravel.Package{socialPackage{"github", provider}}}, `the social provider name "github" is Laravel's`},
		{"another package's", laravel.Options{Packages: []laravel.Package{socialPackage{"gitlab", provider}, socialPackage{"gitlab", provider}}}, "the social provider gitlab is already taken by another package"},
		{"a package's without User", laravel.Options{Packages: []laravel.Package{socialPackage{"gitlab", social.OAuth2{}}}}, "the social provider gitlab has no User function"},
		{"the application's without User", laravel.Options{SocialProviders: map[social.Provider]social.OAuth2{"gitlab": {}}}, `Options.SocialProviders["gitlab"] has no User function`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.options.Config = laraveltest.Config()
			_, err := laravel.New(test.options)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("New returned %v, want an error that says %q", err, test.want)
			}
		})
	}
}
