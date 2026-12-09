package auth

import (
	"context"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/internal/scope"
	"go.laravel.com/mail"
	"go.laravel.com/urls"
	"go.laravel.com/validation"
	"go.laravel.com/web"
)

const (
	resetLifetime = time.Hour
	resendWindow  = time.Minute
	invalidReset  = "This password reset token is invalid."
)

// resetEntry is what the cache keeps of a user's reset token: a signature of
// the token and the email, never the token itself.
type resetEntry struct {
	Signature string `json:"signature"`
	Created   int64  `json:"created"`
}

// SendResetLink queues a [ResetPasswordEmail] to the user matching email,
// containing a link to the route named "password.reset" that expires after 60
// minutes:
//
//	err := auth.SendResetLink[models.User](r, form.Email)
//
// The "password.reset" route must accept a {token} parameter, and the generated
// link includes email as a query parameter. Queuing the email lets a worker
// deliver it without blocking the HTTP request.
//
// If no account matches email, SendResetLink does nothing and returns nil so
// responses do not disclose whether an account exists. Repeat requests within
// one minute of the previous link are ignored. After one minute, a new link
// replaces the old one. If queuing fails, the token is removed from the cache
// so the user can retry immediately.
//
// Tokens are stored in the application's cache, so multiple servers sharing a
// cache validate each other's links. To customize the email, use
// [SendResetLinkWith].
func SendResetLink[U Authenticatable, P interface {
	*U
	mail.Recipient
}](r *web.Request, email string) error {
	return SendResetLinkWith(r, email, func(ctx context.Context, user *U, link string) error {
		return mail.To(P(user)).Queue(ctx, ResetPasswordEmail{URL: link})
	})
}

// SendResetLinkWith generates a password reset token and link like
// [SendResetLink], then calls send with the matched user and link instead of
// queuing [ResetPasswordEmail]:
//
//	err := auth.SendResetLinkWith(r, form.Email, func(ctx context.Context, user *models.User, link string) error {
//		return mail.To(user).Send(ctx, mails.ResetPassword{Link: link})
//	})
//
// It skips unknown accounts and enforces the same one-minute resend cooldown
// as [SendResetLink]. If send returns an error, the token is removed from the
// cache.
func SendResetLinkWith[U Authenticatable](r *web.Request, email string, send func(ctx context.Context, user *U, link string) error) error {
	ctx := r.Context()
	a, err := resetAccounts[U](r)
	if err != nil {
		return err
	}
	user, err := a.users.FindForLogin(ctx, email)
	if err != nil || user == nil {
		return err
	}

	key := resetKey(user)
	entry, ok, err := cache.Get[resetEntry](ctx, key)
	if err != nil {
		return err
	}
	if ok && scope.Now(ctx).Sub(time.UnixMilli(entry.Created)) < resendWindow {
		return nil
	}

	token := newToken()
	link, err := urls.Route(r, "password.reset", "token", token, "email", email)
	if err != nil {
		return err
	}
	if err := cache.Put(ctx, key, resetEntry{Signature: a.signer.sign(token + "\n" + email), Created: scope.Now(ctx).UnixMilli()}, resetLifetime); err != nil {
		return err
	}

	if err := send(ctx, user, link); err != nil {
		if forget := cache.Forget(ctx, key); forget != nil {
			r.Report(forget)
		}

		return err
	}

	return nil
}

// ResetPasswordEmail is the default mailable queued by [SendResetLink],
// rendering a reset button for URL and noting how long the link remains valid.
// You can also construct and send it directly inside [SendResetLinkWith].
type ResetPasswordEmail struct {
	// URL is the password reset link shown in the email.
	URL string
}

// Build constructs the password reset [mail.Message] with the subject "Reset
// your password".
func (m ResetPasswordEmail) Build() mail.Message {
	return mail.Message{Subject: "Reset your password", View: "auth::reset-password", Data: linkEmail{URL: m.URL, Minutes: int(resetLifetime.Minutes())}}
}

// ValidateResetToken checks whether email and token match an active password
// reset link and returns the user, or nil if the token is invalid or expired.
// It does not consume the token, so your reset page can warn users about an
// expired link before they fill out the form.
func ValidateResetToken[U Authenticatable](r *web.Request, email, token string) (*U, error) {
	a, err := resetAccounts[U](r)
	if err != nil {
		return nil, err
	}
	user, _, err := a.validReset(r.Context(), email, token)

	return user, err
}

// ResetPassword verifies email and token, hashes and saves password, consumes
// the one-time token, and returns the updated user. Invalid or expired tokens
// return a [*web.InputError] with "This password reset token is invalid." on
// the email field. Resetting a password signs the user out of all devices and
// does not sign them into the current session. Pass the returned user to
// [Login] if you want to sign them in automatically.
func ResetPassword[U Authenticatable](r *web.Request, email, token, password string) (*U, error) {
	ctx := r.Context()
	a, err := resetAccounts[U](r)
	if err != nil {
		return nil, err
	}
	user, entry, err := a.validReset(ctx, email, token)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, invalidResetError()
	}
	hashed, err := a.hasher.Make(password)
	if err != nil {
		return nil, err
	}

	// Of the requests that checked the token, only the one that spends it
	// goes on.
	spent, err := cache.CompareAndSwap(ctx, resetKey(user), entry, resetEntry{}, resendWindow)
	if err != nil {
		return nil, err
	}
	if !spent {
		return nil, invalidResetError()
	}

	if err := a.users.UpdatePassword(ctx, user, hashed); err != nil {
		return nil, err
	}
	fresh, err := a.users.Find(ctx, (*user).AuthIdentifier())
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, invalidResetError()
	}
	if r.HasSession() {
		r.Session().DestroyOtherSessions((*fresh).AuthIdentifier())
	}

	return fresh, nil
}

func (a accounts[U]) validReset(ctx context.Context, email, token string) (*U, resetEntry, error) {
	user, err := a.users.FindForLogin(ctx, email)
	if err != nil || user == nil {
		return nil, resetEntry{}, err
	}
	entry, ok, err := cache.Get[resetEntry](ctx, resetKey(user))
	if err != nil || !ok || entry.Signature == "" {
		return nil, resetEntry{}, err
	}

	if !a.signer.verify(token+"\n"+email, entry.Signature) {
		return nil, resetEntry{}, nil
	}

	return user, entry, nil
}

func resetAccounts[U Authenticatable](r *web.Request) (accounts[U], error) {
	a, err := accountsOf[U](r)
	if err != nil {
		return accounts[U]{}, err
	}
	if _, ok := a.users.(ModelUsers[U]); ok {
		a.users = ModelUsers[U]{Username: "email"}
	}

	return a, nil
}

func resetKey[U Authenticatable](user *U) string {
	return "password_reset:web:" + (*user).AuthIdentifier()
}

func invalidResetError() error {
	return &web.InputError{Fields: validation.Errors{{Field: "email", Messages: []string{invalidReset}}}}
}
