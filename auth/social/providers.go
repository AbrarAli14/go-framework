package social

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
)

var builtins = map[Provider]driver{Google: googleFlow, GitHub: gitHubFlow, Microsoft: microsoftFlow}

var openIDScopes = []string{"openid", "email", "profile"}

func googleFlow(ctx context.Context, provider Provider) (*flow, error) {
	client := config.From(ctx).Social.Google
	if client == nil {
		return nil, unconfigured(provider)
	}

	return &flow{
		client:       *client,
		authorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
		tokenURL:     "https://oauth2.googleapis.com/token",
		scopes:       openIDScopes,
		profile: func(ctx context.Context, issued *tokens) (*Profile, error) {
			return google(client, issued)
		},
	}, nil
}

func gitHubFlow(ctx context.Context, provider Provider) (*flow, error) {
	cfg := config.From(ctx)
	client := cfg.Social.GitHub
	if client == nil {
		return nil, unconfigured(provider)
	}
	// GitHub Enterprise Server serves its API under /api/v3.
	site, api := "https://github.com", "https://api.github.com"
	if cfg.Social.GitHubURL != "" {
		site = strings.TrimRight(cfg.Social.GitHubURL, "/")
		api = site + "/api/v3"
	}

	return &flow{
		client:       *client,
		authorizeURL: site + "/login/oauth/authorize",
		tokenURL:     site + "/login/oauth/access_token",
		scopes:       []string{"read:user", "user:email"},
		profile: func(ctx context.Context, issued *tokens) (*Profile, error) {
			return github(ctx, api, issued, cfg.App.Name)
		},
	}, nil
}

func microsoftFlow(ctx context.Context, provider Provider) (*flow, error) {
	social := config.From(ctx).Social
	client := social.Microsoft
	if client == nil {
		return nil, unconfigured(provider)
	}
	tenant := "https://login.microsoftonline.com/" + url.PathEscape(social.MicrosoftTenant)

	return &flow{
		client:       *client,
		authorizeURL: tenant + "/oauth2/v2.0/authorize",
		tokenURL:     tenant + "/oauth2/v2.0/token",
		scopes:       openIDScopes,
		profile: func(ctx context.Context, issued *tokens) (*Profile, error) {
			return microsoft(client, issued)
		},
	}, nil
}

// unconfigured is the error of a built-in provider whose variables aren't
// set.
func unconfigured(provider Provider) error {
	prefix := strings.ToUpper(string(provider))

	return &notConfigured{fmt.Sprintf("set %s_CLIENT_ID and %s_CLIENT_SECRET to log in with %s", prefix, prefix, provider.label())}
}

// microsoftConsumers is the tenant of personal Microsoft accounts, whose
// email addresses Microsoft verifies.
const microsoftConsumers = "9188040d-6c67-4c5b-b112-36a304b66dad"

const maxResponse = 1 << 20

func (p Provider) label() string {
	switch p {
	case Google:
		return "Google"
	case GitHub:
		return "GitHub"
	case Microsoft:
		return "Microsoft"
	}

	return string(p)
}

// transportKey is the context key of a transport that replaces the
// providers in this package's tests.
type transportKey struct{}

var defaultClient = &http.Client{Timeout: 15 * time.Second}

func httpClient(ctx context.Context) *http.Client {
	if transport, ok := ctx.Value(transportKey{}).(http.RoundTripper); ok {
		return &http.Client{Transport: transport}
	}

	return defaultClient
}

type tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
	// issued is when the token endpoint issued the tokens, on the
	// application's clock.
	issued time.Time
}

func (t *tokens) token() Token {
	token := Token{
		Access:  t.AccessToken,
		Refresh: t.RefreshToken,
		Scopes:  strings.FieldsFunc(t.Scope, func(c rune) bool { return c == ' ' || c == ',' }),
	}
	if t.ExpiresIn > 0 {
		token.ExpiresAt = t.issued.Add(time.Duration(t.ExpiresIn) * time.Second)
	}

	return token
}

func exchange(ctx context.Context, provider Provider, flow *flow, login pendingLogin, code string) (*tokens, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {login.CallbackURL},
		"code_verifier": {login.Verifier},
		"client_id":     {flow.client.ClientID},
		"client_secret": {flow.client.ClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, flow.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, providerError(provider, "%s's token endpoint is invalid: %v", provider.label(), err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	status, body, err := send(ctx, req)
	if err != nil {
		return nil, providerError(provider, "couldn't reach %s's token endpoint: %v", provider.label(), err)
	}
	var refused struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &refused) == nil && refused.Error != "" {
		if refused.Description != "" {
			refused.Error += ": " + refused.Description
		}

		return nil, providerError(provider, "%s refused the token exchange with HTTP %d and %s", provider.label(), status, refused.Error)
	}
	if status < 200 || status > 299 {
		return nil, providerError(provider, "%s refused the token exchange with HTTP %d: %s", provider.label(), status, body)
	}

	var issued tokens
	if err := json.Unmarshal(body, &issued); err != nil || issued.AccessToken == "" {
		return nil, providerError(provider, "%s's token response is invalid: %s", provider.label(), body)
	}
	issued.issued = scope.Now(ctx)

	return &issued, nil
}

func send(ctx context.Context, req *http.Request) (int, []byte, error) {
	res, err := httpClient(ctx).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))

	return res.StatusCode, body, err
}

func getJSON(ctx context.Context, url string, header http.Header, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header = header

	status, body, err := send(ctx, req)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("HTTP %d: %s", status, body)
	}

	return json.Unmarshal(body, dst)
}

func google(client *config.OAuthClient, issued *tokens) (*Profile, error) {
	claims, err := idTokenClaims(Google, issued)
	if err != nil {
		return nil, err
	}
	if issuer := text(claims, "iss"); issuer != "https://accounts.google.com" && issuer != "accounts.google.com" {
		return nil, untrusted(Google, "iss", issuer)
	}
	if err := checkAudience(Google, claims, client.ClientID); err != nil {
		return nil, err
	}
	id, err := required(Google, claims, "sub")
	if err != nil {
		return nil, err
	}
	email := text(claims, "email")
	verified, _ := claims["email_verified"].(bool)

	return &Profile{
		ID:            id,
		Name:          text(claims, "name"),
		Email:         email,
		EmailVerified: verified && email != "",
		Avatar:        text(claims, "picture"),
		Raw:           claims,
	}, nil
}

func microsoft(client *config.OAuthClient, issued *tokens) (*Profile, error) {
	claims, err := idTokenClaims(Microsoft, issued)
	if err != nil {
		return nil, err
	}
	if err := checkAudience(Microsoft, claims, client.ClientID); err != nil {
		return nil, err
	}
	tenant, err := required(Microsoft, claims, "tid")
	if err != nil {
		return nil, err
	}
	if issuer := text(claims, "iss"); issuer != "https://login.microsoftonline.com/"+tenant+"/v2.0" {
		return nil, untrusted(Microsoft, "iss", issuer)
	}
	id, err := required(Microsoft, claims, "oid")
	if err != nil {
		return nil, err
	}

	// Work and school accounts verify their address only with the xms_edov
	// optional claim.
	verified := tenant == microsoftConsumers
	switch edov := claims["xms_edov"].(type) {
	case bool:
		verified = verified || edov
	case string:
		verified = verified || edov == "1" || edov == "true"
	}

	email := text(claims, "email")

	return &Profile{
		ID:            id,
		Name:          text(claims, "name"),
		Email:         email,
		EmailVerified: verified && email != "",
		Raw:           claims,
	}, nil
}

func github(ctx context.Context, api string, issued *tokens, appName string) (*Profile, error) {
	header := http.Header{
		"Authorization": {"Bearer " + issued.AccessToken},
		"Accept":        {"application/vnd.github+json"},
		"User-Agent":    {cmp.Or(appName, "Laravel")},
	}
	var raw map[string]any
	if err := getJSON(ctx, api+"/user", header, &raw); err != nil {
		return nil, providerError(GitHub, "couldn't fetch the GitHub profile: %v", err)
	}
	var id string
	switch value := raw["id"].(type) {
	case float64:
		id = strconv.FormatFloat(value, 'f', -1, 64)
	case string:
		id = value
	}
	if id == "" {
		return nil, providerError(GitHub, "GitHub's profile has no id")
	}

	profile := &Profile{
		ID:       id,
		Name:     text(raw, "name"),
		Nickname: text(raw, "login"),
		Email:    text(raw, "email"),
		Avatar:   text(raw, "avatar_url"),
		Raw:      raw,
	}

	// Only the emails API says whether GitHub verified an address. Without
	// it, the profile's public address stays unverified.
	var emails []githubEmail
	if getJSON(ctx, api+"/user/emails", header, &emails) == nil {
		if primary := slices.IndexFunc(emails, func(email githubEmail) bool { return email.Primary }); primary >= 0 {
			profile.Email, profile.EmailVerified = emails[primary].Email, emails[primary].Verified
		}
	}

	return profile, nil
}

type githubEmail struct {
	Email    string `json:"email"`
	Primary  bool   `json:"primary"`
	Verified bool   `json:"verified"`
}

// idTokenClaims decodes the ID token's claims. The token came straight from
// the token endpoint over TLS, so OpenID Connect Core 3.1.3.7 waives the
// check of its signature.
func idTokenClaims(provider Provider, issued *tokens) (map[string]any, error) {
	invalid := providerError(provider, "%s's token response has no valid ID token", provider.label())
	parts := strings.Split(issued.IDToken, ".")
	if len(parts) != 3 {
		return nil, invalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, invalid
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil || claims == nil {
		return nil, invalid
	}

	return claims, nil
}

func checkAudience(provider Provider, claims map[string]any, clientID string) error {
	switch audience := claims["aud"].(type) {
	case string:
		if audience == clientID {
			return nil
		}
	case []any:
		if slices.Contains(audience, any(clientID)) {
			return nil
		}
	}

	return untrusted(provider, "aud", fmt.Sprint(claims["aud"]))
}

func untrusted(provider Provider, claim, value string) error {
	return providerError(provider, "%s's ID token has an unexpected %s: %q", provider.label(), claim, value)
}

func required(provider Provider, claims map[string]any, name string) (string, error) {
	value := text(claims, name)
	if value == "" {
		return "", providerError(provider, "%s's ID token has no %s", provider.label(), name)
	}

	return value, nil
}

func text(values map[string]any, name string) string {
	value, _ := values[name].(string)

	return value
}
