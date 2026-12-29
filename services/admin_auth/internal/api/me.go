// GET /admin-auth/me — answers "is this token still good, and who is it for".
//
// The token is verified in-process against the same active keys this service
// publishes in its JWKS, then the user is loaded by `sub` from the database. Name and
// roles come from that row, never from the token: a token can outlive the roles it
// was minted with, and a disabled account must stop resolving even while an
// outstanding access token is still cryptographically valid.
//
// An agent hand-off token (cli:true) is re-checked against its cli_token row as well
// (CheckCLIToken), and the answer reports the role the token acts with — which may be
// lower than the owner's — plus a `token` object naming it. gateway_dev calls this
// route to admit a CLI token, so this is where revocation and demotion take effect.

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

// meResponse is the login user plus two account facts the account page needs
// and nothing else reports: whether a second factor is confirmed, and whether this is
// the password-only break-glass root. Both come from the row, like name and roles.
type meResponse struct {
	loginUser
	IsRoot     bool         `json:"is_root"`
	MFAEnabled bool         `json:"mfa_enabled"`
	Token      *meTokenInfo `json:"token,omitempty"`
}

// meTokenInfo describes the bearer itself when it is an agent token.
type meTokenInfo struct {
	ID        string    `json:"id"`
	CLI       bool      `json:"cli"`
	Agent     string    `json:"agent"`
	Role      string    `json:"role"`
	ExpiresAt time.Time `json:"expires_at"`
	// ServiceAccount is set when a service-account exchange issued the token; it carries
	// the scopes the MCP server and the edge enforce.
	ServiceAccount *meServiceAccount `json:"service_account,omitempty"`
}

// meServiceAccount is the service account behind a token, as /me reports it.
type meServiceAccount struct {
	ID        string         `json:"id"`
	Label     string         `json:"label"`
	OwnerID   string         `json:"owner_id"`
	MaxRole   string         `json:"max_role"`
	Scopes    svcacct.Scopes `json:"scopes"`
	ExpiresAt time.Time      `json:"expires_at"`
}

// MeStore is what /me reads.
type MeStore interface {
	UserByID(ctx context.Context, id string) (store.User, error)
	CLITokenByID(ctx context.Context, id string) (store.CLIToken, error)
	ServiceAccountByID(ctx context.Context, id string) (store.ServiceAccount, error)
}

// MeDeps is everything the /me handler needs.
type MeDeps struct {
	Store    MeStore
	Verifier *token.Verifier
	Logger   *slog.Logger
	Now      func() time.Time
}

// Me returns the GET /admin-auth/me handler.
func Me(deps MeDeps) http.HandlerFunc {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}

	return func(w http.ResponseWriter, r *http.Request) {
		claims, reason := deps.Verifier.Verify(BearerToken(r))
		if reason != "" {
			WriteError(w, r, http.StatusUnauthorized, reason, token.MessageFor(reason))
			return
		}

		if claims.CLI {
			chk, reason, err := CheckCLITokenFull(r.Context(), deps.Store, claims, now())
			user := chk.User
			if err != nil {
				internalError(w, r, log, "check cli token", err)
				return
			}
			if reason != "" {
				WriteError(w, r, http.StatusUnauthorized, reason, CLIReasonMessage(reason))
				return
			}
			var exp time.Time
			if claims.ExpiresAt != nil {
				exp = claims.ExpiresAt.Time
			}
			info := &meTokenInfo{ID: claims.ID, CLI: true, Agent: claims.Agent,
				Role: HighestRole(claims.Roles), ExpiresAt: exp.UTC()}
			if a := chk.Account; a != nil {
				info.ServiceAccount = &meServiceAccount{ID: a.ID, Label: a.Label, OwnerID: a.OwnerID,
					MaxRole: a.MaxRole, Scopes: a.Scopes, ExpiresAt: a.ExpiresAt.UTC()}
			}
			writeJSON(w, http.StatusOK, meResponse{
				loginUser:  loginUser{ID: user.ID, Name: user.Name, Roles: claims.Roles},
				IsRoot:     user.IsRoot,
				MFAEnabled: user.TOTPConfirmedAt != nil,
				Token:      info,
			})
			return
		}

		user, err := deps.Store.UserByID(r.Context(), claims.Subject)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
				return
			}
			internalError(w, r, log, "load staff user", err)
			return
		}
		if user.Status != "active" {
			WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
			return
		}

		writeJSON(w, http.StatusOK, meResponse{
			loginUser:  loginUser{ID: user.ID, Name: user.Name, Roles: user.Roles},
			IsRoot:     user.IsRoot,
			MFAEnabled: user.TOTPConfirmedAt != nil,
		})
	}
}

// BearerToken returns the credential from the Authorization header, or "" when the
// header is absent or is not a bearer credential. It mirrors Gateway's parser so a
// header Gateway would accept is not rejected here for a formatting reason.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}
