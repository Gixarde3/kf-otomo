// The wildcard routes of the generic OAuth 2.0 / OIDC providers: POST /auth/oauth/{provider}
// and POST /auth/identities/oauth/{provider}. One table row covers every configured
// provider, so adding Discord is configuration and never a route.

package api

import "net/http"

// ByProvider dispatches to the handler of the provider named in the {provider} path
// segment. A name no handler is registered for is 404, in the error shape: the path
// segment picks among handlers built at startup and never a URL or a host to call.
func ByProvider(handlers map[string]http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, ok := handlers[r.PathValue("provider")]
		if !ok {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such sign-in provider")
			return
		}
		h.ServeHTTP(w, r)
	})
}
