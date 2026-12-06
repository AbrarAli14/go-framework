package hash_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/hash"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

type hashPassword struct {
	hashed *string
}

func (hashPassword) Name() string        { return "password:hash" }
func (hashPassword) Description() string { return "Hash a password" }

func (c hashPassword) Run(ctx context.Context, _ *console.Console) error {
	hashed, err := hash.Make(ctx, "secret")
	*c.hashed = hashed

	return err
}

func TestCommandsAndTestsHashWithTheApplicationsRounds(t *testing.T) {
	var hashed string
	client := laraveltest.New(t, laravel.Options{Config: laraveltest.Config(), Commands: []laravel.Command{hashPassword{&hashed}}})

	client.Command("password:hash").AssertSuccessful()
	again, err := hash.Make(client.Context(), "secret")
	if err != nil {
		t.Fatal(err)
	}

	for _, h := range []string{hashed, again} {
		if !strings.HasPrefix(h, "$2y$04$") || !hash.Check("secret", h) {
			t.Errorf("the hash %q isn't of secret with the 4 rounds that BCRYPT_ROUNDS sets", h)
		}
	}
	other, _ := hash.Hasher{Rounds: 5}.Make("secret")
	if hash.NeedsRehash(client.Context(), hashed) || !hash.NeedsRehash(client.Context(), other) {
		t.Error("NeedsRehash doesn't compare the hash's rounds with the application's")
	}
}

func TestHashingWithoutTheApplicationsContextPanics(t *testing.T) {
	defer func() {
		if p := fmt.Sprint(recover()); !strings.HasPrefix(p, "hash.Make needs the application's context") {
			t.Errorf("got the panic %q", p)
		}
	}()

	_, _ = hash.Make(t.Context(), "secret")
}

type signUp struct {
	Password string `json:"password"`
}

func (f *signUp) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Password, rule.Required, rule.Max(72), hash.Password))
}

func TestPasswordFieldsRejectWhatBcryptCantHash(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Config: laraveltest.Config(),
		Routes: laravel.Routes{API: func(route *routing.Router, cfg *config.Config) {
			route.Post("/sign-up", func(r *web.Request) *web.Response {
				form, err := r.Validate[signUp]()
				if err != nil {
					return web.Fail(err)
				}
				if _, err := hash.Make(r, form.Password); err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
		}},
	})

	// 25 Japanese characters pass a 72-character limit, but take 75 bytes.
	client.PostJSON("/api/sign-up", map[string]string{"password": strings.Repeat("あ", 25)}).
		AssertUnprocessable().
		AssertInvalidMessage("password", "The password field must not be greater than 72 bytes.")
	client.PostJSON("/api/sign-up", map[string]string{"password": strings.Repeat("あ", 24)}).AssertNoContent()
}
