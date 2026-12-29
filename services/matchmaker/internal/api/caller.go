package api

import (
	"context"

	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// callerKey is the context key for the role whose key the route guard admitted.
type callerKey struct{}

// WithCaller returns ctx carrying role as the caller of this request. The route guard
// (internal/server/guard.go) sets it once the key has been checked against the route's roles, so
// a handler that serves two callers on one path can tell them apart without reading the key.
func WithCaller(ctx context.Context, role servicekey.Role) context.Context {
	return context.WithValue(ctx, callerKey{}, role)
}

// Caller returns the role the guard admitted for this request, or "" when no guard ran.
func Caller(ctx context.Context) servicekey.Role {
	role, _ := ctx.Value(callerKey{}).(servicekey.Role)
	return role
}
