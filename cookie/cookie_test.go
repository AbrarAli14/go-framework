package cookie_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/cookie"
	"go.laravel.com/crypt"
)

const (
	key      = "base64:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
	otherKey = "base64:AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI="
)

func encrypter(t *testing.T, key string, previous ...string) *crypt.Encrypter {
	t.Helper()

	e, err := crypt.New(key, crypt.AES256CBC, previous...)
	if err != nil {
		t.Fatal(err)
	}

	return e
}

func TestConstructors(t *testing.T) {
	tests := []struct {
		name string
		got  *http.Cookie
		want *http.Cookie
	}{
		{"Session", cookie.Session("theme", "dark"), &http.Cookie{Name: "theme", Value: "dark", HttpOnly: true}},
		{"New with zero lifetime returns a session cookie", cookie.New("theme", "dark", 0), &http.Cookie{Name: "theme", Value: "dark", HttpOnly: true}},
		{"New", cookie.New("theme", "dark", 90*time.Minute), &http.Cookie{Name: "theme", Value: "dark", MaxAge: 5400, HttpOnly: true}},
		{"New rounds a short lifetime up, since zero means a session cookie", cookie.New("theme", "dark", time.Millisecond), &http.Cookie{Name: "theme", Value: "dark", MaxAge: 1, HttpOnly: true}},
		{"Forever", cookie.Forever("consent", "yes"), &http.Cookie{Name: "consent", Value: "yes", MaxAge: 400 * 24 * 60 * 60, HttpOnly: true}},
		{"Forget", cookie.Forget("tour"), &http.Cookie{Name: "tour", MaxAge: -1, HttpOnly: true}},
	}

	for _, test := range tests {
		if diff := cmp.Diff(test.want, test.got); diff != "" {
			t.Errorf("%s (-want +got):\n%s", test.name, diff)
		}
	}
}

func TestEncryptedValuesDecryptOnlyForTheirCookie(t *testing.T) {
	e := encrypter(t, key)

	value := cookie.Encrypt(e, "theme", "dark")

	if got, ok := cookie.Decrypt(e, "theme", value); !ok || got != "dark" {
		t.Errorf(`Decrypt("theme") = %q, %v, want "dark", true`, got, ok)
	}
	if got, ok := cookie.Decrypt(e, "other", value); ok {
		t.Errorf(`Decrypt("other") = %q, true, want false: the value belongs to another cookie`, got)
	}
	if _, ok := cookie.Decrypt(e, "theme", "dark"); ok {
		t.Error("Decrypt accepted a value that was never encrypted")
	}
}

// The plaintext must be Laravel's: the lowercase hex HMAC-SHA1 of the name
// and "v2" under the key, a pipe, and the value.
func TestEncryptedValuesHaveLaravelsPrefix(t *testing.T) {
	e := encrypter(t, key)

	value := cookie.Encrypt(e, "theme", "dark")
	plain, err := e.DecryptString(value)
	if err != nil {
		t.Fatal(err)
	}

	// hash_hmac('sha1', 'themev2', str_repeat("\x01", 32)) in PHP.
	const want = "ffff220319ef5cbe2f9e6dbc84a7a78afb7a7497|dark"
	if plain != want {
		t.Errorf("plaintext = %q, want %q", plain, want)
	}
}

func TestValuesFromAPreviousKeyDecrypt(t *testing.T) {
	old := encrypter(t, otherKey)
	rotated := encrypter(t, key, otherKey)

	value := cookie.Encrypt(old, "theme", "dark")

	if got, ok := cookie.Decrypt(rotated, "theme", value); !ok || got != "dark" {
		t.Errorf("Decrypt = %q, %v, want the value encrypted with the previous key", got, ok)
	}
}

func TestEscapeMatchesRawurlencode(t *testing.T) {
	tests := map[string]string{
		"dark":        "dark",
		"a b":         "a%20b",
		"a+b":         "a%2Bb",
		"a=b;c":       "a%3Db%3Bc",
		"café":        "caf%C3%A9",
		"A-Z_a.z~0":   "A-Z_a.z~0",
		`{"id":"x"}`:  "%7B%22id%22%3A%22x%22%7D",
		"100%":        "100%25",
		"eyJpdiI6==":  "eyJpdiI6%3D%3D",
		"line\nbreak": "line%0Abreak",
	}

	for value, want := range tests {
		if got := cookie.Escape(value); got != want {
			t.Errorf("Escape(%q) = %q, want %q", value, got, want)
		}
		if got := cookie.Unescape(want); got != value {
			t.Errorf("Unescape(%q) = %q, want %q", want, got, value)
		}
	}

	if got := cookie.Unescape("100%"); got != "100%" {
		t.Errorf(`Unescape("100%%") = %q, want it unchanged`, got)
	}
	if got := cookie.Unescape("a+b"); got != "a+b" {
		t.Errorf(`Unescape("a+b") = %q, want the plus kept`, got)
	}
}
