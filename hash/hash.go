// Package hash hashes and verifies passwords with bcrypt.
//
// Bcrypt is intentionally slow, and you can raise its cost factor as hardware
// gets faster. In most applications, authentication verifies and upgrades
// password hashes for you. Call [Make] directly when you need a hash outside a
// login flow, passing the request context in a handler or the context of a job,
// listener, or command:
//
//	hashed, err := hash.Make(r, form.Password)
//	if err != nil {
//		return web.Fail(err)
//	}
//
//	if hash.Check(form.Password, user.Password) {
//		// The passwords match.
//	}
//
// Attach the [Password] validation rule to password fields so passwords longer
// than [MaxBytes] fail validation on the field instead of returning
// [ErrTooLong] during hashing.
//
// [Make] and [Hasher.Make] produce $2y$ bcrypt hashes. [Check] verifies $2y$,
// $2a$, and $2b$ hashes.
package hash

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"go.laravel.com/internal/scope"
	"go.laravel.com/validation"
)

// MaxBytes is the maximum length of a password that bcrypt hashes, in bytes.
// Bcrypt ignores bytes after the first 72, so [Make] and [Hasher.Make] reject
// longer passwords with [ErrTooLong] rather than hashing only a prefix.
const MaxBytes = 72

const (
	// MinRounds is the lowest bcrypt cost factor accepted by [Hasher].
	MinRounds = bcrypt.MinCost
	// MaxRounds is the highest bcrypt cost factor accepted by [Hasher].
	MaxRounds = bcrypt.MaxCost
)

// ErrTooLong is returned by [Make] and [Hasher.Make] when a password is longer
// than [MaxBytes] bytes. Handlers that fail with ErrTooLong respond with HTTP
// 422 Unprocessable Entity.
var ErrTooLong error = tooLong{}

type tooLong struct{}

func (tooLong) Error() string   { return "The password may not be longer than 72 bytes." }
func (tooLong) StatusCode() int { return http.StatusUnprocessableEntity }

// Password is a validation rule that ensures a password is at most [MaxBytes]
// bytes long. Because rule.Max counts characters and non-ASCII characters take
// multiple bytes, a password that passes rule.Max(72) can still exceed the
// bcrypt limit:
//
//	rule.Field(&f.Password, rule.Required, rule.Min(8), hash.Password, rule.Confirmed)
//
// When validation fails, Password reports "The password field must not be
// greater than 72 bytes." Call [PasswordRule.Message] to customize the message.
var Password = PasswordRule{}

// PasswordRule is the [validation.Rule] for [Password].
type PasswordRule struct {
	message string
}

// Message returns a copy of r that reports text when validation fails.
func (r PasswordRule) Message(text string) PasswordRule {
	r.message = text

	return r
}

// Validate checks that f is at most [MaxBytes] bytes long.
func (r PasswordRule) Validate(_ context.Context, f validation.Field) error {
	if len(f.String()) <= MaxBytes {
		return nil
	}

	return &validation.Failure{
		Rule:    "max_bytes",
		Message: cmp.Or(r.message, "The :attribute field must not be greater than :max bytes."),
		Replace: map[string]string{"max": strconv.Itoa(MaxBytes)},
	}
}

// Make returns the bcrypt hash of password using the BCRYPT_ROUNDS cost factor
// configured on the application in ctx. It returns [ErrTooLong] if password is
// longer than [MaxBytes] bytes, and panics if ctx does not carry an
// application scope.
func Make(ctx context.Context, password string) (string, error) {
	return hasher(ctx, "hash.Make").Make(password)
}

// NeedsRehash reports whether hashed uses a different bcrypt cost factor than
// the application in ctx, or is not a $2y$ hash. Call it right after [Check]
// succeeds while you still have the plain-text password. It panics if ctx does
// not carry an application scope.
func NeedsRehash(ctx context.Context, hashed string) bool {
	return hasher(ctx, "hash.NeedsRehash").NeedsRehash(hashed)
}

// From returns the [Hasher] configured for the application in ctx, using its
// BCRYPT_ROUNDS setting. It panics if ctx does not carry an application scope.
func From(ctx context.Context) Hasher {
	return hasher(ctx, "hash.From")
}

func hasher(ctx context.Context, function string) Hasher {
	return scope.Get[interface{ Hasher() Hasher }](ctx, function).Hasher()
}

// Hasher hashes and verifies passwords with bcrypt. The zero value uses the
// default cost factor of 12 rounds.
type Hasher struct {
	// Rounds is the bcrypt cost factor, typically configured through
	// BCRYPT_ROUNDS. Each increment doubles the hashing time. Zero uses the
	// default of 12 rounds.
	Rounds int
}

func (h Hasher) rounds() int {
	return cmp.Or(h.Rounds, 12)
}

// Make returns the bcrypt hash of password in $2y$ format. It returns
// [ErrTooLong] if password is longer than [MaxBytes] bytes, or an error if
// [Hasher.Rounds] is outside [MinRounds] and [MaxRounds].
func (h Hasher) Make(password string) (string, error) {
	if len(password) > MaxBytes {
		return "", ErrTooLong
	}

	// Go's bcrypt hashes with its default cost rather than rejecting one
	// that is too low.
	rounds := h.rounds()
	if rounds < MinRounds {
		return "", fmt.Errorf("hash: %w", bcrypt.InvalidCostError(rounds))
	}
	hashed, err := bcrypt.GenerateFromPassword([]byte(password), rounds)
	if err != nil {
		return "", fmt.Errorf("hash: %w", err)
	}

	// Go's bcrypt writes $2a$. A $2y$ hash is the same, and other
	// bcrypt libraries write and expect $2y$.
	return "$2y$" + strings.TrimPrefix(string(hashed), "$2a$"), nil
}

// NeedsRehash reports whether hashed was created with a different cost factor
// than h uses, or is not a $2y$ hash. Rehash the password right after [Check]
// succeeds while you still have the plain-text password.
func (h Hasher) NeedsRehash(hashed string) bool {
	if !strings.HasPrefix(hashed, "$2y$") {
		return true
	}
	cost, err := bcrypt.Cost([]byte(hashed))

	return err != nil || cost != h.rounds()
}

// Check reports whether password matches the bcrypt hash in hashed. It returns
// false if the password does not match or if hashed is malformed.
func Check(password, hashed string) bool {
	return isBcrypt(hashed) && bcrypt.CompareHashAndPassword([]byte("$2a$"+hashed[4:]), []byte(password)) == nil
}

// CheckLogin verifies password against hashed for a login attempt, where hashed
// is empty when no account matches the submitted identifier. When hashed is not
// a valid bcrypt hash, CheckLogin performs dummy work matching the cost of a
// real check before returning false, so response timing does not reveal whether
// an account exists.
func (h Hasher) CheckLogin(password, hashed string) bool {
	if !isBcrypt(hashed) {
		_, _ = bcrypt.GenerateFromPassword([]byte(password[:min(len(password), MaxBytes)]), h.rounds())

		return false
	}

	return Check(password, hashed)
}

func isBcrypt(hashed string) bool {
	return strings.HasPrefix(hashed, "$2y$") || strings.HasPrefix(hashed, "$2b$") || strings.HasPrefix(hashed, "$2a$")
}
