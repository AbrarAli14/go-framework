package middleware

import (
	"slices"
	"strings"

	"go.laravel.com/web"
)

// TrimStrings trims leading and trailing whitespace from every string value in
// the request input. Password fields (password, password_confirmation, and
// current_password) at any nesting depth are never trimmed.
type TrimStrings struct {
	// Except lists additional field dot paths to leave untrimmed, such as
	// "profile.bio".
	Except []string
}

// Handle registers the string-trimming input transform on r and calls next.
func (m TrimStrings) Handle(r *web.Request, next web.Next) *web.Response {
	r.Transform(except(m.Except, trim))

	return next(r)
}

// ConvertEmptyStrings converts empty string values in the request input to
// nil so blank form fields are treated as missing rather than "".
type ConvertEmptyStrings struct {
	// Except lists field dot paths to preserve as empty strings, such as
	// "profile.bio".
	Except []string
}

// Handle registers the empty-string input transform on r and calls next.
func (m ConvertEmptyStrings) Handle(r *web.Request, next web.Next) *web.Response {
	r.Transform(except(m.Except, emptyToNil))

	return next(r)
}

func trim(key string, value any) any {
	text, ok := value.(string)
	if !ok || isPasswordField(key) {
		return value
	}
	if trimmed := strings.TrimSpace(text); trimmed != text {
		return trimmed
	}

	return value
}

func emptyToNil(_ string, value any) any {
	if value == "" {
		return nil
	}

	return value
}

// except returns transform, leaving the fields in keys unchanged. Without
// keys, it is transform itself, so the request needs no closure.
func except(keys []string, transform func(key string, value any) any) func(key string, value any) any {
	if len(keys) == 0 {
		return transform
	}

	return func(key string, value any) any {
		if slices.Contains(keys, key) {
			return value
		}

		return transform(key, value)
	}
}

func isPasswordField(key string) bool {
	leaf := key
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		leaf = key[i+1:]
	}

	return leaf == "password" || leaf == "password_confirmation" || leaf == "current_password"
}
