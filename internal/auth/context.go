package auth

import (
	"context"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
)

type contextKey string

const UserContextKey contextKey = "authenticated_user"

// Returns authenticated user from context or nil
func GetUserFromContext(ctx context.Context) *v1.User {
	user, ok := ctx.Value(UserContextKey).(*v1.User)
	if !ok {
		return nil
	}
	return user
}

// Stores authenticated user in context
func WithUser(ctx context.Context, user *v1.User) context.Context {
	return context.WithValue(ctx, UserContextKey, user)
}

// Reports whether the user is an anonymous session
func IsAnonymous(user *v1.User) bool {
	return user != nil && (user.AuthProvider == v1.AuthProvider_AUTH_PROVIDER_ANONYMOUS || user.Id == "anonymous")
}

// Reports whether the user authenticated via a module token
func IsModule(user *v1.User) bool {
	return user != nil && user.AuthProvider == v1.AuthProvider_AUTH_PROVIDER_MODULE
}
