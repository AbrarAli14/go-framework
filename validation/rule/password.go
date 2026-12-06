package rule

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.laravel.com/internal/scope"
	"go.laravel.com/validation"
)

// Password validates a password against the application's default password
// requirements configured in laravel.Options.Password (at least 8 characters
// when unconfigured):
//
//	rule.Field(&f.Password, rule.Required, rule.Password, hash.Password, rule.Confirmed)
//
// Chain [PasswordRule.Min], [PasswordRule.Max], [PasswordRule.Letters],
// [PasswordRule.MixedCase], [PasswordRule.Numbers], or [PasswordRule.Symbols]
// to set requirements for a specific field or to build the application's
// default policy:
//
//	rule.Field(&f.Password, rule.Required, rule.Password.Min(12).Symbols(), hash.Password, rule.Confirmed)
var Password = PasswordRule{defaults: true}

// PasswordRule is the [validation.Rule] for [Password]. A password that misses
// several requirements reports a message for each one unless
// [PasswordRule.Message] replaces them with a single message.
type PasswordRule struct {
	defaults  bool
	min       int
	max       int
	letters   bool
	mixedCase bool
	numbers   bool
	symbols   bool
	message   string
}

type passwordDefaults interface {
	PasswordRule() PasswordRule
}

// Min returns a copy of p requiring at least n characters (and at least 1).
// Calling Min overrides the application's default password requirements for
// this rule.
func (p PasswordRule) Min(n int) PasswordRule {
	p.defaults = false
	p.min = max(1, n)

	return p
}

// Max returns a copy of p allowing at most n characters when n is positive.
// Calling Max overrides the application's default password requirements for
// this rule.
func (p PasswordRule) Max(n int) PasswordRule {
	p.defaults = false
	p.max = max(0, n)

	return p
}

// Letters returns a copy of p requiring at least one letter. Calling Letters
// overrides the application's default password requirements for this rule.
func (p PasswordRule) Letters() PasswordRule {
	p.defaults = false
	p.letters = true

	return p
}

// MixedCase returns a copy of p requiring at least one uppercase and one
// lowercase letter. Calling MixedCase overrides the application's default
// password requirements for this rule.
func (p PasswordRule) MixedCase() PasswordRule {
	p.defaults = false
	p.mixedCase = true

	return p
}

// Numbers returns a copy of p requiring at least one number. Calling Numbers
// overrides the application's default password requirements for this rule.
func (p PasswordRule) Numbers() PasswordRule {
	p.defaults = false
	p.numbers = true

	return p
}

// Symbols returns a copy of p requiring at least one symbol, punctuation
// character, or space. Calling Symbols overrides the application's default
// password requirements for this rule.
func (p PasswordRule) Symbols() PasswordRule {
	p.defaults = false
	p.symbols = true

	return p
}

// Message returns a copy of p that reports text when any password requirement
// fails.
func (p PasswordRule) Message(text string) PasswordRule {
	p.message = text

	return p
}

// Validate checks f against p's requirements, resolving the application's
// default password rule from ctx when p is [Password].
func (p PasswordRule) Validate(ctx context.Context, f validation.Field) error {
	effective := p.resolve(ctx)
	text, ok := f.Value.(string)
	if !ok {
		return &validation.Failure{Rule: "string", Message: effective.message}
	}

	minLen := effective.min
	if minLen <= 0 {
		minLen = 8
	}

	length := utf8.RuneCountInString(text)
	var failures []error
	if length < minLen {
		failures = append(failures, &validation.Failure{
			Rule:    "min.string",
			Replace: map[string]string{"min": strconv.Itoa(minLen)},
		})
	}
	if effective.max > 0 && length > effective.max {
		failures = append(failures, &validation.Failure{
			Rule:    "max.string",
			Replace: map[string]string{"max": strconv.Itoa(effective.max)},
		})
	}
	if effective.mixedCase && !hasMixedCase(text) {
		failures = append(failures, &validation.Failure{Rule: "password.mixed"})
	}
	if effective.letters && !hasLetter(text) {
		failures = append(failures, &validation.Failure{Rule: "password.letters"})
	}
	if effective.symbols && !hasSymbol(text) {
		failures = append(failures, &validation.Failure{Rule: "password.symbols"})
	}
	if effective.numbers && !hasNumber(text) {
		failures = append(failures, &validation.Failure{Rule: "password.numbers"})
	}

	if len(failures) == 0 {
		return nil
	}
	if effective.message != "" {
		return &validation.Failure{Rule: "password", Message: effective.message}
	}

	return errors.Join(failures...)
}

func (p PasswordRule) resolve(ctx context.Context) PasswordRule {
	if !p.defaults {
		return p
	}
	if app, ok := scope.Find[passwordDefaults](ctx); ok {
		configured := app.PasswordRule()
		if p.message != "" {
			configured.message = p.message
		}

		return configured
	}

	return PasswordRule{min: 8, message: p.message}
}

func hasLetter(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.L, r) })
}

func hasMixedCase(s string) bool {
	var lower, upper bool
	for _, r := range s {
		if r == '\n' {
			lower, upper = false, false
			continue
		}
		if unicode.Is(unicode.Ll, r) {
			lower = true
		} else if unicode.Is(unicode.Lu, r) {
			upper = true
		}
		if lower && upper {
			return true
		}
	}

	return false
}

func hasNumber(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.N, r) })
}

func hasSymbol(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.Is(unicode.Z, r) || unicode.Is(unicode.S, r) || unicode.Is(unicode.P, r)
	})
}
