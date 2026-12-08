// Package testviews holds the views that the framework's tests render.
package testviews

import (
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"

	"go.laravel.com/auth"
)

//go:embed files
var files embed.FS

// Files are the views, as an application's resources/views.
var Files, _ = fs.Sub(files, "files")

// Funcs are the tests' own view functions.
func Funcs(ctx context.Context) template.FuncMap {
	return template.FuncMap{
		"sharedUser": func() string {
			name, _ := ctx.Value(UserKey{}).(string)
			return name
		},
		"editPost": EditPost,
	}
}

// EditPost lets only the post's author edit it.
func EditPost(authorID int64) auth.Ability[Member] {
	return func(_ context.Context, member *Member) error {
		return auth.Allow(member.ID == authorID)
	}
}

// Member is the user type that Greeting's route logs in.
type Member struct {
	ID            int64
	Name          string
	Password      string
	RememberToken string
}

func (m Member) AuthIdentifier() string { return fmt.Sprint(m.ID) }

func (m Member) AuthPassword() string { return m.Password }

func (m Member) AuthRememberToken() string { return m.RememberToken }

// UserKey is the context key under which a middleware shares the user.
type UserKey struct{}

// Book is what books/form fills its fields from.
type Book struct {
	Pages     int
	Notes     *string
	Rating    int
	Published bool
	Tags      []string
}

// Order is what mails/order-shipped shows.
type Order struct {
	ID  int
	ETA string
}
