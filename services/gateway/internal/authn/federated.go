package authn

import (
	"net/http"

	"gateway/gateway/internal/apierr"
	"gateway/gateway/internal/obslog"
	"gateway/gateway/internal/router"
)

// RefuseFederated wraps a Middleware so that a token carrying the fed claim is refused after it
// has been verified (design/48-console-federation-and-multi-host.md §6).
//
// Such a token is minted by this stack's admin-auth for one request that another jurisdiction's
// console relayed in, and is meant for nothing but gateway_dev's federation listener. The player
// gateway's staff routes never take one.
func RefuseFederated(inner Middleware) Middleware {
	return func(route router.Route, next http.Handler) http.Handler {
		gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c := ClaimsFrom(r.Context()); c != nil && c.Fed != "" {
				obslog.TokenRejected.WithLabelValues("federated_token", route.Group.String()).Inc()
				obslog.SetReason(r.Context(), "federated_token")
				apierr.WriteError(w, r, http.StatusUnauthorized, "federated_token",
					"a token minted for another jurisdiction's console is valid on the federation listener only")
				return
			}
			next.ServeHTTP(w, r)
		})
		return inner(route, gated)
	}
}
