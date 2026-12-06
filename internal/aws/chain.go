package aws

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrNoCredentials means no provider in the default chain found
// credentials. The error that wraps it says where each one looked.
var ErrNoCredentials = errors.New("aws: no credentials found")

// DefaultChain returns a provider that finds credentials where the AWS SDKs
// do, in this order:
//
//  1. AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, and AWS_SESSION_TOKEN.
//  2. The profile that AWS_PROFILE names, or the default profile, in the
//     shared config and credentials files: its keys, a role it assumes
//     through STS with role_arn, its SSO login, or its credential_process.
//  3. A web identity token, from AWS_WEB_IDENTITY_TOKEN_FILE and
//     AWS_ROLE_ARN, as EKS gives pods.
//  4. The ECS container endpoint, from AWS_CONTAINER_CREDENTIALS_RELATIVE_URI
//     or AWS_CONTAINER_CREDENTIALS_FULL_URI.
//  5. The EC2 instance metadata service, unless AWS_EC2_METADATA_DISABLED
//     is true.
//
// It keeps the credentials it finds until five minutes before they expire,
// and fetches new ones once for every request that needs them.
func DefaultChain() Provider {
	env := systemEnvironment()

	return newCache(chain{env: env}, env.now)
}

// An environment is where the chain looks for credentials.
type environment struct {
	getenv func(name string) string
	home   string
	// client calls STS and SSO.
	client *http.Client
	// local calls the ECS and EC2 metadata endpoints, which no proxy may
	// stand between.
	local *http.Client
	// containerHost is the ECS endpoint that a relative URI is on.
	containerHost string
	now           func() time.Time
}

func systemEnvironment() environment {
	home, _ := os.UserHomeDir()
	dialer := &net.Dialer{Timeout: time.Second}

	return environment{
		getenv:        os.Getenv,
		home:          home,
		client:        &http.Client{Timeout: 30 * time.Second},
		local:         &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext}},
		containerHost: "http://169.254.170.2",
		now:           time.Now,
	}
}

// notLoaded means a provider has nothing to offer here, so the chain tries
// the next one. Every other error stops the chain, since a provider that
// was asked for and fails shouldn't hand over to another identity.
type notLoaded struct {
	reason string
	// cause is the error that left the provider with nothing, if any.
	cause error
}

func (e notLoaded) Error() string {
	return "aws: " + e.reason
}

func (e notLoaded) Unwrap() error {
	return e.cause
}

// required turns a provider having nothing to offer into a failure, for a
// provider that configuration asked for by name.
func required(err error) error {
	if skipped, ok := errors.AsType[notLoaded](err); ok {
		return errors.New(skipped.Error())
	}

	return err
}

type providerFunc func(ctx context.Context) (Credentials, error)

func (f providerFunc) Retrieve(ctx context.Context) (Credentials, error) {
	return f(ctx)
}

type chain struct {
	env environment
}

func (c chain) Retrieve(ctx context.Context) (Credentials, error) {
	var tried []string
	for _, provider := range []providerFunc{c.env.fromEnvironment, c.env.fromProfile, c.env.fromWebIdentity, c.env.fromContainer, c.env.fromInstance} {
		credentials, err := provider(ctx)
		if skipped, ok := errors.AsType[notLoaded](err); ok {
			tried = append(tried, skipped.reason)
			continue
		}

		return credentials, err
	}

	return Credentials{}, fmt.Errorf("%w: %s", ErrNoCredentials, strings.Join(tried, "; "))
}

func (e environment) region() string {
	return cmp.Or(e.getenv("AWS_REGION"), e.getenv("AWS_DEFAULT_REGION"))
}

func (e environment) fromEnvironment(context.Context) (Credentials, error) {
	id, secret := e.getenv("AWS_ACCESS_KEY_ID"), e.getenv("AWS_SECRET_ACCESS_KEY")
	switch {
	case id == "" && secret == "":
		return Credentials{}, notLoaded{reason: "AWS_ACCESS_KEY_ID isn't set"}
	case id == "" || secret == "":
		return Credentials{}, errors.New("aws: set both AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or neither")
	}

	return Credentials{AccessKeyID: id, SecretAccessKey: secret, SessionToken: e.getenv("AWS_SESSION_TOKEN")}, nil
}

func (e environment) fromWebIdentity(ctx context.Context) (Credentials, error) {
	tokenFile, role := e.getenv("AWS_WEB_IDENTITY_TOKEN_FILE"), e.getenv("AWS_ROLE_ARN")
	switch {
	case tokenFile == "" && role == "":
		return Credentials{}, notLoaded{reason: "AWS_WEB_IDENTITY_TOKEN_FILE isn't set"}
	case tokenFile == "" || role == "":
		return Credentials{}, errors.New("aws: set both AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN, or neither")
	}

	return e.assumeRoleWithWebIdentity(ctx, e.region(), role, e.getenv("AWS_ROLE_SESSION_NAME"), tokenFile)
}

// fromContainer asks the endpoint that ECS, or EKS Pod Identity, gives the
// container.
func (e environment) fromContainer(ctx context.Context) (Credentials, error) {
	var link string
	if relative := e.getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"); relative != "" {
		link = e.containerHost + relative
	} else if full := e.getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); full != "" {
		if err := checkContainerURI(full); err != nil {
			return Credentials{}, err
		}
		link = full
	} else {
		return Credentials{}, notLoaded{reason: "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI and AWS_CONTAINER_CREDENTIALS_FULL_URI aren't set"}
	}

	token := e.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")
	if file := e.getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); file != "" {
		contents, err := os.ReadFile(file)
		if err != nil {
			return Credentials{}, fmt.Errorf("aws: reading AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE: %w", err)
		}
		token = strings.TrimSpace(string(contents))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return Credentials{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	var answer metadataCredentials
	if err := fetchJSON(e.local, req, &answer); err != nil {
		return Credentials{}, fmt.Errorf("aws: the container credentials endpoint: %w", err)
	}

	return answer.credentials()
}

// checkContainerURI allows HTTPS, and HTTP only to this machine or to the
// addresses ECS and EKS serve credentials from, so a full URI can't send the
// token in the clear to another host.
func checkContainerURI(raw string) error {
	link, err := url.Parse(raw)
	if err != nil || link.Host == "" {
		return fmt.Errorf("aws: AWS_CONTAINER_CREDENTIALS_FULL_URI is %q, which isn't a URL", raw)
	}
	if link.Scheme == "https" {
		return nil
	}
	host := link.Hostname()
	ip := net.ParseIP(host)
	allowed := host == "localhost" || ip != nil && (ip.IsLoopback() || ip.Equal(net.ParseIP("169.254.170.2")) || ip.Equal(net.ParseIP("169.254.170.23")) || ip.Equal(net.ParseIP("fd00:ec2::23")))
	if link.Scheme != "http" || !allowed {
		return fmt.Errorf("aws: AWS_CONTAINER_CREDENTIALS_FULL_URI is %q, but over HTTP it must be on this machine or an ECS or EKS address", raw)
	}

	return nil
}

// fromInstance asks the EC2 instance metadata service for the instance
// role's credentials.
func (e environment) fromInstance(ctx context.Context) (Credentials, error) {
	read, err := e.metadata(ctx)
	if err != nil {
		return Credentials{}, err
	}
	roles, err := read("iam/security-credentials/")
	role, _, _ := strings.Cut(strings.TrimSpace(string(roles)), "\n")
	if err != nil || role == "" {
		return Credentials{}, notLoaded{reason: "the EC2 instance has no IAM role"}
	}

	answer, err := read("iam/security-credentials/" + url.PathEscape(role))
	var given metadataCredentials
	if err == nil {
		err = json.Unmarshal(answer, &given)
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("aws: the EC2 instance metadata service: %w", err)
	}

	return given.credentials()
}

func (e environment) metadataDisabled() bool {
	return strings.EqualFold(e.getenv("AWS_EC2_METADATA_DISABLED"), "true")
}

// metadata starts a session with the EC2 instance metadata service, as
// IMDSv2 requires, and returns a function that reads a path under
// /latest/meta-data/ with the session's token. It fails with notLoaded when
// the service is turned off or doesn't answer.
func (e environment) metadata(ctx context.Context) (func(path string) ([]byte, error), error) {
	if e.metadataDisabled() {
		return nil, notLoaded{reason: "AWS_EC2_METADATA_DISABLED is true"}
	}
	endpoint := strings.TrimRight(cmp.Or(e.getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT"), "http://169.254.169.254"), "/")

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint+"/latest/api/token", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
	token, err := send(e.local, req)
	if err != nil {
		return nil, notLoaded{reason: "the EC2 instance metadata service didn't answer: " + err.Error(), cause: err}
	}

	return func(path string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/latest/meta-data/"+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Aws-Ec2-Metadata-Token", string(token))

		return send(e.local, req)
	}, nil
}

// metadataCredentials are what the ECS and EC2 metadata endpoints answer.
type metadataCredentials struct {
	Code            string `json:"Code"`
	Message         string `json:"Message"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	Token           string `json:"Token"`
	Expiration      string `json:"Expiration"`
}

func (m metadataCredentials) credentials() (Credentials, error) {
	if m.Code != "" && m.Code != "Success" {
		return Credentials{}, fmt.Errorf("aws: the metadata service answered %s: %s", m.Code, m.Message)
	}
	if m.AccessKeyID == "" || m.SecretAccessKey == "" {
		return Credentials{}, errors.New("aws: the metadata service answered without keys")
	}
	credentials := Credentials{AccessKeyID: m.AccessKeyID, SecretAccessKey: m.SecretAccessKey, SessionToken: m.Token}
	if m.Expiration != "" {
		expires, err := time.Parse(time.RFC3339, m.Expiration)
		if err != nil {
			return Credentials{}, fmt.Errorf("aws: the metadata service's expiration %q: %w", m.Expiration, err)
		}
		credentials.Expires = expires
	}

	return credentials, nil
}

// An httpError is an answer other than 200.
type httpError struct {
	status int
	body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("answered %d: %s", e.status, cmp.Or(strings.TrimSpace(e.body), http.StatusText(e.status)))
}

func send(client *http.Client, req *http.Request) ([]byte, error) {
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return body, &httpError{status: res.StatusCode, body: string(body[:min(len(body), 512)])}
	}

	return body, nil
}

func fetchJSON(client *http.Client, req *http.Request, dst any) error {
	body, err := send(client, req)
	if err != nil {
		return err
	}

	return json.Unmarshal(body, dst)
}
