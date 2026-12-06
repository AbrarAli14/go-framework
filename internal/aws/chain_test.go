package aws

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testEnvironment is an environment with only vars set, a home directory of
// its own, and the instance metadata service turned off unless vars turns it
// on.
func testEnvironment(t *testing.T, vars map[string]string) environment {
	t.Helper()
	all := map[string]string{"AWS_EC2_METADATA_DISABLED": "true", "AWS_REGION": "eu-west-1"}
	maps.Copy(all, vars)

	return environment{
		getenv: func(name string) string { return all[name] },
		home:   t.TempDir(),
		client: http.DefaultClient,
		local:  http.DefaultClient,
		now:    time.Now,
	}
}

func writeFile(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

const stsAnswer = `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAROLE</AccessKeyId>
      <SecretAccessKey>role-secret</SecretAccessKey>
      <SessionToken>role-token</SessionToken>
      <Expiration>2030-01-01T00:00:00Z</Expiration>
    </Credentials>
  </AssumeRoleResult>
</AssumeRoleResponse>`

// fakeSTS answers every request with stsAnswer, and keeps the last one.
func fakeSTS(t *testing.T) (*httptest.Server, *http.Request) {
	t.Helper()
	last := &http.Request{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*last = *r
		fmt.Fprint(w, strings.Replace(stsAnswer, "AssumeRole", r.PostForm.Get("Action"), -1))
	}))
	t.Cleanup(server.Close)

	return server, last
}

var roleCredentials = Credentials{AccessKeyID: "ASIAROLE", SecretAccessKey: "role-secret", SessionToken: "role-token", Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}

func retrieve(t *testing.T, env environment) (Credentials, error) {
	t.Helper()

	return chain{env: env}.Retrieve(t.Context())
}

func TestChainReadsTheEnvironment(t *testing.T) {
	env := testEnvironment(t, map[string]string{"AWS_ACCESS_KEY_ID": "AKIDENV", "AWS_SECRET_ACCESS_KEY": "env-secret", "AWS_SESSION_TOKEN": "env-token"})
	writeFile(t, env.home, ".aws/credentials", "[default]\naws_access_key_id = AKIDFILE\naws_secret_access_key = file-secret\n")

	got, err := retrieve(t, env)
	if want := (Credentials{AccessKeyID: "AKIDENV", SecretAccessKey: "env-secret", SessionToken: "env-token"}); err != nil || got != want {
		t.Errorf("Retrieve = %+v, %v; want %+v", got, err, want)
	}
}

func TestChainReadsTheProfileThatAWSProfileNames(t *testing.T) {
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "deploy"})
	writeFile(t, env.home, ".aws/config", "[default]\nregion = us-east-1\n\n[profile deploy]\nregion = eu-west-1\n  s3 =\n    max_concurrent_requests = 20\n")
	writeFile(t, env.home, ".aws/credentials", "[default]\naws_access_key_id = AKIDDEFAULT\naws_secret_access_key = default-secret\n\n[deploy]\naws_access_key_id = AKIDDEPLOY ; a comment\naws_secret_access_key = deploy-secret\n")

	got, err := retrieve(t, env)
	if want := (Credentials{AccessKeyID: "AKIDDEPLOY", SecretAccessKey: "deploy-secret"}); err != nil || got != want {
		t.Errorf("Retrieve = %+v, %v; want %+v", got, err, want)
	}
}

// A profile with role_arn and source_profile signs AssumeRole with the
// source profile's keys.
func TestChainAssumesAProfilesRole(t *testing.T) {
	sts, last := fakeSTS(t)
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "admin", "AWS_ENDPOINT_URL_STS": sts.URL})
	writeFile(t, env.home, ".aws/config", "[profile admin]\nrole_arn = arn:aws:iam::123456789012:role/admin\nsource_profile = base\nexternal_id = acme\nrole_session_name = deploys\nduration_seconds = 900\n")
	writeFile(t, env.home, ".aws/credentials", "[base]\naws_access_key_id = AKIDBASE\naws_secret_access_key = base-secret\n")

	got, err := retrieve(t, env)
	if err != nil || got != roleCredentials {
		t.Fatalf("Retrieve = %+v, %v; want %+v", got, err, roleCredentials)
	}
	form := last.PostForm
	for name, want := range map[string]string{"Action": "AssumeRole", "RoleArn": "arn:aws:iam::123456789012:role/admin", "ExternalId": "acme", "RoleSessionName": "deploys", "DurationSeconds": "900", "Version": "2011-06-15"} {
		if form.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, form.Get(name), want)
		}
	}
	if auth := last.Header.Get("Authorization"); !strings.Contains(auth, "Credential=AKIDBASE/") || !strings.Contains(auth, "/eu-west-1/sts/aws4_request") {
		t.Errorf("AssumeRole was signed with %q, want the base profile's keys for STS in eu-west-1", auth)
	}
}

// A profile whose credential_source is Environment assumes its role with
// the environment's keys.
func TestChainAssumesARoleWithACredentialSource(t *testing.T) {
	sts, last := fakeSTS(t)
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "admin", "AWS_ENDPOINT_URL_STS": sts.URL})
	writeFile(t, env.home, ".aws/config", "[profile admin]\nrole_arn = arn:aws:iam::123456789012:role/admin\ncredential_source = Environment\n")

	if _, err := retrieve(t, env); err == nil || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID isn't set") {
		t.Errorf("without keys in the environment, Retrieve = %v", err)
	}

	vars := map[string]string{"AWS_PROFILE": "admin", "AWS_ENDPOINT_URL_STS": sts.URL, "AWS_ACCESS_KEY_ID": "AKIDENV", "AWS_SECRET_ACCESS_KEY": "env-secret"}
	env.getenv = func(name string) string { return vars[name] }
	// The environment's keys come first in the chain, so ask the profile.
	got, err := env.fromProfile(t.Context())
	if err != nil || got != roleCredentials {
		t.Fatalf("fromProfile = %+v, %v", got, err)
	}
	if auth := last.Header.Get("Authorization"); !strings.Contains(auth, "Credential=AKIDENV/") {
		t.Errorf("AssumeRole was signed with %q, want the environment's keys", auth)
	}
}

func TestChainTradesAWebIdentityToken(t *testing.T) {
	sts, last := fakeSTS(t)
	token := writeFile(t, t.TempDir(), "token", "eyJhbGciOi.pod-token\n")
	env := testEnvironment(t, map[string]string{"AWS_WEB_IDENTITY_TOKEN_FILE": token, "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/pod", "AWS_ENDPOINT_URL_STS": sts.URL})

	got, err := retrieve(t, env)
	if err != nil || got != roleCredentials {
		t.Fatalf("Retrieve = %+v, %v", got, err)
	}
	if form := last.PostForm; form.Get("Action") != "AssumeRoleWithWebIdentity" || form.Get("WebIdentityToken") != "eyJhbGciOi.pod-token" || form.Get("RoleArn") != "arn:aws:iam::123456789012:role/pod" {
		t.Errorf("STS got %v", form)
	}
	if auth := last.Header.Get("Authorization"); auth != "" {
		t.Errorf("AssumeRoleWithWebIdentity was signed: %q", auth)
	}
}

func TestChainNamesSTSErrors(t *testing.T) {
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>Not authorized to perform sts:AssumeRoleWithWebIdentity</Message></Error></ErrorResponse>`)
	}))
	defer sts.Close()
	token := writeFile(t, t.TempDir(), "token", "pod-token")
	env := testEnvironment(t, map[string]string{"AWS_WEB_IDENTITY_TOKEN_FILE": token, "AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/pod", "AWS_ENDPOINT_URL_STS": sts.URL})

	_, err := retrieve(t, env)
	if want := "STS AssumeRoleWithWebIdentity for arn:aws:iam::123456789012:role/pod answered AccessDenied: Not authorized"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Retrieve = %v, want an error that says %q", err, want)
	}
}

// metadataServer answers with the ECS and EC2 metadata endpoints' JSON.
const metadataAnswer = `{"Code":"Success","AccessKeyId":"ASIAMETA","SecretAccessKey":"meta-secret","Token":"meta-token","Expiration":"2030-01-01T00:00:00Z"}`

var metadataCredentialsWant = Credentials{AccessKeyID: "ASIAMETA", SecretAccessKey: "meta-secret", SessionToken: "meta-token", Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}

func TestChainAsksTheContainerEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/credentials/task" || r.Header.Get("Authorization") != "pod-identity-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, metadataAnswer)
	}))
	defer server.Close()
	tokenFile := writeFile(t, t.TempDir(), "token", "pod-identity-token\n")

	relative := testEnvironment(t, map[string]string{"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/v2/credentials/task", "AWS_CONTAINER_AUTHORIZATION_TOKEN": "pod-identity-token"})
	relative.containerHost = server.URL
	if got, err := retrieve(t, relative); err != nil || got != metadataCredentialsWant {
		t.Errorf("with a relative URI, Retrieve = %+v, %v", got, err)
	}

	full := testEnvironment(t, map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": server.URL + "/v2/credentials/task", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": tokenFile})
	if got, err := retrieve(t, full); err != nil || got != metadataCredentialsWant {
		t.Errorf("with a full URI and a token file, Retrieve = %+v, %v", got, err)
	}
}

// A full URI over HTTP must stay on this machine or ECS's and EKS's
// addresses, so the token isn't sent in the clear.
func TestChainRefusesAContainerURIOnAnotherHost(t *testing.T) {
	env := testEnvironment(t, map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://credentials.example.com/creds", "AWS_CONTAINER_AUTHORIZATION_TOKEN": "secret"})

	_, err := retrieve(t, env)
	if err == nil || !strings.Contains(err.Error(), "over HTTP it must be on this machine") {
		t.Errorf("Retrieve = %v", err)
	}
	for _, allowed := range []string{"https://credentials.example.com/creds", "http://127.0.0.1:8080/creds", "http://169.254.170.23/v1/credentials", "http://[fd00:ec2::23]/v1/credentials", "http://localhost/creds"} {
		if err := checkContainerURI(allowed); err != nil {
			t.Errorf("checkContainerURI(%s) = %v", allowed, err)
		}
	}
}

func TestChainAsksTheInstanceMetadataServiceWithASessionToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" && r.Header.Get("X-Aws-Ec2-Metadata-Token-Ttl-Seconds") != "":
			fmt.Fprint(w, "imds-token")
		case r.Header.Get("X-Aws-Ec2-Metadata-Token") != "imds-token":
			http.Error(w, "", http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			fmt.Fprint(w, "web-server\n")
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/web-server":
			fmt.Fprint(w, metadataAnswer)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	env := testEnvironment(t, map[string]string{"AWS_EC2_METADATA_DISABLED": "", "AWS_EC2_METADATA_SERVICE_ENDPOINT": server.URL + "/"})

	if got, err := retrieve(t, env); err != nil || got != metadataCredentialsWant {
		t.Errorf("Retrieve = %+v, %v", got, err)
	}
}

func TestChainTradesAnSSOLogin(t *testing.T) {
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/federation/credentials" || query.Get("account_id") != "123456789012" || query.Get("role_name") != "Developer" || r.Header.Get("X-Amz-Sso_bearer_token") != "sso-access-token" {
			http.Error(w, "", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"roleCredentials":{"accessKeyId":"ASIASSO","secretAccessKey":"sso-secret","sessionToken":"sso-token","expiration":1893456000000}}`)
	}))
	defer portal.Close()
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "dev", "AWS_ENDPOINT_URL_SSO": portal.URL})
	writeFile(t, env.home, ".aws/config", "[profile dev]\nsso_session = acme\nsso_account_id = 123456789012\nsso_role_name = Developer\n\n[sso-session acme]\nsso_region = us-east-1\nsso_start_url = https://acme.awsapps.com/start\n")

	if _, err := retrieve(t, env); err == nil || !strings.Contains(err.Error(), "run aws sso login --profile dev") {
		t.Errorf("before logging in, Retrieve = %v", err)
	}

	sum := sha1.Sum([]byte("acme"))
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	writeFile(t, env.home, ".aws/sso/cache/"+hex.EncodeToString(sum[:])+".json", `{"accessToken":"sso-access-token","expiresAt":"`+expires+`"}`)

	got, err := retrieve(t, env)
	if want := (Credentials{AccessKeyID: "ASIASSO", SecretAccessKey: "sso-secret", SessionToken: "sso-token", Expires: time.UnixMilli(1893456000000)}); err != nil || got != want {
		t.Errorf("Retrieve = %+v, %v; want %+v", got, err, want)
	}
}

func TestChainRunsACredentialProcess(t *testing.T) {
	env := testEnvironment(t, nil)
	writeFile(t, env.home, ".aws/config", `[default]
credential_process = echo '{"Version": 1, "AccessKeyId": "AKIDPROCESS", "SecretAccessKey": "process-secret", "Expiration": "2030-01-01T00:00:00Z"}'
`)

	got, err := retrieve(t, env)
	if want := (Credentials{AccessKeyID: "AKIDPROCESS", SecretAccessKey: "process-secret", Expires: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}); err != nil || got != want {
		t.Errorf("Retrieve = %+v, %v; want %+v", got, err, want)
	}
}

// A chain that finds nothing says where it looked.
func TestChainNamesWhereItLooked(t *testing.T) {
	_, err := retrieve(t, testEnvironment(t, nil))

	if !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("Retrieve = %v, want ErrNoCredentials", err)
	}
	for _, looked := range []string{"AWS_ACCESS_KEY_ID isn't set", "no default profile", "AWS_WEB_IDENTITY_TOKEN_FILE isn't set", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI and AWS_CONTAINER_CREDENTIALS_FULL_URI aren't set", "AWS_EC2_METADATA_DISABLED is true"} {
		if !strings.Contains(err.Error(), looked) {
			t.Errorf("the error doesn't say %q:\n%v", looked, err)
		}
	}
}

// A profile that's asked for by name and fails stops the chain, rather than
// handing over to another identity.
func TestChainStopsAtAProfileThatFails(t *testing.T) {
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "missing"})
	writeFile(t, env.home, ".aws/config", "[profile cycle]\nrole_arn = arn:aws:iam::123456789012:role/a\nsource_profile = other\n\n[profile other]\nrole_arn = arn:aws:iam::123456789012:role/b\nsource_profile = cycle\n")

	if _, err := retrieve(t, env); err == nil || errors.Is(err, ErrNoCredentials) || !strings.Contains(err.Error(), "AWS_PROFILE is set to missing") {
		t.Errorf("with a missing profile, Retrieve = %v", err)
	}

	vars := map[string]string{"AWS_PROFILE": "cycle", "AWS_EC2_METADATA_DISABLED": "true"}
	env.getenv = func(name string) string { return vars[name] }
	if _, err := retrieve(t, env); err == nil || !strings.Contains(err.Error(), "cycle, other, cycle name each other") {
		t.Errorf("with a source_profile cycle, Retrieve = %v", err)
	}
}

// An SSO login that has expired is refreshed through SSO OIDC with the
// cached refresh token, and the cache keeps the new tokens.
func TestChainRefreshesAnExpiredSSOLogin(t *testing.T) {
	refreshes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			var body map[string]string
			if err := json.UnmarshalRead(r.Body, &body); err != nil || body["grantType"] != "refresh_token" || body["clientId"] != "client" || body["clientSecret"] != "client-secret" {
				http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
				return
			}
			if body["refreshToken"] != "refresh-1" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			refreshes++
			fmt.Fprint(w, `{"accessToken":"new-access-token","expiresIn":3600,"refreshToken":"refresh-2","tokenType":"Bearer"}`)
		case "/federation/credentials":
			if r.Header.Get("X-Amz-Sso_bearer_token") != "new-access-token" {
				http.Error(w, "", http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"roleCredentials":{"accessKeyId":"ASIASSO","secretAccessKey":"sso-secret","sessionToken":"sso-token","expiration":1893456000000}}`)
		}
	}))
	defer server.Close()
	env := testEnvironment(t, map[string]string{"AWS_PROFILE": "dev", "AWS_ENDPOINT_URL_SSO": server.URL, "AWS_ENDPOINT_URL_SSO_OIDC": server.URL})
	writeFile(t, env.home, ".aws/config", "[profile dev]\nsso_session = acme\nsso_account_id = 123456789012\nsso_role_name = Developer\n\n[sso-session acme]\nsso_region = us-east-1\nsso_start_url = https://acme.awsapps.com/start\n")
	sum := sha1.Sum([]byte("acme"))
	cache := writeFile(t, env.home, ".aws/sso/cache/"+hex.EncodeToString(sum[:])+".json", `{"startUrl":"https://acme.awsapps.com/start","accessToken":"old-access-token","expiresAt":"2026-01-01T00:00:00UTC","refreshToken":"refresh-1","clientId":"client","clientSecret":"client-secret","registrationExpiresAt":"2099-01-01T00:00:00Z"}`)

	got, err := retrieve(t, env)
	if want := (Credentials{AccessKeyID: "ASIASSO", SecretAccessKey: "sso-secret", SessionToken: "sso-token", Expires: time.UnixMilli(1893456000000)}); err != nil || got != want {
		t.Fatalf("Retrieve = %+v, %v; want %+v", got, err, want)
	}
	var saved map[string]string
	data, _ := os.ReadFile(cache)
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	expires, _ := time.Parse(time.RFC3339, saved["expiresAt"])
	if saved["accessToken"] != "new-access-token" || saved["refreshToken"] != "refresh-2" || saved["startUrl"] != "https://acme.awsapps.com/start" || time.Until(expires) < 50*time.Minute {
		t.Errorf("the cache holds %s", data)
	}

	// The refreshed token is used until its refresh window.
	if _, err := retrieve(t, env); err != nil || refreshes != 1 {
		t.Errorf("Retrieve again = %v, after %d refreshes", err, refreshes)
	}

	writeFile(t, env.home, ".aws/sso/cache/"+hex.EncodeToString(sum[:])+".json", `{"accessToken":"old-access-token","expiresAt":"2026-01-01T00:00:00Z","refreshToken":"revoked","clientId":"client","clientSecret":"client-secret"}`)
	if _, err := retrieve(t, env); err == nil || !strings.Contains(err.Error(), "has expired, and refreshing it answered 400") || !strings.Contains(err.Error(), "run aws sso login --profile dev") {
		t.Errorf("with a revoked refresh token, Retrieve = %v", err)
	}
}
