package crypt_test

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"go.laravel.com/crypt"
)

func TestEncryptedReadsLaravelClassicsCiphertextAndReportsAPreviousKey(t *testing.T) {
	e, err := crypt.New(key(crypt.AES256CBC, "\x07"), crypt.AES256CBC, key(crypt.AES256CBC, "\x09"))
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		payload, want string
		previousKey   bool
	}{
		{laravelAES256CBC, plaintext, false},
		{laravelPreviousKey, "rotated", true},
	} {
		var token crypt.Encrypted[string]
		if err := token.Decrypt(e, test.payload); err != nil || token.Value != test.want || token.UsesPreviousKey() != test.previousKey {
			t.Errorf("Decrypt = %q (previous key %v), %v, want %q (previous key %v)", token.Value, token.UsesPreviousKey(), err, test.want, test.previousKey)
		}
	}
}

func TestEncryptedReportsAPreviousKeyWithGCM(t *testing.T) {
	old, err := crypt.New(key(crypt.AES256GCM, "\x08"), crypt.AES256GCM)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := crypt.New(key(crypt.AES256GCM, "\x07"), crypt.AES256GCM, key(crypt.AES256GCM, "\x08"))
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		encrypter   *crypt.Encrypter
		previousKey bool
	}{{old, true}, {rotated, false}} {
		payload, err := crypt.Encrypted[string]{Value: "ghp_secret"}.Encrypt(test.encrypter)
		if err != nil {
			t.Fatal(err)
		}
		var token crypt.Encrypted[string]
		if err := token.Decrypt(rotated, payload); err != nil || token.Value != "ghp_secret" || token.UsesPreviousKey() != test.previousKey {
			t.Errorf("Decrypt = %q (previous key %v), %v, want ghp_secret (previous key %v)", token.Value, token.UsesPreviousKey(), err, test.previousKey)
		}
	}
}

type Token string

type Hook struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

func TestEncryptedStoresTextForStringsAndJSONForOtherTypes(t *testing.T) {
	e := encrypter(t, crypt.AES256CBC)

	for _, test := range []struct {
		value interface {
			Encrypt(*crypt.Encrypter) (string, error)
		}
		want string
	}{
		{crypt.Encrypted[string]{Value: "ghp_secret"}, "ghp_secret"},
		{crypt.Encrypted[Token]{Value: "ghp_secret"}, "ghp_secret"},
		{crypt.Encrypted[[]string]{Value: []string{"7f3a", "91c2"}}, `["7f3a","91c2"]`},
		{crypt.Encrypted[map[string]int]{Value: map[string]int{"retries": 3}}, `{"retries":3}`},
		{crypt.Encrypted[Hook]{Value: Hook{URL: "https://example.com/deploy", Secret: "s3"}}, `{"url":"https://example.com/deploy","secret":"s3"}`},
	} {
		payload, err := test.value.Encrypt(e)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := e.DecryptString(payload); err != nil || got != test.want {
			t.Errorf("%T stores %q, %v, want %q", test.value, got, err, test.want)
		}
	}
}

func TestEncryptedDecodesTheJSONThatLaravelClassicEncrypts(t *testing.T) {
	e := encrypter(t, crypt.AES256CBC)
	payload := e.EncryptString(`{"url":"https:\/\/example.com\/deploy","secret":"s3"}`)

	var hook crypt.Encrypted[Hook]
	if err := hook.Decrypt(e, payload); err != nil || hook.Value != (Hook{URL: "https://example.com/deploy", Secret: "s3"}) {
		t.Errorf("Decrypt = %+v, %v", hook.Value, err)
	}

	var codes crypt.Encrypted[[]string]
	if err := codes.Decrypt(e, payload); err == nil || !strings.Contains(err.Error(), "[]string") {
		t.Errorf("Decrypt into the wrong type = %v, want an error naming []string", err)
	}
}

func TestEncryptedValuesStayOutOfJSONAndLogs(t *testing.T) {
	type User struct {
		Name  string
		Token crypt.Encrypted[string]
	}
	user := User{Name: "Taylor", Token: crypt.Encrypted[string]{Value: "ghp_secret"}}

	if encoded, err := json.Marshal(user); err == nil || !strings.Contains(err.Error(), `json:"-"`) {
		t.Errorf("json.Marshal = %s, %v, want an error that says to tag the field", encoded, err)
	}

	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%q"} {
		printed := fmt.Sprintf(verb, user)
		if strings.Contains(printed, "ghp_secret") || strings.Contains(printed, fmt.Sprintf(verb, "ghp_secret")) || !strings.Contains(printed, "Encrypted([redacted])") {
			t.Errorf("%s prints %s", verb, printed)
		}
	}
}
