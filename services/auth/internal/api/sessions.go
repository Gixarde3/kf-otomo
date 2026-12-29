// GET /auth/sessions, DELETE /auth/sessions/{family_id} and DELETE /auth/sessions: a
// player's own sessions, and ending one or all of them (01-auth §6, R20 to R22).
//
// A session is one refresh family, that is one login. There is no device list: two
// installs sharing one device_id are indistinguishable here, so a "device" would be a
// guess. Revocation ends the refresh side at once; an access token already issued lives
// out its 15 minutes, which is the documented cost of stateless verification.

package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// SessionStore is the subset of *store.DB the session routes need.
type SessionStore interface {
	ListSessions(ctx context.Context, accountID string, now time.Time) ([]store.Session, error)
	RevokeSession(ctx context.Context, accountID, familyID string) error
	RevokeAllSessions(ctx context.Context, accountID string) error
}

// BearerVerifier checks a player access token. *token.Verifier satisfies it.
type BearerVerifier interface {
	Verify(signed string) (*token.Claims, string)
}

// SessionsDeps is everything the session routes need.
type SessionsDeps struct {
	Sessions SessionStore
	Verifier BearerVerifier
	Logger   *slog.Logger
}

// sessionView is one entry of GET /auth/sessions: no token, hash, address, User-Agent,
// device_id or binding count.
type sessionView struct {
	FamilyID   string `json:"family_id"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at"`
	ExpiresAt  string `json:"expires_at"`
	Current    bool   `json:"current"`
}

type sessionsResponse struct {
	SchemaVersion int           `json:"schema_version"`
	Sessions      []sessionView `json:"sessions"`
}

// ListSessions returns the GET /auth/sessions handler: the caller's live families,
// newest first, with current set on the one whose family is the token's sid.
func ListSessions(deps SessionsDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		list, err := deps.Sessions.ListSessions(r.Context(), claims.Subject, time.Now())
		if err != nil {
			internalError(w, r, log, "list sessions", err)
			return
		}
		out := sessionsResponse{SchemaVersion: schemaVersion, Sessions: make([]sessionView, 0, len(list))}
		for _, s := range list {
			out.Sessions = append(out.Sessions, sessionView{
				FamilyID:   s.FamilyID,
				CreatedAt:  rfc3339(s.CreatedAt),
				LastUsedAt: rfc3339(s.LastUsedAt),
				ExpiresAt:  rfc3339(s.ExpiresAt),
				Current:    claims.Sid != "" && s.FamilyID == claims.Sid,
			})
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	}
}

// RevokeSession returns the DELETE /auth/sessions/{family_id} handler. The revoke is
// scoped to the token's own account, so a family of another account is untouched, and
// the answer is 204 either way (R21). An id that is not a UUID is the wrong shape (G4).
func RevokeSession(deps SessionsDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		family, err := uuid.Parse(r.PathValue("family_id"))
		if err != nil {
			writeValidationFailed(w, r, "family_id must be a UUID")
			return
		}
		if err := deps.Sessions.RevokeSession(r.Context(), claims.Subject, family.String()); err != nil {
			internalError(w, r, log, "revoke session", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// RevokeAllSessions returns the DELETE /auth/sessions handler: every live family of the
// caller, its own included (R22).
func RevokeAllSessions(deps SessionsDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		if err := deps.Sessions.RevokeAllSessions(r.Context(), claims.Subject); err != nil {
			internalError(w, r, log, "revoke all sessions", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// requirePlayer verifies the request's bearer token and returns its claims, or writes
// the 401 and returns false. The codes and messages are the gateway's, so a client sees
// one vocabulary whichever service refused it (§5.7).
func requirePlayer(w http.ResponseWriter, r *http.Request, v BearerVerifier) (*token.Claims, bool) {
	signed := bearerToken(r)
	if signed == "" {
		WriteError(w, r, http.StatusUnauthorized, token.ReasonMissingToken, bearerMessage(token.ReasonMissingToken))
		return nil, false
	}
	claims, reason := v.Verify(signed)
	if reason != "" {
		WriteError(w, r, http.StatusUnauthorized, reason, bearerMessage(reason))
		return nil, false
	}
	return claims, true
}

// bearerToken returns the token from the Authorization header, or "" when the header is
// absent or not a bearer credential.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// bearerMessage is the gateway's message for each reason: vague about which key or
// claim disagreed, because the code already says what a client needs.
func bearerMessage(reason string) string {
	switch reason {
	case token.ReasonMissingToken:
		return "an access token is required"
	case token.ReasonExpired:
		return "the access token has expired"
	case token.ReasonAudienceMismatch, token.ReasonIssuerMismatch:
		return "the access token was not issued for this service"
	default:
		return "the access token is not valid"
	}
}

// rfc3339 formats t in UTC to the second, the form every timestamp on the wire takes.
func rfc3339(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func loggerOr(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.Default()
	}
	return log
}
