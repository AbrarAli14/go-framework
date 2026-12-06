// Package ses provides a [mail.Transport] that delivers email through the
// Amazon SES v2 API, signing each request with AWS Signature Version 4.
//
// Construct a [Transport] with [New] from your application's [config.SES]
// configuration:
//
//	transport := ses.New(cfg.Mail.SES)
//	err := transport.Send(ctx, email)
package ses

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/httpclient"
	"go.laravel.com/internal/aws"
	"go.laravel.com/internal/refusal"
	"go.laravel.com/internal/telemetry"
	"go.laravel.com/mail"
)

// Transport implements [mail.Transport] using the Amazon SES v2
// SendEmail API.
type Transport struct {
	configurationSet string
	endpoint         string
	region           func() string
	credentials      aws.Provider
}

// New constructs a [Transport] from cfg. When static credentials are provided
// in cfg.Credentials, requests are signed with those keys; otherwise New uses
// the standard AWS credential chain such as an IAM instance role.
func New(cfg config.SES) *Transport {
	return &Transport{
		configurationSet: cfg.ConfigurationSet,
		endpoint:         strings.TrimRight(cfg.Endpoint, "/"),
		region:           aws.Region(cfg.Region, cfg.Endpoint),
		credentials:      aws.CredentialsFor(cfg.Credentials),
	}
}

type destination struct {
	ToAddresses  []string `json:",omitempty"`
	CcAddresses  []string `json:",omitempty"`
	BccAddresses []string `json:",omitempty"`
}

type tag struct {
	Name  string
	Value string
}

type request struct {
	Destination destination
	Content     struct {
		Raw struct {
			Data []byte
		}
	}
	EmailTags            []tag  `json:",omitempty"`
	ConfigurationSetName string `json:",omitempty"`
}

// Send encodes email as a raw MIME message and delivers it through Amazon SES.
// It returns an error if the email has neither an HTML nor a plain-text body,
// if MIME encoding or request signing fails, or if the HTTP request fails, and
// returns a [*mail.RejectedError] on non-2xx responses. Send uses the
// application's HTTP client from ctx, so the request appears in traces and
// httpclienttest fakes answer it, and panics if ctx does not carry an
// application scope.
func (t *Transport) Send(ctx context.Context, email *mail.Email) error {
	if email.HTML == "" && email.Text == "" {
		return errors.New("ses: SES needs an HTML or text body")
	}
	raw, err := email.MIME(ctx)
	if err != nil {
		return err
	}

	body := request{
		Destination: destination{
			ToAddresses:  emails(email.To),
			CcAddresses:  emails(email.CC),
			BccAddresses: emails(email.BCC),
		},
		ConfigurationSetName: t.configurationSet,
	}
	body.Content.Raw.Data = raw
	for _, name := range slices.Sorted(maps.Keys(email.Tags)) {
		body.EmailTags = append(body.EmailTags, tag{Name: name, Value: email.Tags[name]})
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}

	region := t.region()
	endpoint := cmp.Or(t.endpoint, "https://email."+region+".amazonaws.com")
	// Each attempt is signed as it's sent, over its final headers, such as
	// its traceparent, and a fresh timestamp.
	signer := aws.Signer{Credentials: t.credentials, Region: region, Service: "ses"}
	hash := aws.PayloadHash(data)
	res, err := httpclient.Timeout(30*time.Second).
		Body(data, "application/json").
		BeforeSending(func(req *http.Request) error {
			if err := signer.Sign(req.Context(), req, hash); err != nil {
				return fmt.Errorf("couldn't sign the request: %w", err)
			}
			return nil
		}).
		Post(ctx, endpoint+"/v2/email/outbound-emails")
	if err != nil {
		return fmt.Errorf("ses: couldn't send the email: %w", err)
	}
	if !res.Successful() {
		return &mail.RejectedError{Provider: "SES", Status: res.Status, Err: fmt.Errorf("ses: SES rejected the email with HTTP %d: %s", res.Status, refusal.Message(res))}
	}

	var created struct {
		MessageID string `json:"MessageId"`
	}
	if json.Unmarshal(res.Body, &created) == nil {
		telemetry.SetProviderMessageID(ctx, "mail.provider.message_id", created.MessageID)
	}

	return nil
}

func emails(addresses []mail.Address) []string {
	list := make([]string, len(addresses))
	for i, address := range addresses {
		list[i] = address.Email
	}

	return list
}
