package middleware

import (
	"strings"

	"go.laravel.com/str"
	"go.laravel.com/web"
)

// TrimStrings trims leading and trailing whitespace from every string value in
// the request input. Password fields (password, password_confirmation, and
// current_password) at any nesting depth are never trimmed.
type TrimStrings struct {
	// Except lists additional field dot paths to leave untrimmed, such as
	// "profile.bio". A * matches any characters, so "*.sku" names the sku of
	// every item in a JSON list body.
	Except []string
}

// Handle registers the string-trimming input transform on r and calls next.
func (m TrimStrings) Handle(r *web.Request, next web.Next) *web.Response {
	if len(m.Except) == 0 {
		r.Transform(trim)
	} else {
		except := m.Except
		r.Transform(func(key string, value any) any {
			text, ok := value.(string)
			if !ok {
				return value
			}
			trimmed := strings.TrimSpace(text)
			if trimmed == text || isPasswordField(key) || matchesAny(key, except) {
				return value
			}

			return trimmed
		})
	}

	return next(r)
}

// ConvertEmptyStrings converts empty string values in the request input to
// nil so blank form fields are treated as missing rather than "".
type ConvertEmptyStrings struct {
	// Except lists field dot paths to preserve as empty strings, such as
	// "profile.bio". A * matches any characters, so "*.note" names the note of
	// every item in a JSON list body.
	Except []string
}

// Handle registers the empty-string input transform on r and calls next.
func (m ConvertEmptyStrings) Handle(r *web.Request, next web.Next) *web.Response {
	if len(m.Except) == 0 {
		r.Transform(emptyToNil)
	} else {
		except := m.Except
		r.Transform(func(key string, value any) any {
			if value != "" || matchesAny(key, except) {
				return value
			}

			return nil
		})
	}

	return next(r)
}

func trim(key string, value any) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == text || isPasswordField(key) {
		return value
	}

	return trimmed
}

func emptyToNil(_ string, value any) any {
	if value == "" {
		return nil
	}

	return value
}

func matchesAny(key string, patterns []string) bool {
	for _, pattern := range patterns {
		if str.Resembles(key, pattern) {
			return true
		}
	}

	return false
}

func isPasswordField(key string) bool {
	leaf := key
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		leaf = key[i+1:]
	}

	return leaf == "password" || leaf == "password_confirmation" || leaf == "current_password"
}
