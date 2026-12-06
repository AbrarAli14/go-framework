package auth

import (
	"cmp"
	"context"
	"errors"
	"net/http"
)

// Ability is an authorization function that decides whether an authenticated
// user may perform an action, such as updating a post. Return nil to allow the
// action, a [*Denial] from [Allow] or [Deny] to deny it, or any other error
// (such as a database failure) to fail the request. Guests are denied
// automatically without calling the function.
//
// Express policies as constructor functions that capture the records needed
// for the check:
//
//	func UpdatePost(post *models.Post) auth.Ability[models.User] {
//		return func(_ context.Context, user *models.User) error {
//			if user.ID != post.UserID {
//				return auth.Deny("You do not own this post.")
//			}
//
//			return nil
//		}
//	}
type Ability[U any] func(ctx context.Context, user *U) error

// Allowed reports whether the authenticated user in ctx satisfies a, as [Can]
// does. Template helpers such as can and cannot call Allowed.
func (a Ability[U]) Allowed(ctx context.Context) (bool, error) {
	return Can(ctx, a)
}

// GuestAbility is an [Ability] that also runs for guests, receiving a nil user
// pointer:
//
//	func ViewPost(post *models.Post) auth.GuestAbility[models.User] {
//		return func(_ context.Context, user *models.User) error {
//			return auth.Allow(post.Published || user != nil && user.ID == post.UserID)
//		}
//	}
type GuestAbility[U any] func(ctx context.Context, user *U) error

// Allowed reports whether the authenticated user or guest in ctx satisfies a,
// as [Can] does. Template helpers such as can and cannot call Allowed.
func (a GuestAbility[U]) Allowed(ctx context.Context) (bool, error) {
	return Can(ctx, a)
}

// Denial is the error returned by an [Ability] or [GuestAbility] when an
// action is not permitted. Handlers that fail with a Denial respond with
// [Denial.Status], which is HTTP 403 Forbidden unless [DenyAsNotFound] or
// [DenyWithStatus] chose another code.
type Denial struct {
	// Status is the HTTP status code sent in the error response.
	Status int
	// Message is shown to the caller. An empty message falls back to the
	// standard HTTP status text for Status.
	Message string
}

// Error returns [Denial.Message], or the standard HTTP status text for
// [Denial.Status] when Message is empty.
func (d *Denial) Error() string {
	return cmp.Or(d.Message, http.StatusText(d.Status))
}

// StatusCode returns [Denial.Status].
func (d *Denial) StatusCode() int {
	return d.Status
}

const unauthorized = "This action is unauthorized."

// Allow returns nil when allowed is true, or a 403 [*Denial] with the message
// "This action is unauthorized." when allowed is false.
func Allow(allowed bool) error {
	if allowed {
		return nil
	}

	return Deny(unauthorized)
}

// Deny returns a 403 [*Denial] with a custom message explaining why the action
// was denied.
func Deny(message string) error {
	return &Denial{Status: http.StatusForbidden, Message: message}
}

// DenyAsNotFound returns a 404 [*Denial] so unauthorized users cannot tell
// whether a protected record exists.
func DenyAsNotFound() error {
	return DenyWithStatus(http.StatusNotFound)
}

// DenyWithStatus returns a [*Denial] with the given HTTP status code and its
// standard status text.
func DenyWithStatus(status int) error {
	return &Denial{Status: status}
}

// Can reports whether the authenticated user in ctx satisfies ability:
//
//	canDelete, err := auth.Can(r, policies.DeletePost(&post))
//
// Guests are denied unless ability is a [GuestAbility]. Can returns a non-nil
// error only when ability itself returns a non-denial failure, such as a
// database error. Like [User], Can reads from ctx and panics if ctx has no
// authentication guard for type U.
func Can[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, ability A) (bool, error) {
	return allowed(Authorize(ctx, ability))
}

// Authorize checks ability for the authenticated user in ctx and returns nil
// if allowed, a [*Denial] if denied, or any error returned by ability:
//
//	if err := auth.Authorize(r, policies.UpdatePost(&post)); err != nil {
//		return web.Fail(err)
//	}
//
// Like [User], Authorize reads from ctx and panics if ctx has no
// authentication guard for type U.
func Authorize[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, ability A) error {
	return AuthorizeFor(ctx, User[U](ctx), ability)
}

// Allows reports whether user satisfies ability without reading a user from
// context. Use it to check permissions for another user or for a non-user
// subject such as a team. A nil user represents a guest.
func Allows[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, user *U, ability A) (bool, error) {
	return allowed(AuthorizeFor(ctx, user, ability))
}

// AuthorizeFor checks ability for user without reading a user from context,
// returning nil if allowed or the denial or error otherwise. Use it for a user
// other than the current request's user, or for another subject type such as a
// team. A nil user represents a guest.
func AuthorizeFor[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, user *U, ability A) error {
	if _, guests := any(ability).(GuestAbility[U]); user == nil && !guests {
		return Allow(false)
	}

	return ability(ctx, user)
}

func allowed(err error) (bool, error) {
	var denial *Denial
	if errors.As(err, &denial) {
		return false, nil
	}

	return err == nil, err
}
