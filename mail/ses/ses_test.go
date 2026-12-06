package ses_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mail/ses"
)

// appContext returns the context of a test application, whose HTTP client
// the transport sends with.
func appContext(t *testing.T) context.Context {
	t.Helper()

	return laraveltest.New(t, laravel.Options{Config: laraveltest.Config()}).Context()
}

func render(t *testing.T, message mail.Message) *mail.Email {
	t.Helper()
	mailer, err := mail.New(mail.Options{Config: config.Default(), Transports: map[string]mail.Transport{"log": mail.LogTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	email, err := mailer.To(mail.Address{Email: "taylor@laravel.com"}).Render(context.Background(), message)
	if err != nil {
		t.Fatal(err)
	}

	return email
}

func TestSendPostsARawMessageToSES(t *testing.T) {
	var path, authorization string
	var fields map[string]any
	var body struct {
		Destination          map[string][]string
		Content              struct{ Raw struct{ Data []byte } }
		EmailTags            []map[string]string
		ConfigurationSetName string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, authorization = r.URL.Path, r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		if err := verifySignature(r, data, "secret"); err != nil {
			t.Error(err)
		}
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Error(err)
		}
		_, _ = io.WriteString(w, `{"MessageId":"ses-1"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "ENVKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	transport := ses.New(config.SES{Region: "eu-west-1", Credentials: config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}, ConfigurationSet: "transactional", Endpoint: srv.URL})

	err := transport.Send(appContext(t), render(t, mail.Message{
		From:    mail.Address{Name: "Café Zoë", Email: "hello@example.com"},
		Subject: "Receipt",
		Text:    "Thanks",
		BCC:     []mail.Address{{Email: "audit@acme.test"}},
		Tags:    map[string]string{"category": "receipts"},
	}))
	if err != nil {
		t.Fatal(err)
	}

	if path != "/v2/email/outbound-emails" || !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 Credential=AKID/") || !strings.Contains(authorization, "/eu-west-1/ses/aws4_request") {
		t.Errorf("path %s, authorization %s", path, authorization)
	}
	if diff := cmp.Diff(map[string][]string{"ToAddresses": {"taylor@laravel.com"}, "BccAddresses": {"audit@acme.test"}}, body.Destination); diff != "" {
		t.Errorf("destination (-want +got):\n%s", diff)
	}
	if _, ok := fields["FromEmailAddress"]; ok || body.ConfigurationSetName != "transactional" || body.EmailTags[0]["Name"] != "category" {
		t.Errorf("body %v", fields)
	}
	if raw := string(body.Content.Raw.Data); !strings.Contains(raw, "From: =?utf-8?q?Caf=C3=A9_Zo=C3=AB?= <hello@example.com>\r\n") || !strings.Contains(raw, "Subject: Receipt\r\n") || strings.Contains(raw, "audit@acme.test") {
		t.Errorf("raw message:\n%s", raw)
	}
}

func TestASESRejectionShowsItsMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"Email address is not verified."}`)
	}))
	defer srv.Close()

	err := ses.New(config.SES{Region: "us-east-1", Credentials: config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}, Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if err == nil || !strings.Contains(err.Error(), "HTTP 400: Email address is not verified.") {
		t.Errorf("got %v", err)
	}
	if rejected, ok := errors.AsType[*mail.RejectedError](err); !ok || rejected.Status != 400 {
		t.Errorf("got %#v, want a *mail.RejectedError with status 400", err)
	}
}

func TestATransportWithoutKeysSignsWithTheDefaultChain(t *testing.T) {
	var authorization, token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization, token = r.Header.Get("Authorization"), r.Header.Get("X-Amz-Security-Token")
		_, _ = io.WriteString(w, `{"MessageId":"ses-1"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "ASIAROLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "role-secret")
	t.Setenv("AWS_SESSION_TOKEN", "role-token")

	err := ses.New(config.SES{Region: "us-east-1", Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 Credential=ASIAROLE/") || token != "role-token" {
		t.Errorf("authorization %s, token %s", authorization, token)
	}
}

// A transport without a region signs for the one the AWS SDKs find, such as
// AWS_REGION.
func TestSendFindsTheRegion(t *testing.T) {
	var authorization string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"MessageId":"ses-1"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_REGION", "ap-south-1")

	err := ses.New(config.SES{Credentials: config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}, Endpoint: srv.URL}).Send(appContext(t), render(t, mail.Message{Text: "Hi"}))
	if err != nil || !strings.Contains(authorization, "/ap-south-1/ses/aws4_request") {
		t.Errorf("Send = %v, signed with %q", err, authorization)
	}
}

// verifySignature checks the SigV4 signature of the request that r received
// with body, as AWS does, over the headers and body that arrived.
func verifySignature(r *http.Request, body []byte, secret string) error {
	fields := map[string]string{}
	for part := range strings.SplitSeq(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 "), ", ") {
		name, value, _ := strings.Cut(part, "=")
		fields[name] = value
	}
	_, scope, _ := strings.Cut(fields["Credential"], "/")
	date, region, _ := strings.Cut(scope, "/")
	region, _, _ = strings.Cut(region, "/")
	signed := strings.Split(fields["SignedHeaders"], ";")
	if !slices.Contains(signed, "host") || !slices.Contains(signed, "content-type") || !slices.Contains(signed, "x-amz-date") {
		return fmt.Errorf("the signed headers are %v, want host, content-type, and x-amz-date", signed)
	}
	var canonical strings.Builder
	for _, name := range signed {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		canonical.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	hash := sha256.Sum256(body)
	request := strings.Join([]string{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, canonical.String(), fields["SignedHeaders"], hex.EncodeToString(hash[:])}, "\n")
	requestHash := sha256.Sum256([]byte(request))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", r.Header.Get("X-Amz-Date"), scope, hex.EncodeToString(requestHash[:])}, "\n")
	key := []byte("AWS4" + secret)
	for _, part := range []string{date, region, "ses", "aws4_request", toSign} {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	if want := hex.EncodeToString(key); fields["Signature"] != want {
		return fmt.Errorf("the signature is %s, want %s for the request that arrived", fields["Signature"], want)
	}

	return nil
}
