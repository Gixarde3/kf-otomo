package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// RequireKey guards the whole internal listener: a request without a key this service knows is
// 401 before any route is matched, so an unknown path tells an unauthenticated caller nothing.
// It admits every role the service holds and is not the whole of the authorisation decision —
// the route's own guard (internal/server/guard.go) narrows a known key to the roles that route
// names, which is what answers 403 to the right key on the wrong route.
func RequireKey(keys *servicekey.Keys, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, status := keys.Authorize(r.Header.Get("Authorization"), servicekey.Roles...)
		switch status {
		case 0:
			next.ServeHTTP(w, r)
		case http.StatusForbidden:
			WriteError(w, r, status, "forbidden", "this key may not call the matchmaker")
		default:
			WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a service key is required")
		}
	})
}
