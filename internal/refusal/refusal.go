// Package refusal reads why a service's API refused a request.
package refusal

import (
	"encoding/json/v2"
	"strings"

	"go.laravel.com/httpclient"
)

// Message returns the "message" field of res's JSON body, which APIs such
// as Resend, Amazon SES, Meilisearch, and Typesense use to say why they
// refused a request, or else res's body as text.
func Message(res *httpclient.Response) string {
	var refusal struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(res.Body, &refusal) == nil && refusal.Message != "" {
		return refusal.Message
	}

	return strings.TrimSpace(res.Text())
}
