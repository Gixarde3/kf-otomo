package server

import (
	"log/slog"
	"net/http"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// guardPlayer is the in-service half of COM-4 for this service's player routes.
//
// Gateway already verified the token — route authentication is not something a service behind a
// private network may assume happened. 00-common-stack.md §1a is explicit that every service
// re-verifies issuer and audience itself, and the two checks differ in what they protect:
// Gateway's protects the network, this one protects the money, and it is the only one that
// holds if economy is ever called directly by something inside the compose network.
//
// A staff token is refused here for the same reason a player token is refused on an admin
// route, and it is refused by the same mechanism rather than by a role check: admin-auth issues
// a different issuer and audience, so `jwt.WithIssuer`/`WithAudience` reject it before any
// claim is read. There is no staff domain configured in this service at all.
func (s *Server) guardPlayer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.Verifier == nil {
			// A server built without a verifier cannot verify anyone. Answering 500 rather
			// than admitting the request is the whole point of the check: "no verifier
			// configured" must never read as "no authentication required". Only a programming
			// error reaches this, so it is logged as one.
			s.log.LogAttrs(r.Context(), slog.LevelError, "no player token verifier configured; refusing the request",
				slog.String("route", routeLabel(r)),
				slog.String("request_id", api.RequestID(r.Context())),
			)
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		id, reason := s.deps.Verifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

// guardStaff is the admin-auth guard for the staff surface.
//
// It is a separate verifier, not the player one with a role check: the two domains have different
// key sets, different issuers and different audiences, so a player token never reaches the role
// comparison at all — it fails signature or audience first and answers 401. A staff token carrying
// too low a role is 403 `insufficient_role`, which is the same code and the same reason string
// Config and Gateway answer, so an operator sees one vocabulary across the platform.
func (s *Server) guardStaff(min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.deps.StaffVerifier == nil {
			s.log.LogAttrs(r.Context(), slog.LevelError, "no staff token verifier configured; refusing the request",
				slog.String("route", routeLabel(r)),
				slog.String("request_id", api.RequestID(r.Context())),
			)
			api.WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		id, reason := s.deps.StaffVerifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			s.rejected.WithLabelValues(reason).Inc()
			api.WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		if !id.HasRoleAtLeast(min) {
			s.rejected.WithLabelValues("insufficient_role").Inc()
			api.WriteError(w, r, http.StatusForbidden, "insufficient_role",
				"this account's role is below the minimum for this route")
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
	})
}

// guardInternal is the D4 service-key guard for the internal listener.
//
// 401 and 403 are not interchangeable. No key, a malformed key or a key this service does not
// know is 401: the caller may fix it by presenting a different one. A genuine key of a role this
// route does not admit is 403: presenting it again changes nothing.
//
// A player token presented here is 401, not 403: it is not a key at all, and the constant-time
// comparison simply does not match it.
func (s *Server) guardInternal(roles []servicekey.Role, next http.Handler) http.Handler {
	allowed := roles
	if len(allowed) == 0 {
		// No narrowing declared: any internal role may call, which is the shared surface.
		allowed = servicekey.Roles
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, status := s.deps.Keys.Authorize(r.Header.Get("Authorization"), allowed...)
		switch status {
		case 0:
			next.ServeHTTP(w, r)
		case http.StatusForbidden:
			api.WriteError(w, r, http.StatusForbidden, "forbidden", "this key may not call this route")
		default:
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a service key is required")
		}
	})
}
