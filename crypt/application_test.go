package crypt_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/laraveltest"
)

type sealToken struct {
	payload *string
}

func (sealToken) Name() string        { return "token:seal" }
func (sealToken) Description() string { return "Encrypt a token" }

func (c sealToken) Run(ctx context.Context, _ *console.Console) error {
	payload, err := crypt.Encrypt(ctx, map[string]string{"token": "ghp_secret"})
	*c.payload = payload

	return err
}

func TestCommandsAndTestsEncryptWithTheApplicationsKey(t *testing.T) {
	var payload string
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Commands: []laravel.Command{sealToken{&payload}}})

	client.Command("token:seal").AssertSuccessful()

	decrypted, err := crypt.Decrypt[map[string]string](client.Context(), payload)
	if err != nil || decrypted["token"] != "ghp_secret" {
		t.Fatalf("the test's context decrypts %v, %v", decrypted, err)
	}
	app := config.From(client.Context()).App
	own, err := crypt.New(app.Key, app.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := crypt.EncryptString(client.Context(), "ghp_secret")
	if err != nil {
		t.Fatal(err)
	}
	if token, err := own.DecryptString(sealed); err != nil || token != "ghp_secret" {
		t.Errorf("APP_KEY decrypts %q, %v", token, err)
	}
}

func TestEncryptingWithoutTheApplicationsContextPanics(t *testing.T) {
	defer func() {
		if p := fmt.Sprint(recover()); !strings.HasPrefix(p, "crypt.EncryptString needs the application's context") {
			t.Errorf("got the panic %q", p)
		}
	}()

	_, _ = crypt.EncryptString(t.Context(), "secret")
}
