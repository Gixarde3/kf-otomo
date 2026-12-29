package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

// Console federation (design/48-console-federation-and-multi-host.md §5, §6).
//
// On a console: GET and PUT /api/admin/users/{id}/jurisdictions read and replace one staff member's
// roles in the other jurisdictions the console federates. They are admin routes like the rest of
// /api/admin/users; the roles land in the jr claim of the member's next access token.
//
// On a member: POST /internal/federation/token, on the internal listener only, mints the short-lived
// token a federated request is carried upstream with. Its caller is this stack's own gateway_dev,
// after it has checked the console's client certificate, the data boundary and the role cap; it
// proves that with the key both read from a secret file.

var jurisdictionRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// MaxJurisdictions bounds one staff member's jurisdiction roles, and with it the jr claim's size.
const MaxJurisdictions = 32

// JurisdictionStore is what the jurisdiction-role routes need.
type JurisdictionStore interface {
	JurisdictionRoles(ctx context.Context, staffID string) (map[string]string, error)
	SetJurisdictionRoles(ctx context.Context, staffID, actorID string, roles map[string]string, actor store.Entry) (map[string]string, error)
}

// JurisdictionDeps is what the jurisdiction-role routes need.
type JurisdictionDeps struct {
	Store  JurisdictionStore
	Logger *slog.Logger
}

type jurisdictionRolesJSON struct {
	Roles map[string]string `json:"roles"`
}

// GetUserJurisdictions returns GET /api/admin/users/{id}/jurisdictions.
func GetUserJurisdictions(deps JurisdictionDeps) http.HandlerFunc {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, err := uuid.Parse(id); err != nil {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such user")
			return
		}
		roles, err := deps.Store.JurisdictionRoles(r.Context(), id)
		if err != nil {
			internalError(w, r, log, "read jurisdiction roles", err)
			return
		}
		writeJSON(w, http.StatusOK, jurisdictionRolesJSON{Roles: roles})
	}
}

// PutUserJurisdictions returns PUT /api/admin/users/{id}/jurisdictions: the body's roles replace the
// staff member's roles in other jurisdictions; {"roles": {}} removes them all.
func PutUserJurisdictions(deps JurisdictionDeps) http.HandlerFunc {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var req jurisdictionRolesJSON
		if !decodeAdminBody(w, r, &req) {
			return
		}
		if req.Roles == nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "roles is required (an empty object removes every jurisdiction role)")
			return
		}
		if len(req.Roles) > MaxJurisdictions {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "at most 32 jurisdictions")
			return
		}
		for j, role := range req.Roles {
			if !jurisdictionRE.MatchString(j) {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", "a jurisdiction id is 1-32 lowercase letters, digits and dashes")
				return
			}
			if role != "viewer" && role != "live_ops" {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", "a jurisdiction role is viewer or live_ops; no console administers another jurisdiction")
				return
			}
		}
		id := r.PathValue("id")
		if _, err := uuid.Parse(id); err != nil {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such user")
			return
		}
		actor := caller(r)
		roles, err := deps.Store.SetJurisdictionRoles(r.Context(), id, actor.ID, req.Roles, store.Entry{ID: actor.ID, Name: actor.Name})
		switch {
		case errors.Is(err, store.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "not_found", "no such user")
			return
		case errors.Is(err, store.ErrRootProtected):
			WriteError(w, r, http.StatusForbidden, "root_protected", "the root account can only be changed through the CLI")
			return
		case errors.Is(err, store.ErrSelfModification):
			WriteError(w, r, http.StatusForbidden, "self_modification", "you cannot modify your own account")
			return
		case err != nil:
			internalError(w, r, log, "set jurisdiction roles", err)
			return
		}
		writeJSON(w, http.StatusOK, jurisdictionRolesJSON{Roles: roles})
	}
}

// FederationMintDeps is what the internal mint route needs.
type FederationMintDeps struct {
	Signer *token.Signer
	// Key is the shared secret (ADMIN_AUTH_FEDERATION_MINT_KEY_FILE); gateway_dev presents it as a
	// bearer token.
	Key    []byte
	Now    func() time.Time
	Logger *slog.Logger
}

type federationMintRequest struct {
	Console string `json:"console"`
	Subject string `json:"subject"`
	Name    string `json:"name"`
	Role    string `json:"role"`
}

type federationMintResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	Subject     string `json:"subject"`
}

// federationNamespace derives this jurisdiction's stand-in id for a console's staff member.
var federationNamespace = uuid.MustParse("6f746f6d-6f2d-4665-a46e-65726174696f")

// FederatedSubject is the stand-in id of subject at console.
func FederatedSubject(console, subject string) string {
	return uuid.NewSHA1(federationNamespace, []byte(console+"/"+subject)).String()
}

// FederationMint returns POST /internal/federation/token.
func FederationMint(deps FederationMintDeps) http.HandlerFunc {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(deps.Key) == 0 || subtle.ConstantTimeCompare([]byte(bearer), deps.Key) != 1 {
			WriteError(w, r, http.StatusUnauthorized, "invalid_credentials", "the federation mint key is missing or wrong")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		var req federationMintRequest
		if err := dec.Decode(&req); err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "the body is not the expected JSON")
			return
		}
		name := strings.TrimSpace(req.Name)
		switch {
		case !jurisdictionRE.MatchString(req.Console):
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "console must be a jurisdiction id")
			return
		case req.Subject == "" || len(req.Subject) > 128 || strings.IndexFunc(req.Subject, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0:
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "subject must be 1-128 printable characters")
			return
		case len(name) > 80 || strings.IndexFunc(name, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0:
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "name must be at most 80 printable characters")
			return
		case req.Role != "viewer" && req.Role != "live_ops":
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "role must be viewer or live_ops")
			return
		}
		if name == "" {
			name = "staff"
		}
		sub := FederatedSubject(req.Console, req.Subject)
		signed, err := deps.Signer.IssueFederated(token.FederatedToken{
			Subject: sub, Name: name + " (console " + req.Console + ")", Role: req.Role, Console: req.Console,
		}, now())
		if err != nil {
			internalError(w, r, log, "issue federated token", err)
			return
		}
		log.LogAttrs(r.Context(), slog.LevelInfo, "federated token minted",
			slog.String("console", req.Console), slog.String("console_subject", req.Subject), slog.String("subject", sub), slog.String("role", req.Role))
		writeJSON(w, http.StatusOK, federationMintResponse{AccessToken: signed, ExpiresIn: int64(token.FederatedTTL.Seconds()), Subject: sub})
	}
}
