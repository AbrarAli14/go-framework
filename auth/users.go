package auth

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"reflect"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
	"go.laravel.com/model"
)

// Users loads and updates accounts for authentication. By default, [ModelUsers]
// queries the table for model type U. Implement Users and register it in
// laravel.Options.Users to customize which accounts can sign in, such as
// excluding suspended users.
//
// Find, FindForLogin, and FindByEmail must return nil, nil when no user
// matches. Every method receives the request context so queries run against the
// application's database.
type Users[U Authenticatable] interface {
	// Find returns the user with the given string ID, or nil, nil if none
	// matches. [Session] calls Find on every request using the ID stored in
	// the session or remember cookie, so omitting a user signs them out.
	Find(ctx context.Context, id string) (*U, error)
	// FindForLogin returns the user matching the login identifier (such as an
	// email address or username), or nil, nil if none matches. Omitting a user
	// prevents them from signing in.
	FindForLogin(ctx context.Context, login string) (*U, error)
	// FindByEmail returns the user with the given email address for password
	// resets, or nil, nil if none matches.
	FindByEmail(ctx context.Context, email string) (*U, error)
	// UpdatePassword persists the bcrypt hash for user and updates the field
	// on user.
	UpdatePassword(ctx context.Context, user *U, hash string) error
	// UpdateRememberToken persists the remember token for user in storage.
	UpdateRememberToken(ctx context.Context, user *U, token string) error
}

// EmailVerifier is an optional interface implemented by [Users] providers
// (including [ModelUsers]) that persist email verification timestamps for
// [VerifyEmail].
type EmailVerifier[U any] interface {
	// MarkEmailAsVerified marks user's email address as verified in storage.
	MarkEmailAsVerified(ctx context.Context, user *U) error
}

// ModelUsers implements [Users] and [EmailVerifier] using the model package to
// query U's database table. Users sign in by their email column, or by the
// column configured in [ModelUsers.Username].
//
// Embed ModelUsers in your own type and override Find, FindForLogin, and
// FindByEmail to filter which accounts may sign in or reset their password:
//
//	type Users struct {
//		auth.ModelUsers[models.User]
//	}
//
//	func (Users) Find(ctx context.Context, id string) (*models.User, error) {
//		user, err := model.Query[models.User]().WhereNull("suspended_at").Find(ctx, id)
//		return auth.Found(&user, err)
//	}
type ModelUsers[U Authenticatable] struct {
	// Username is the column queried by [ModelUsers.FindForLogin]. An empty
	// string defaults to "email".
	Username string
}

// Find loads the user with primary key id from U's table, returning nil, nil
// when no row exists.
func (m ModelUsers[U]) Find(ctx context.Context, id string) (*U, error) {
	user, err := model.Find[U](ctx, id)

	return Found(&user, err)
}

// FindForLogin loads the first user matching login on [ModelUsers.Username]
// ("email" by default), returning nil, nil when no row exists.
func (m ModelUsers[U]) FindForLogin(ctx context.Context, login string) (*U, error) {
	user, err := model.Query[U]().Where(cmp.Or(m.Username, "email"), "=", login).First(ctx)

	return Found(&user, err)
}

// FindByEmail loads the first user matching email on the email column,
// returning nil, nil when no row exists.
func (m ModelUsers[U]) FindByEmail(ctx context.Context, email string) (*U, error) {
	user, err := model.Query[U]().Where("email", "=", email).First(ctx)

	return Found(&user, err)
}

// UpdatePassword updates the password column for user in U's table.
func (m ModelUsers[U]) UpdatePassword(ctx context.Context, user *U, hash string) error {
	return model.Update(ctx, user, db.Values{"password": hash})
}

// UpdateRememberToken updates the remember_token column for user without
// modifying updated_at, so signing in and out does not count as an account
// edit.
func (m ModelUsers[U]) UpdateRememberToken(ctx context.Context, user *U, token string) error {
	values := db.Values{"remember_token": token}
	if _, ok := reflect.TypeFor[U]().FieldByName("UpdatedAt"); ok {
		values["updated_at"] = db.Raw("updated_at")
	}
	if _, err := model.Query[U]().Where("id", "=", (*user).AuthIdentifier()).Update(ctx, values); err != nil {
		return err
	}

	return nil
}

// MarkEmailAsVerified sets the email_verified_at column for user to the
// current application time.
func (m ModelUsers[U]) MarkEmailAsVerified(ctx context.Context, user *U) error {
	return model.Update(ctx, user, db.Values{"email_verified_at": scope.Now(ctx)})
}

// Found adapts a model query result to the [Users] contract, returning nil, nil
// when err matches [sql.ErrNoRows], nil, err for any other error, or user, nil
// on success.
func Found[U any](user *U, err error) (*U, error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}

	return user, nil
}

// Authenticatable is a user type that authentication can log in. Implement
// it on your user model with value receivers, so the model's own type
// satisfies it:
//
//	func (u User) AuthIdentifier() string { return strconv.FormatInt(u.ID, 10) }
//	func (u User) AuthPassword() string   { return u.Password }
//
//	func (u User) AuthRememberToken() string {
//		if u.RememberToken == nil {
//			return ""
//		}
//		return *u.RememberToken
//	}
type Authenticatable interface {
	// AuthIdentifier returns the user's ID as text, as a route parameter
	// holds it. [Users.Find] receives it back, and [ModelUsers] matches it
	// against the id column, so return the primary key unless your own
	// [Users] finds users by another value.
	AuthIdentifier() string
	// AuthPassword returns the user's password hash. Authentication checks
	// logins against it, and signs it into the session and the remember
	// cookie, so they stop working once the password changes.
	AuthPassword() string
	// AuthRememberToken returns the user's remember token, or "" if they
	// have none.
	AuthRememberToken() string
}

// MustVerifyEmail is an [Authenticatable] user type whose email address can be
// verified, for [VerificationLink], [VerifyEmail], and [RequireVerifiedEmail]:
//
//	func (u User) HasVerifiedEmail() bool       { return u.EmailVerifiedAt != nil }
//	func (u User) EmailForVerification() string { return u.Email }
type MustVerifyEmail interface {
	Authenticatable
	// HasVerifiedEmail reports whether the user verified their email
	// address.
	HasVerifiedEmail() bool
	// EmailForVerification returns the email address to verify. Changing it
	// invalidates verification links sent to the old address.
	EmailForVerification() string
}
