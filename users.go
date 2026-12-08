package laravel

import (
	"fmt"
	"reflect"

	"go.laravel.com/auth"
)

// UserProvider pairs a user model type with its [auth.Users] implementation
// for [Options.Users]. Construct one with [Users].
type UserProvider struct {
	user  reflect.Type
	users any
}

// Users creates a [UserProvider] that registers users for user type U in
// [Options.Users]:
//
//	laravel.Users[models.User](models.Users{})
func Users[U auth.Authenticatable](users auth.Users[U]) UserProvider {
	return UserProvider{user: reflect.TypeFor[U](), users: users}
}

// usersByType indexes each provider's users by its user type. Two providers
// for the same user type return an error.
func usersByType(providers []UserProvider) (map[reflect.Type]any, error) {
	byType := make(map[reflect.Type]any, len(providers))
	for _, provider := range providers {
		if other, ok := byType[provider.user]; ok {
			return nil, fmt.Errorf("laravel: Options.Users has two for %s, %T and %T: keep one", provider.user, other, provider.users)
		}
		byType[provider.user] = provider.users
	}

	return byType, nil
}
