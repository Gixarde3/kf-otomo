// Agent hand-off tokens under /api/admin/auth/cli-tokens.
//
// A signed-in staff member mints a short-lived access token in the admin UI and hands
// it to a coding agent or the otomo CLI, so the agent never sees a password or a TOTP
// code. The token is an ordinary staff access token — same key, issuer, audience and
// roles claim, so every verifier enforces it exactly like a browser token — plus
// `cli:true`, an `agent` label and a jti naming its cli_token row.
//
// What makes it safe to hand over:
//
//   - minting needs a browser session (a CLI token cannot mint another) and a fresh
//     TOTP code (step-up), so an agent holding a token cannot extend or widen it;
//   - the role is the owner's CURRENT role or a lower one they choose, never higher;
//   - it is not refreshable and lives at most ADMIN_AUTH_CLI_TOKEN_MAX_TTL (8 h cap);
//   - CheckCLIToken re-reads the row and the owner on every use that reaches this
//     service, and gateway_dev asks /admin-auth/me (which runs it) before admitting a
//     CLI token, so revocation, a disabled account and a demotion below the minted
//     role all stop the token within the gateway's short cache window;
//   - the agent label rides in the token's name claim, so every downstream audit row
//     says which agent acted for whom.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/mfa"
	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

const (
	// DefaultCLITokenTTL and MaxCLITokenTTL apply when the config leaves them zero.
	DefaultCLITokenTTL = time.Hour
	MaxCLITokenTTL     = 8 * time.Hour
	// maxLiveCLITokens bounds how many live tokens one account may hold.
	maxLiveCLITokens = 10
	// cliTokenHistory is how long an expired or revoked token stays in the list.
	cliTokenHistory = 7 * 24 * time.Hour
	maxAgentLabel   = 64

	// Refusal codes specific to agent tokens. gateway_dev passes them through, and the
	// otomo CLI maps each to an exit code and a hint.
	ReasonCLITokenRevoked  = "token_revoked"
	ReasonCLIRoleChanged   = "role_changed"
	codeCLITokenNotAllowed = "cli_token_not_allowed"
	// codeServiceAccountNotAllowed refuses a service-account token on a management route:
	// an agent never manages credentials, its own or anyone's.
	codeServiceAccountNotAllowed = "service_account_not_allowed"
)

// CLITokenStore is the subset of *store.DB the agent-token handlers need.
type CLITokenStore interface {
	UserByID(ctx context.Context, id string) (store.User, error)
	MFAUserByID(ctx context.Context, id string) (store.MFAUser, error)
	MarkTOTPStep(ctx context.Context, userID string, step int64) (bool, error)
	CreateCLIToken(ctx context.Context, in store.NewCLIToken, actor store.Entry) (store.CLIToken, error)
	CLITokenByID(ctx context.Context, id string) (store.CLIToken, error)
	ListCLITokens(ctx context.Context, userID string, keepFor time.Duration, limit int) ([]store.CLIToken, error)
	RevokeCLIToken(ctx context.Context, id string, actor store.Entry) (bool, error)
	ServiceAccountByID(ctx context.Context, id string) (store.ServiceAccount, error)
}

// CLITokenDeps is everything the agent-token handlers need.
type CLITokenDeps struct {
	Store      CLITokenStore
	Signer     *token.Signer
	Verifier   *token.Verifier
	Key        []byte // the TOTP sealing key
	PrevKey    []byte // ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH: opens and verifies, never seals
	DefaultTTL time.Duration
	MaxTTL     time.Duration
	Logger     *slog.Logger
	Now        func() time.Time
}

func (d CLITokenDeps) log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

func (d CLITokenDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d CLITokenDeps) ttls() (def, max time.Duration) {
	def, max = d.DefaultTTL, d.MaxTTL
	if max <= 0 || max > MaxCLITokenTTL {
		max = MaxCLITokenTTL
	}
	if def <= 0 {
		def = DefaultCLITokenTTL
	}
	if def > max {
		def = max
	}
	return def, max
}

// roleRank orders the staff roles; an unknown role ranks 0.
var roleRank = map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}

// HighestRole returns the strongest known role in roles, or "".
func HighestRole(roles []string) string {
	best := ""
	for _, r := range roles {
		if roleRank[r] > roleRank[best] {
			best = r
		}
	}
	return best
}

// CheckCLIToken re-validates a verified CLI token against the database: its row must
// exist, belong to the token's subject, be neither revoked nor expired, and carry the
// role the token claims; the owner must be active and still hold at least that role.
// It returns the owner and "" when the token is usable, or a refusal reason. err is a
// database failure the caller must answer with a 500.
//
// A token issued by a service-account exchange (its row carries service_account_id) is
// also checked against that account: the account must exist, be neither revoked nor
// expired, and the token's role must not exceed min(owner's current role, the account's
// max_role). This is what makes revoking or narrowing a service account reach tokens
// already issued, through the same short re-check the edge runs for every agent token.
func CheckCLIToken(ctx context.Context, st CLICheckStore, claims *token.Claims, now time.Time) (store.User, string, error) {
	c, reason, err := CheckCLITokenFull(ctx, st, claims, now)
	return c.User, reason, err
}

// CLICheckStore is what the agent-token re-check reads.
type CLICheckStore interface {
	UserByID(ctx context.Context, id string) (store.User, error)
	CLITokenByID(ctx context.Context, id string) (store.CLIToken, error)
	ServiceAccountByID(ctx context.Context, id string) (store.ServiceAccount, error)
}

// CLICheck is a usable agent token's owner and, for a service-account token, the account.
type CLICheck struct {
	User    store.User
	Account *store.ServiceAccount
}

// CheckCLITokenFull is CheckCLIToken that also returns the service account.
func CheckCLITokenFull(ctx context.Context, st CLICheckStore, claims *token.Claims, now time.Time) (CLICheck, string, error) {
	row, err := st.CLITokenByID(ctx, claims.ID)
	if errors.Is(err, store.ErrNotFound) {
		return CLICheck{}, token.ReasonInvalidToken, nil
	}
	if err != nil {
		return CLICheck{}, "", err
	}
	if row.UserID != claims.Subject || len(claims.Roles) != 1 || claims.Roles[0] != row.Role || row.ServiceAccountID != claims.SA {
		return CLICheck{}, token.ReasonInvalidToken, nil
	}
	if row.Status(now) != "active" {
		return CLICheck{}, ReasonCLITokenRevoked, nil
	}
	user, err := st.UserByID(ctx, claims.Subject)
	if errors.Is(err, store.ErrNotFound) {
		return CLICheck{}, token.ReasonInvalidToken, nil
	}
	if err != nil {
		return CLICheck{}, "", err
	}
	if user.Status != "active" {
		return CLICheck{}, token.ReasonInvalidToken, nil
	}
	allowed := HighestRole(user.Roles)
	var acct *store.ServiceAccount
	if row.ServiceAccountID != "" {
		a, err := st.ServiceAccountByID(ctx, row.ServiceAccountID)
		if errors.Is(err, store.ErrNotFound) {
			return CLICheck{}, ReasonCLITokenRevoked, nil
		}
		if err != nil {
			return CLICheck{}, "", err
		}
		if a.Status(now) != "active" || a.OwnerID != claims.Subject {
			return CLICheck{}, ReasonCLITokenRevoked, nil
		}
		// A token issued before the account's scopes, max role or secret last changed is
		// refused even if its row was not revoked: the check does not rely on the write.
		if row.CreatedAt.Before(a.ChangedAt) {
			return CLICheck{}, ReasonCLITokenRevoked, nil
		}
		acct = &a
		allowed = svcacct.EffectiveRole(allowed, a.MaxRole)
	}
	if roleRank[allowed] < roleRank[row.Role] {
		return CLICheck{}, ReasonCLIRoleChanged, nil
	}
	return CLICheck{User: user, Account: acct}, "", nil
}

// CLIReasonMessage is the human half of a CheckCLIToken refusal.
func CLIReasonMessage(reason string) string {
	switch reason {
	case ReasonCLITokenRevoked:
		return "this agent token was revoked or has expired; mint a new one in the admin UI (account menu, Connect an agent)"
	case ReasonCLIRoleChanged:
		return "the token's owner no longer holds the role it was minted with; mint a new one in the admin UI"
	default:
		return token.MessageFor(reason)
	}
}

type mintCLITokenRequest struct {
	Agent      string `json:"agent"`
	Role       string `json:"role"`
	TTLSeconds int64  `json:"ttl_seconds"`
	Code       string `json:"code"`
}

type cliTokenJSON struct {
	ID        string     `json:"id"`
	UserID    string     `json:"user_id"`
	UserName  string     `json:"user_name"`
	Agent     string     `json:"agent"`
	Role      string     `json:"role"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	Current   bool       `json:"current"`
}

type mintCLITokenResponse struct {
	cliTokenJSON
	Token     string `json:"token"`
	TokenType string `json:"token_type"`
	ExpiresIn int64  `json:"expires_in"`
}

func cliTokenJSONFrom(t store.CLIToken, now time.Time, currentID string) cliTokenJSON {
	return cliTokenJSON{
		ID: t.ID, UserID: t.UserID, UserName: t.UserName, Agent: t.Agent, Role: t.Role,
		Status: t.Status(now), CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, RevokedAt: t.RevokedAt,
		Current: currentID != "" && t.ID == currentID,
	}
}

// validAgentLabel accepts 1–64 characters of letters, digits, space and ._:@/+- so
// the label is safe in a JWT claim, an audit row and a log line.
func validAgentLabel(s string) bool {
	if s == "" || len(s) > maxAgentLabel {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune(" ._:@/+-", c)
		if !ok {
			return false
		}
	}
	return true
}

// cliCaller verifies the bearer and, for a CLI token, re-checks it. It answers the
// refusal itself and returns ok=false.
func (d CLITokenDeps) cliCaller(w http.ResponseWriter, r *http.Request) (*token.Claims, store.User, bool) {
	return agentCaller(w, r, d.Store, d.Verifier, d.log(), d.now())
}

// agentCaller is cliCaller over any store that can run the agent-token re-check, so the
// service-account handlers share it.
func agentCaller(w http.ResponseWriter, r *http.Request, st CLICheckStore, verifier *token.Verifier, log *slog.Logger, now time.Time) (*token.Claims, store.User, bool) {
	claims, reason := verifier.Verify(BearerToken(r))
	if reason != "" {
		WriteError(w, r, http.StatusUnauthorized, reason, token.MessageFor(reason))
		return nil, store.User{}, false
	}
	if claims.SA != "" {
		WriteError(w, r, http.StatusForbidden, codeServiceAccountNotAllowed,
			"a service account token cannot manage agent tokens; a person does that in the admin UI")
		return nil, store.User{}, false
	}
	if claims.CLI {
		user, reason, err := CheckCLIToken(r.Context(), st, claims, now)
		if err != nil {
			internalError(w, r, log, "check cli token", err)
			return nil, store.User{}, false
		}
		if reason != "" {
			WriteError(w, r, http.StatusUnauthorized, reason, CLIReasonMessage(reason))
			return nil, store.User{}, false
		}
		return claims, user, true
	}
	user, err := st.UserByID(r.Context(), claims.Subject)
	if errors.Is(err, store.ErrNotFound) || (err == nil && user.Status != "active") {
		WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
		return nil, store.User{}, false
	}
	if err != nil {
		internalError(w, r, log, "load staff caller", err)
		return nil, store.User{}, false
	}
	return claims, user, true
}

// MintCLIToken returns POST /api/admin/auth/cli-tokens.
func MintCLIToken(deps CLITokenDeps) http.HandlerFunc {
	log := deps.log()
	return func(w http.ResponseWriter, r *http.Request) {
		claims, reason := deps.Verifier.Verify(BearerToken(r))
		if reason != "" {
			WriteError(w, r, http.StatusUnauthorized, reason, token.MessageFor(reason))
			return
		}
		if claims.CLI {
			WriteError(w, r, http.StatusForbidden, codeCLITokenNotAllowed,
				"an agent token cannot mint another token; a person signs in to the admin UI and mints one there")
			return
		}
		user, err := deps.Store.MFAUserByID(r.Context(), claims.Subject)
		if errors.Is(err, store.ErrNotFound) || (err == nil && user.Status != "active") {
			WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
			return
		}
		if err != nil {
			internalError(w, r, log, "load mfa user", err)
			return
		}

		var req mintCLITokenRequest
		if !decodeAdminBody(w, r, &req) {
			return
		}
		req.Agent = strings.TrimSpace(req.Agent)
		if !validAgentLabel(req.Agent) {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "agent",
				"agent must be 1-64 characters of letters, digits, spaces and . _ : @ / + -")
			return
		}
		if user.IsRoot {
			WriteError(w, r, http.StatusForbidden, "root_protected", "the break-glass root account cannot mint agent tokens")
			return
		}
		current := HighestRole(user.Roles)
		role := strings.TrimSpace(req.Role)
		if role == "" {
			role = current
		}
		if _, known := roleRank[role]; !known {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "role", "role must be viewer, live_ops or admin")
			return
		}
		if roleRank[role] > roleRank[current] {
			writeFieldError(w, r, http.StatusForbidden, "insufficient_role", "role",
				fmt.Sprintf("a token cannot carry a role above your current role (%s)", current))
			return
		}
		def, max := deps.ttls()
		ttl := def
		if req.TTLSeconds != 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
			if req.TTLSeconds < 60 || ttl > max {
				writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "ttl_seconds",
					fmt.Sprintf("ttl_seconds must be between 60 and %d", int64(max/time.Second)))
				return
			}
		}

		// Step-up: a current TOTP code, under the same replay guard as every other
		// use. An account without a factor must enroll one first, because a token
		// that outlives the browser session must not rest on the password alone.
		if user.TOTPConfirmedAt == nil {
			WriteError(w, r, http.StatusForbidden, "mfa_required",
				"set up two-step sign-in on your account page before connecting an agent")
			return
		}
		code := strings.TrimSpace(req.Code)
		if code == "" {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "code", "code must be the 6-digit code from your authenticator app")
			return
		}
		secret, err := mfa.OpenWith(deps.Key, deps.PrevKey, user.ID, user.TOTPSecretEnc)
		if err != nil {
			internalError(w, r, log, "open mfa secret", err)
			return
		}
		now := deps.now()
		step, ok := mfa.Validate(secret, code, now)
		if ok {
			ok, err = deps.Store.MarkTOTPStep(r.Context(), user.ID, step)
			if err != nil {
				internalError(w, r, log, "mark totp step", err)
				return
			}
		}
		if !ok {
			// 422 rather than the account pages' 401: a 401 makes the console refresh
			// and retry, which would replay the same code into a second refusal.
			WriteError(w, r, http.StatusUnprocessableEntity, "invalid_code", invalidCodeMessage)
			return
		}

		actor := store.Entry{ID: user.ID, Name: user.Name}
		row, err := deps.Store.CreateCLIToken(r.Context(), store.NewCLIToken{
			UserID: user.ID, Agent: req.Agent, Role: role, ExpiresAt: now.Add(ttl),
			IP: clientIP(r), MaxLive: maxLiveCLITokens,
		}, actor)
		if errors.Is(err, store.ErrTooManyCLITokens) {
			WriteError(w, r, http.StatusConflict, "too_many_tokens",
				fmt.Sprintf("you already have %d live agent tokens; revoke one first", maxLiveCLITokens))
			return
		}
		if err != nil {
			internalError(w, r, log, "create cli token", err)
			return
		}
		signed, err := deps.Signer.IssueCLI(token.CLIToken{
			ID: row.ID, Subject: user.ID, Name: user.Name + " (agent: " + req.Agent + ")",
			Role: role, Agent: req.Agent, TTL: row.ExpiresAt.Sub(now),
		}, now)
		if err != nil {
			internalError(w, r, log, "sign cli token", err)
			return
		}
		writeJSON(w, http.StatusCreated, mintCLITokenResponse{
			cliTokenJSON: cliTokenJSONFrom(row, now, ""),
			Token:        signed,
			TokenType:    "Bearer",
			ExpiresIn:    int64(ttl / time.Second),
		})
	}
}

// ListCLITokens returns GET /api/admin/auth/cli-tokens: the caller's own tokens, or
// with ?all=1 every account's (admin only). A CLI token may list its owner's tokens;
// `current` marks the one making the request.
func ListCLITokens(deps CLITokenDeps) http.HandlerFunc {
	log := deps.log()
	return func(w http.ResponseWriter, r *http.Request) {
		claims, user, ok := deps.cliCaller(w, r)
		if !ok {
			return
		}
		owner := user.ID
		if all, _ := strconv.ParseBool(r.URL.Query().Get("all")); all {
			if !callerIsAdmin(claims, user) {
				WriteError(w, r, http.StatusForbidden, "insufficient_role", "the admin role is required to list every account's tokens")
				return
			}
			owner = ""
		}
		rows, err := deps.Store.ListCLITokens(r.Context(), owner, cliTokenHistory, 200)
		if err != nil {
			internalError(w, r, log, "list cli tokens", err)
			return
		}
		now := deps.now()
		current := ""
		if claims.CLI {
			current = claims.ID
		}
		out := make([]cliTokenJSON, 0, len(rows))
		for _, t := range rows {
			out = append(out, cliTokenJSONFrom(t, now, current))
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
	}
}

// RevokeCLIToken returns DELETE /api/admin/auth/cli-tokens/{id}. The owner may revoke
// their own token (a CLI token may revoke itself); an admin may revoke anyone's. 204 on
// success and on an already revoked token, 404 for an unknown or foreign one.
func RevokeCLIToken(deps CLITokenDeps) http.HandlerFunc {
	log := deps.log()
	return func(w http.ResponseWriter, r *http.Request) {
		claims, user, ok := deps.cliCaller(w, r)
		if !ok {
			return
		}
		id := r.PathValue("id")
		row, err := deps.Store.CLITokenByID(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && row.UserID != user.ID && !callerIsAdmin(claims, user)) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such agent token")
			return
		}
		if err != nil {
			internalError(w, r, log, "load cli token", err)
			return
		}
		if _, err := deps.Store.RevokeCLIToken(r.Context(), id, store.Entry{ID: user.ID, Name: user.Name}); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				WriteError(w, r, http.StatusNotFound, "not_found", "no such agent token")
				return
			}
			internalError(w, r, log, "revoke cli token", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// callerIsAdmin judges the role the request acts with: a CLI token's own (possibly
// scoped-down) role, a browser token's owner's row.
func callerIsAdmin(claims *token.Claims, user store.User) bool {
	if claims.CLI {
		return HighestRole(claims.Roles) == "admin"
	}
	return HighestRole(user.Roles) == "admin"
}

// writeFieldError is WriteError with details.field, the shape the console and the
// CLI read to place a refusal on the input that caused it.
func writeFieldError(w http.ResponseWriter, r *http.Request, status int, code, field, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeErrorBodyWithField(w, r, code, field, message)
}

func writeErrorBodyWithField(w http.ResponseWriter, r *http.Request, code, field, message string) {
	type detail struct {
		Code      string            `json:"code"`
		Message   string            `json:"message"`
		RequestID string            `json:"request_id"`
		Details   map[string]string `json:"details"`
	}
	_ = json.NewEncoder(w).Encode(map[string]detail{"error": {
		Code: code, Message: message, RequestID: RequestID(r.Context()),
		Details: map[string]string{"field": field},
	}})
}
