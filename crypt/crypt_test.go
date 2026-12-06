package crypt_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"testing"

	"go.laravel.com/crypt"
)

var ciphers = []crypt.Cipher{crypt.AES128CBC, crypt.AES256CBC, crypt.AES128GCM, crypt.AES256GCM}

// key returns the fixtures' key for the cipher: bytes of b.
func key(cipher crypt.Cipher, b string) string {
	return strings.Repeat(b, cipher.KeySize())
}

func encrypter(t *testing.T, cipher crypt.Cipher) *crypt.Encrypter {
	t.Helper()

	e, err := crypt.New(key(cipher, "\x07"), cipher)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

// tamper rewrites the JSON inside a payload.
func tamper(t *testing.T, payload string, change func(json string) string) string {
	t.Helper()

	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString([]byte(change(string(raw))))
}

// flip changes the first character of a JSON field's value, keeping it valid
// base64 or hex.
func flip(field string) func(string) string {
	return func(json string) string {
		at := strings.Index(json, `"`+field+`":"`) + len(field) + 4
		replacement := byte('0')
		if json[at] == '0' {
			replacement = '1'
		}

		return json[:at] + string(replacement) + json[at+1:]
	}
}

func TestDecryptsLaravelPayloads(t *testing.T) {
	tests := []struct {
		cipher  crypt.Cipher
		payload string
	}{
		{crypt.AES256CBC, laravelAES256CBC},
		{crypt.AES128CBC, laravelAES128CBC},
		{crypt.AES256GCM, laravelAES256GCM},
		{crypt.AES128GCM, laravelAES128GCM},
	}

	for _, tt := range tests {
		t.Run(tt.cipher.String(), func(t *testing.T) {
			got, err := encrypter(t, tt.cipher).DecryptString(tt.payload)
			if err != nil {
				t.Fatal(err)
			}
			if got != plaintext {
				t.Errorf("DecryptString = %q, want %q", got, plaintext)
			}
		})
	}
}

func TestDecryptsLaravelCookies(t *testing.T) {
	e := encrypter(t, crypt.AES256CBC)

	got, err := e.DecryptString(laravelCookie)
	if err != nil {
		t.Fatal(err)
	}

	prefix := hmac.New(sha1.New, e.Keys()[0])
	prefix.Write([]byte("themev2"))
	if want := hex.EncodeToString(prefix.Sum(nil)) + "|dark"; got != want {
		t.Errorf("DecryptString = %q, want %q", got, want)
	}
}

func TestRoundTrips(t *testing.T) {
	type order struct {
		ID    int      `json:"id"`
		Items []string `json:"items"`
	}

	for _, cipher := range ciphers {
		t.Run(cipher.String(), func(t *testing.T) {
			e := encrypter(t, cipher)

			payload := e.EncryptString(plaintext)
			if got, err := e.DecryptString(payload); err != nil || got != plaintext {
				t.Errorf("DecryptString = %q, %v, want %q", got, err, plaintext)
			}

			payload, err := e.Encrypt(order{ID: 7, Items: []string{"desk", "lamp"}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := e.Decrypt[order](payload)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != 7 || strings.Join(got.Items, ",") != "desk,lamp" {
				t.Errorf("Decrypt = %+v", got)
			}
		})
	}
}

func TestPayloadsUseLaravelsFormat(t *testing.T) {
	formats := map[crypt.Cipher]*regexp.Regexp{
		crypt.AES256CBC: regexp.MustCompile(`^\{"iv":"[A-Za-z0-9+/]{22}==","value":"[A-Za-z0-9+/=]+","mac":"[0-9a-f]{64}","tag":""\}$`),
		crypt.AES256GCM: regexp.MustCompile(`^\{"iv":"[A-Za-z0-9+/]{16}","value":"[A-Za-z0-9+/=]+","mac":"","tag":"[A-Za-z0-9+/]{22}=="\}$`),
	}

	for cipher, format := range formats {
		t.Run(cipher.String(), func(t *testing.T) {
			payload := encrypter(t, cipher).EncryptString(plaintext)

			json, err := base64.StdEncoding.DecodeString(payload)
			if err != nil {
				t.Fatal(err)
			}
			if !format.Match(json) {
				t.Errorf("payload = %s, want it to match %s", json, format)
			}
		})
	}
}

func TestEachPayloadHasItsOwnIV(t *testing.T) {
	for _, cipher := range ciphers {
		e := encrypter(t, cipher)

		first := e.EncryptString(plaintext)
		second := e.EncryptString(plaintext)
		if first == second {
			t.Errorf("%s: two payloads of one value are equal", cipher)
		}
	}
}

func TestRejectsTamperedPayloads(t *testing.T) {
	tests := []struct {
		cipher crypt.Cipher
		field  string
		want   error
	}{
		{crypt.AES256CBC, "iv", crypt.ErrInvalidMAC},
		{crypt.AES256CBC, "value", crypt.ErrInvalidMAC},
		{crypt.AES256CBC, "mac", crypt.ErrInvalidMAC},
		{crypt.AES256GCM, "iv", crypt.ErrDecrypt},
		{crypt.AES256GCM, "value", crypt.ErrDecrypt},
		{crypt.AES256GCM, "tag", crypt.ErrDecrypt},
	}

	for _, tt := range tests {
		t.Run(tt.cipher.String()+"/"+tt.field, func(t *testing.T) {
			e := encrypter(t, tt.cipher)
			payload := e.EncryptString(plaintext)

			_, err := e.DecryptString(tamper(t, payload, flip(tt.field)))
			if !errors.Is(err, tt.want) {
				t.Errorf("DecryptString error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRejectsACBCPayloadWithATag(t *testing.T) {
	withTag := tamper(t, laravelAES256CBC, func(json string) string {
		return strings.Replace(json, `"tag":""`, `"tag":"AAAA"`, 1)
	})

	_, err := encrypter(t, crypt.AES256CBC).DecryptString(withTag)
	if !errors.Is(err, crypt.ErrDecrypt) {
		t.Errorf("DecryptString error = %v, want %v", err, crypt.ErrDecrypt)
	}
}

func TestRejectsValuesThatArentPayloads(t *testing.T) {
	values := map[string]string{
		"empty":         "",
		"not base64":    "not a payload",
		"not JSON":      base64.StdEncoding.EncodeToString([]byte("not json")),
		"no fields":     base64.StdEncoding.EncodeToString([]byte(`{}`)),
		"short IV":      base64.StdEncoding.EncodeToString([]byte(`{"iv":"AAAA","value":"AAAA","mac":"","tag":""}`)),
		"another shape": base64.StdEncoding.EncodeToString([]byte(`["iv","value"]`)),
	}

	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			_, err := encrypter(t, crypt.AES256CBC).DecryptString(value)
			if !errors.Is(err, crypt.ErrInvalidPayload) {
				t.Errorf("DecryptString error = %v, want %v", err, crypt.ErrInvalidPayload)
			}
		})
	}
}

func TestRejectsPayloadsEncryptedWithAnotherKey(t *testing.T) {
	wants := map[crypt.Cipher]error{
		crypt.AES256CBC: crypt.ErrInvalidMAC,
		crypt.AES256GCM: crypt.ErrDecrypt,
	}

	for cipher, want := range wants {
		other, err := crypt.New(key(cipher, "\x09"), cipher)
		if err != nil {
			t.Fatal(err)
		}
		payload := other.EncryptString(plaintext)

		if _, err := encrypter(t, cipher).DecryptString(payload); !errors.Is(err, want) {
			t.Errorf("%s: DecryptString error = %v, want %v", cipher, err, want)
		}
	}
}

func TestDecryptsWithPreviousKeys(t *testing.T) {
	current := key(crypt.AES256CBC, "\x07")
	previous := "base64:" + base64.StdEncoding.EncodeToString([]byte(key(crypt.AES256CBC, "\x09")))

	e, err := crypt.New(current, crypt.AES256CBC, key(crypt.AES256CBC, "\x08"), previous)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := e.DecryptString(laravelPreviousKey); err != nil || got != "rotated" {
		t.Errorf("DecryptString with a previous key = %q, %v, want %q", got, err, "rotated")
	}
	if got, err := e.DecryptString(laravelAES256CBC); err != nil || got != plaintext {
		t.Errorf("DecryptString with the current key = %q, %v, want %q", got, err, plaintext)
	}

	// New payloads use the current key only.
	payload := e.EncryptString("fresh")
	if got, err := encrypter(t, crypt.AES256CBC).DecryptString(payload); err != nil || got != "fresh" {
		t.Errorf("DecryptString of a new payload = %q, %v, want %q", got, err, "fresh")
	}
}

func TestGeneratedKeysAreValidForTheirCipher(t *testing.T) {
	for _, cipher := range ciphers {
		generated := crypt.GenerateKey(cipher)

		encoded, ok := strings.CutPrefix(generated, "base64:")
		if !ok {
			t.Fatalf("GenerateKey(%s) = %q, want a base64: prefix", cipher, generated)
		}
		if raw, err := base64.StdEncoding.DecodeString(encoded); err != nil || len(raw) != cipher.KeySize() {
			t.Errorf("GenerateKey(%s) holds %d bytes, %v, want %d", cipher, len(raw), err, cipher.KeySize())
		}
		if _, err := crypt.New(generated, cipher); err != nil {
			t.Errorf("New(GenerateKey(%s)): %v", cipher, err)
		}
		if generated == crypt.GenerateKey(cipher) {
			t.Errorf("GenerateKey(%s) returned the same key twice", cipher)
		}
	}
}

func TestInvalidKeysAreErrors(t *testing.T) {
	valid := key(crypt.AES256CBC, "\x07")

	tests := []struct {
		name     string
		key      string
		previous []string
		want     string
	}{
		{"wrong size", key(crypt.AES128CBC, "\x07"), nil, "is 16 bytes, but AES-256-CBC needs 32"},
		{"wrong size once decoded", "base64:" + base64.StdEncoding.EncodeToString([]byte("short")), nil, "is 5 bytes, but AES-256-CBC needs 32"},
		{"invalid base64", "base64:***", nil, "isn't valid base64"},
		{"invalid previous key", valid, []string{valid, "short"}, "key 2 of APP_PREVIOUS_KEYS isn't a valid AES-256-CBC key"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := crypt.New(tt.key, crypt.AES256CBC, tt.previous...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("New error = %v, want it to contain %q", err, tt.want)
			}
		})
	}

	if _, err := crypt.New("", crypt.AES256CBC); !errors.Is(err, crypt.ErrMissingKey) {
		t.Errorf("New with no key: error = %v, want %v", err, crypt.ErrMissingKey)
	}
}

func TestParsesCipherNames(t *testing.T) {
	for name, want := range map[string]crypt.Cipher{
		"aes-256-cbc": crypt.AES256CBC,
		"AES-128-CBC": crypt.AES128CBC,
		"Aes-256-Gcm": crypt.AES256GCM,
		"aes-128-gcm": crypt.AES128GCM,
	} {
		if got, err := crypt.ParseCipher(name); err != nil || got != want {
			t.Errorf("ParseCipher(%q) = %v, %v, want %v", name, got, err, want)
		}
	}

	if _, err := crypt.ParseCipher("des-ede3"); err == nil || !strings.Contains(err.Error(), `"des-ede3" isn't supported`) {
		t.Errorf("ParseCipher of an unknown cipher: error = %v", err)
	}
	if got := crypt.AES128GCM.String(); got != "AES-128-GCM" {
		t.Errorf("String = %q, want AES-128-GCM", got)
	}
}
