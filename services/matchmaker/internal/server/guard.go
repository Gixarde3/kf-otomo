package server

import (
	"net/http"

	"github.com/otomo-live/otomo/services/matchmaker/internal/api"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// guardInternal is the D4 service-key guard for one internal route.
//
// 401 and 403 are not interchangeable. No key, a malformed key or a key this service does not
// know is 401: the caller may fix it by presenting a different one. A genuine key of a role this
// route does not admit is 403: presenting it again changes nothing. That distinction is what
// makes "the Allocator may register a match and may not end one, and a game server the reverse" a
// property of the wire rather than a hope about the callers.
//
// A route that names no roles admits every role in servicekey.Roles, because that is what "no
// narrowing declared" has to mean for a shared surface. api.Routes() names its roles on every
// route, and a test fails if one does not, so this branch is a statement about the guard rather
// than something a route can rely on.
//
// A player token presented here is 401, not 403: it is not a key at all, and the constant-time
// comparison simply does not match it. This service has no player identity domain yet — there is
// no player route and no JWKS — so a token has nowhere to be accepted.
func (s *Server) guardInternal(roles []servicekey.Role, next http.Handler) http.Handler {
	allowed := roles
	if len(allowed) == 0 {
		allowed = servicekey.Roles
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role, status := s.deps.Keys.Authorize(r.Header.Get("Authorization"), allowed...)
		switch status {
		case 0:
			next.ServeHTTP(w, r.WithContext(api.WithCaller(r.Context(), role)))
		case http.StatusForbidden:
			api.WriteError(w, r, http.StatusForbidden, "forbidden", "this key may not call this route")
		default:
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a service key is required")
		}
	})
}
