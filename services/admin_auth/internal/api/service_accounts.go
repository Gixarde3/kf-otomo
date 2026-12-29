// Service accounts under /api/admin/auth/service-accounts, and the exchange route
// POST /admin-auth/service-token.
//
// A service account is persistent, scoped access for an agent. An admin creates one in
// the admin UI (browser session plus a fresh TOTP code, like minting an agent token), it
// receives a secret shown exactly once, and the agent exchanges that secret for access
// tokens of at most MaxAccessTTL. Those tokens are ordinary staff tokens — same key,
// issuer, audience and roles claim, `cli:true` — plus `sa` (the account id) and `scp`
// (channels, namespaces, propose_only), so every service keeps verifying one kind of JWT
// and the edge's existing short re-check (GET /admin-auth/me, CheckCLIToken) is what
// makes revocation, rotation of the owner's role and expiry take effect.
//
// What bounds a service account:
//
//   - creating, changing, rotating one needs a browser session of an ADMIN with a fresh
//     TOTP code; no agent token, service account or not, can do it;
//   - its tokens carry min(owner's current role, max_role), re-evaluated at every
//     exchange and every re-check, so it can never exceed either;
//   - it lives at most 90 days from its last secret rotation;
//   - the exchange is rate limited per client address and refuses with one message for
//     every wrong-secret case, so it is not an oracle;
//   - the secret is stored only as an HMAC under a server-derived key and compared in
//     constant time; it is never logged.

package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/mfa"
	"github.com/otomo-live/otomo/services/admin_auth/internal/sharedlimit"
	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

const (
	// maxLiveServiceAccounts bounds the live accounts across the system.
	maxLiveServiceAccounts = 100
	// serviceAccountHistory is how long an expired or revoked account stays in the list.
	serviceAccountHistory = 30 * 24 * time.Hour

	// minServiceTokenTTL is the least remaining life of an account worth issuing a token for.
	minServiceTokenTTL = 5 * time.Second

	codeInvalidServiceSecret = "invalid_service_secret"
	codeRateLimited          = "rate_limited"
)

// ServiceAccountStore is the subset of *store.DB the service-account handlers need.
type ServiceAccountStore interface {
	UserByID(ctx context.Context, id string) (store.User, error)
	MFAUserByID(ctx context.Context, id string) (store.MFAUser, error)
	MarkTOTPStep(ctx context.Context, userID string, step int64) (bool, error)
	CLITokenByID(ctx context.Context, id string) (store.CLIToken, error)
	ServiceAccountByID(ctx context.Context, id string) (store.ServiceAccount, error)
	CreateServiceAccount(ctx context.Context, in store.NewServiceAccount, actor store.Entry) (store.ServiceAccount, error)
	ListServiceAccounts(ctx context.Context, ownerID string, keepFor time.Duration, limit int) ([]store.ServiceAccount, error)
	UpdateServiceAccount(ctx context.Context, id, maxRole string, scopes svcacct.Scopes, actor store.Entry) (store.ServiceAccount, error)
	RotateServiceAccount(ctx context.Context, id, secretHash string, issuedAt, expiresAt time.Time, actor store.Entry) (store.ServiceAccount, error)
	RevokeServiceAccount(ctx context.Context, id string, actor store.Entry) (bool, error)
	IssueServiceToken(ctx context.Context, in store.NewServiceToken) (store.CLIToken, error)
}

// ServiceAccountDeps is everything the service-account handlers need.
type ServiceAccountDeps struct {
	Store    ServiceAccountStore
	Signer   *token.Signer
	Verifier *token.Verifier
	Key      []byte // the server key the secret hash and the TOTP step-up use
	PrevKey  []byte // ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH: opens and verifies, never seals
	// AccessTTL is the default lifetime of an exchanged token; MaxAccessTTL the cap.
	// Zero values mean svcacct.DefaultAccessTTL and svcacct.MaxAccessTTL.
	AccessTTL    time.Duration
	MaxAccessTTL time.Duration
	Limiter      *ExchangeLimiter
	// Enabled gates the exchange route; TrustedKey, when set, lets the MCP service name
	// the caller it exchanges for (X-Otomo-Trusted-Key plus X-Otomo-Client-Ip).
	Enabled    bool
	TrustedKey string
	Logger     *slog.Logger
	Now        func() time.Time
}

func (d ServiceAccountDeps) log() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

func (d ServiceAccountDeps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d ServiceAccountDeps) ttls() (def, max time.Duration) {
	def, max = d.AccessTTL, d.MaxAccessTTL
	if max <= 0 || max > svcacct.MaxAccessTTL {
		max = svcacct.MaxAccessTTL
	}
	if def <= 0 {
		def = svcacct.DefaultAccessTTL
	}
	if def > max {
		def = max
	}
	return def, max
}

// ---------------------------------------------------------------------------
// Wire shapes
// ---------------------------------------------------------------------------

type serviceAccountJSON struct {
	ID             string         `json:"id"`
	Label          string         `json:"label"`
	OwnerID        string         `json:"owner_id"`
	OwnerName      string         `json:"owner_name"`
	MaxRole        string         `json:"max_role"`
	Scopes         svcacct.Scopes `json:"scopes"`
	Status         string         `json:"status"`
	CreatedAt      time.Time      `json:"created_at"`
	SecretIssuedAt time.Time      `json:"secret_issued_at"`
	ExpiresAt      time.Time      `json:"expires_at"`
	LastUsedAt     *time.Time     `json:"last_used_at"`
	RevokedAt      *time.Time     `json:"revoked_at"`
}

func serviceAccountFrom(a store.ServiceAccount, now time.Time) serviceAccountJSON {
	return serviceAccountJSON{
		ID: a.ID, Label: a.Label, OwnerID: a.OwnerID, OwnerName: a.OwnerName, MaxRole: a.MaxRole,
		Scopes: a.Scopes, Status: a.Status(now), CreatedAt: a.CreatedAt, SecretIssuedAt: a.SecretIssuedAt,
		ExpiresAt: a.ExpiresAt, LastUsedAt: a.LastUsedAt, RevokedAt: a.RevokedAt,
	}
}

// serviceAccountSecretResponse is returned once, by create and rotate.
type serviceAccountSecretResponse struct {
	serviceAccountJSON
	Secret string `json:"secret"`
	Notice string `json:"notice"`
}

const secretNotice = "Copy the secret now; it is shown once and only a hash is kept. Hand it to the agent as OTOMO_SERVICE_SECRET."

type createServiceAccountRequest struct {
	Label         string         `json:"label"`
	OwnerID       string         `json:"owner_id"`
	MaxRole       string         `json:"max_role"`
	Scopes        svcacct.Scopes `json:"scopes"`
	ExpiresInDays int            `json:"expires_in_days"`
	Code          string         `json:"code"`
}

type updateServiceAccountRequest struct {
	MaxRole string         `json:"max_role"`
	Scopes  svcacct.Scopes `json:"scopes"`
	Code    string         `json:"code"`
}

type rotateServiceAccountRequest struct {
	ExpiresInDays int    `json:"expires_in_days"`
	Code          string `json:"code"`
}

// ---------------------------------------------------------------------------
// Callers and step-up
// ---------------------------------------------------------------------------

// browserAdmin verifies the bearer as a browser session of an active, non-root admin
// with two-step sign-in set up. It answers the refusal itself and returns ok=false.
// Agent tokens (CLI or service account) are refused: managing credentials is a person's
// act.
func (d ServiceAccountDeps) browserAdmin(w http.ResponseWriter, r *http.Request) (store.MFAUser, bool) {
	claims, reason := d.Verifier.Verify(BearerToken(r))
	if reason != "" {
		WriteError(w, r, http.StatusUnauthorized, reason, token.MessageFor(reason))
		return store.MFAUser{}, false
	}
	if claims.CLI || claims.SA != "" {
		WriteError(w, r, http.StatusForbidden, codeServiceAccountNotAllowed,
			"an agent token cannot manage service accounts; an admin signs in to the admin UI and does it there")
		return store.MFAUser{}, false
	}
	user, err := d.Store.MFAUserByID(r.Context(), claims.Subject)
	if errors.Is(err, store.ErrNotFound) || (err == nil && user.Status != "active") {
		WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
		return store.MFAUser{}, false
	}
	if err != nil {
		internalError(w, r, d.log(), "load mfa user", err)
		return store.MFAUser{}, false
	}
	if user.IsRoot {
		WriteError(w, r, http.StatusForbidden, "root_protected", "the break-glass root account cannot manage service accounts")
		return store.MFAUser{}, false
	}
	if HighestRole(user.Roles) != "admin" {
		WriteError(w, r, http.StatusForbidden, "insufficient_role", "the admin role is required to manage service accounts")
		return store.MFAUser{}, false
	}
	return user, true
}

// stepUp checks a fresh TOTP code under the replay guard, answering the refusal itself.
func (d ServiceAccountDeps) stepUp(w http.ResponseWriter, r *http.Request, user store.MFAUser, code string) bool {
	if user.TOTPConfirmedAt == nil {
		WriteError(w, r, http.StatusForbidden, "mfa_required",
			"set up two-step sign-in on your account page before managing service accounts")
		return false
	}
	code = strings.TrimSpace(code)
	if code == "" {
		writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "code", "code must be the 6-digit code from your authenticator app")
		return false
	}
	secret, err := mfa.OpenWith(d.Key, d.PrevKey, user.ID, user.TOTPSecretEnc)
	if err != nil {
		internalError(w, r, d.log(), "open mfa secret", err)
		return false
	}
	step, ok := mfa.Validate(secret, code, d.now())
	if ok {
		ok, err = d.Store.MarkTOTPStep(r.Context(), user.ID, step)
		if err != nil {
			internalError(w, r, d.log(), "mark totp step", err)
			return false
		}
	}
	if !ok {
		// 422 rather than 401, for the reason MintCLIToken gives: a 401 makes the console
		// refresh and replay the same code.
		WriteError(w, r, http.StatusUnprocessableEntity, "invalid_code", invalidCodeMessage)
		return false
	}
	return true
}

// ownerRole validates an owner and returns their current highest role.
func (d ServiceAccountDeps) ownerRole(ctx context.Context, ownerID string) (store.User, string, bool, error) {
	owner, err := d.Store.UserByID(ctx, ownerID)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, "", false, nil
	}
	if err != nil {
		return store.User{}, "", false, err
	}
	if owner.Status != "active" || owner.IsRoot {
		return store.User{}, "", false, nil
	}
	return owner, HighestRole(owner.Roles), true, nil
}

// ---------------------------------------------------------------------------
// Admin handlers
// ---------------------------------------------------------------------------

// CreateServiceAccount returns POST /api/admin/auth/service-accounts.
func CreateServiceAccount(d ServiceAccountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, ok := d.browserAdmin(w, r)
		if !ok {
			return
		}
		var req createServiceAccountRequest
		if !decodeAdminBody(w, r, &req) {
			return
		}
		req.Label = strings.TrimSpace(req.Label)
		if !svcacct.ValidLabel(req.Label) {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "label",
				"label must be 1-64 characters of letters, digits, spaces and . _ : @ / + -")
			return
		}
		scopes, err := req.Scopes.Normalize()
		if err != nil {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "scopes", err.Error())
			return
		}
		life, err := svcacct.ClampLifetime(req.ExpiresInDays)
		if err != nil {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "expires_in_days", err.Error())
			return
		}
		ownerID := strings.TrimSpace(req.OwnerID)
		if ownerID == "" {
			ownerID = admin.ID
		}
		owner, ownerHighest, ok2, err := d.ownerRole(r.Context(), ownerID)
		if err != nil {
			internalError(w, r, d.log(), "load owner", err)
			return
		}
		if !ok2 {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "owner_id", "owner must be an active staff account (not the root account)")
			return
		}
		maxRole := strings.TrimSpace(req.MaxRole)
		if maxRole == "" {
			maxRole = "viewer"
		}
		if !svcacct.ValidRole(maxRole) {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "max_role", "max_role must be viewer, live_ops or admin")
			return
		}
		// Never above the owner, and never above the admin creating it.
		if svcacct.RoleRank(maxRole) > svcacct.RoleRank(ownerHighest) || svcacct.RoleRank(maxRole) > svcacct.RoleRank(HighestRole(admin.Roles)) {
			writeFieldError(w, r, http.StatusForbidden, "insufficient_role", "max_role",
				fmt.Sprintf("max_role cannot exceed the owner's role (%s)", ownerHighest))
			return
		}
		if !d.stepUp(w, r, admin, req.Code) {
			return
		}

		id, err := svcacct.NewID()
		var secret string
		if err == nil {
			secret, err = svcacct.NewSecret(id)
		}
		if err != nil {
			internalError(w, r, d.log(), "generate service account secret", err)
			return
		}
		now := d.now()
		row, err := d.Store.CreateServiceAccount(r.Context(), store.NewServiceAccount{
			ID: id, Label: req.Label, OwnerID: owner.ID, MaxRole: maxRole, Scopes: scopes,
			SecretHash: svcacct.HashSecret(d.Key, secret), CreatedBy: admin.ID,
			IssuedAt: now, ExpiresAt: now.Add(life), MaxLive: maxLiveServiceAccounts,
		}, store.Entry{ID: admin.ID, Name: admin.Name})
		switch {
		case errors.Is(err, store.ErrLabelTaken):
			writeFieldError(w, r, http.StatusConflict, "label_taken", "label", "a live service account already uses that label")
			return
		case errors.Is(err, store.ErrTooManyServiceAccounts):
			WriteError(w, r, http.StatusConflict, "too_many_service_accounts",
				fmt.Sprintf("there are already %d live service accounts; revoke one first", maxLiveServiceAccounts))
			return
		case err != nil:
			internalError(w, r, d.log(), "create service account", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, serviceAccountSecretResponse{serviceAccountFrom(row, now), secret, secretNotice})
	}
}

// adminReader verifies a caller allowed to list and revoke service accounts: an admin
// browser session, with no second factor (revoking must be quick). Agent tokens, service
// account or not, are refused like on every other route here. The break-glass root may
// revoke, because an emergency is what it is for.
func (d ServiceAccountDeps) adminReader(w http.ResponseWriter, r *http.Request) (store.User, bool) {
	claims, reason := d.Verifier.Verify(BearerToken(r))
	if reason != "" {
		WriteError(w, r, http.StatusUnauthorized, reason, token.MessageFor(reason))
		return store.User{}, false
	}
	if claims.CLI || claims.SA != "" {
		WriteError(w, r, http.StatusForbidden, codeServiceAccountNotAllowed,
			"an agent token cannot manage service accounts; an admin signs in to the admin UI and does it there")
		return store.User{}, false
	}
	user, err := d.Store.UserByID(r.Context(), claims.Subject)
	if errors.Is(err, store.ErrNotFound) || (err == nil && user.Status != "active") {
		WriteError(w, r, http.StatusUnauthorized, token.ReasonInvalidToken, token.MessageFor(token.ReasonInvalidToken))
		return store.User{}, false
	}
	if err != nil {
		internalError(w, r, d.log(), "load staff caller", err)
		return store.User{}, false
	}
	if HighestRole(user.Roles) != "admin" {
		WriteError(w, r, http.StatusForbidden, "insufficient_role", "the admin role is required to manage service accounts")
		return store.User{}, false
	}
	return user, true
}

// ListServiceAccounts returns GET /api/admin/auth/service-accounts.
func ListServiceAccounts(d ServiceAccountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := d.adminReader(w, r); !ok {
			return
		}
		rows, err := d.Store.ListServiceAccounts(r.Context(), "", serviceAccountHistory, 200)
		if err != nil {
			internalError(w, r, d.log(), "list service accounts", err)
			return
		}
		now := d.now()
		out := make([]serviceAccountJSON, 0, len(rows))
		for _, a := range rows {
			out = append(out, serviceAccountFrom(a, now))
		}
		writeJSON(w, http.StatusOK, map[string]any{"service_accounts": out})
	}
}

// UpdateServiceAccount returns PATCH /api/admin/auth/service-accounts/{id}: replaces
// max_role and scopes.
func UpdateServiceAccount(d ServiceAccountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, ok := d.browserAdmin(w, r)
		if !ok {
			return
		}
		var req updateServiceAccountRequest
		if !decodeAdminBody(w, r, &req) {
			return
		}
		acct, err := d.Store.ServiceAccountByID(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) || (err == nil && acct.Status(d.now()) == "revoked") {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such service account")
			return
		}
		if err != nil {
			internalError(w, r, d.log(), "load service account", err)
			return
		}
		scopes, err := req.Scopes.Normalize()
		if err != nil {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "scopes", err.Error())
			return
		}
		maxRole := strings.TrimSpace(req.MaxRole)
		if !svcacct.ValidRole(maxRole) {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "max_role", "max_role must be viewer, live_ops or admin")
			return
		}
		_, ownerHighest, ok2, err := d.ownerRole(r.Context(), acct.OwnerID)
		if err != nil {
			internalError(w, r, d.log(), "load owner", err)
			return
		}
		if !ok2 || svcacct.RoleRank(maxRole) > svcacct.RoleRank(ownerHighest) {
			writeFieldError(w, r, http.StatusForbidden, "insufficient_role", "max_role", "max_role cannot exceed the owner's current role")
			return
		}
		if !d.stepUp(w, r, admin, req.Code) {
			return
		}
		row, err := d.Store.UpdateServiceAccount(r.Context(), acct.ID, maxRole, scopes, store.Entry{ID: admin.ID, Name: admin.Name})
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such service account")
			return
		}
		if err != nil {
			internalError(w, r, d.log(), "update service account", err)
			return
		}
		writeJSON(w, http.StatusOK, serviceAccountFrom(row, d.now()))
	}
}

// RotateServiceAccount returns POST /api/admin/auth/service-accounts/{id}/rotate: a new
// secret (shown once) and a fresh lifetime; the old secret stops working at once.
func RotateServiceAccount(d ServiceAccountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, ok := d.browserAdmin(w, r)
		if !ok {
			return
		}
		var req rotateServiceAccountRequest
		if !decodeAdminBody(w, r, &req) {
			return
		}
		acct, err := d.Store.ServiceAccountByID(r.Context(), r.PathValue("id"))
		if errors.Is(err, store.ErrNotFound) || (err == nil && acct.Status(d.now()) == "revoked") {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such service account")
			return
		}
		if err != nil {
			internalError(w, r, d.log(), "load service account", err)
			return
		}
		life, err := svcacct.ClampLifetime(req.ExpiresInDays)
		if err != nil {
			writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "expires_in_days", err.Error())
			return
		}
		if !d.stepUp(w, r, admin, req.Code) {
			return
		}
		secret, err := svcacct.NewSecret(acct.ID)
		if err != nil {
			internalError(w, r, d.log(), "generate service account secret", err)
			return
		}
		now := d.now()
		row, err := d.Store.RotateServiceAccount(r.Context(), acct.ID, svcacct.HashSecret(d.Key, secret), now, now.Add(life),
			store.Entry{ID: admin.ID, Name: admin.Name})
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such service account")
			return
		}
		if err != nil {
			internalError(w, r, d.log(), "rotate service account", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, serviceAccountSecretResponse{serviceAccountFrom(row, now), secret, secretNotice})
	}
}

// RevokeServiceAccount returns DELETE /api/admin/auth/service-accounts/{id}. 204 on
// success and when already revoked; no step-up, so an admin can cut an agent off fast.
func RevokeServiceAccount(d ServiceAccountDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, ok := d.adminReader(w, r)
		if !ok {
			return
		}
		_, err := d.Store.RevokeServiceAccount(r.Context(), r.PathValue("id"), store.Entry{ID: admin.ID, Name: admin.Name})
		if errors.Is(err, store.ErrNotFound) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such service account")
			return
		}
		if err != nil {
			internalError(w, r, d.log(), "revoke service account", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// ---------------------------------------------------------------------------
// The exchange
// ---------------------------------------------------------------------------

type exchangeRequest struct {
	Secret     string `json:"secret"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

type exchangeResponse struct {
	AccessToken    string    `json:"access_token"`
	TokenType      string    `json:"token_type"`
	ExpiresIn      int64     `json:"expires_in"`
	ExpiresAt      time.Time `json:"expires_at"`
	Role           string    `json:"role"`
	ServiceAccount struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"service_account"`
}

const invalidSecretMessage = "the service account secret is not valid, or the account is revoked or expired"

// dummyHash is compared against when the account id does not exist, so a request for a
// real id and one for a made-up id do the same work.
var dummyHash = svcacct.HashSecret([]byte("otomo-dummy"), "otomo-dummy")

// ExchangeServiceToken returns POST /admin-auth/service-token. The secret travels in the
// Authorization header (Bearer otsa_...) or the JSON body.
func ExchangeServiceToken(d ServiceAccountDeps) http.HandlerFunc {
	log := d.log()
	return func(w http.ResponseWriter, r *http.Request) {
		if !d.Enabled {
			WriteError(w, r, http.StatusNotFound, "service_accounts_disabled", "service account exchange is not enabled on this server")
			return
		}
		ip := d.exchangeIP(r)
		if d.Limiter != nil {
			if wait, ok := d.Limiter.Allow(r.Context(), ip, d.now()); !ok {
				w.Header().Set("Retry-After", fmt.Sprint(int(wait/time.Second)+1))
				WriteError(w, r, http.StatusTooManyRequests, codeRateLimited, "too many attempts; slow down")
				return
			}
		}
		fail := func(status int, code, msg string) {
			if d.Limiter != nil {
				d.Limiter.Fail(r.Context(), ip, d.now())
			}
			WriteError(w, r, status, code, msg)
		}

		var req exchangeRequest
		secret := BearerToken(r)
		// The secret comes from the header or, failing that, the body; the header form may
		// also carry a body for ttl_seconds. A missing or malformed body is just "no
		// secret", answered like every other bad credential.
		if r.ContentLength != 0 {
			_ = decodeOptionalBody(r, &req)
		}
		if secret == "" {
			secret = strings.TrimSpace(req.Secret)
		}
		id, err := svcacct.ParseSecret(secret)
		if err != nil {
			_ = svcacct.VerifyWith(d.Key, d.PrevKey, secret, dummyHash)
			fail(http.StatusUnauthorized, codeInvalidServiceSecret, invalidSecretMessage)
			return
		}
		acct, err := d.Store.ServiceAccountByID(r.Context(), id)
		found := err == nil
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			internalError(w, r, log, "load service account", err)
			return
		}
		stored := dummyHash
		if found {
			stored = acct.SecretHash
		}
		match := svcacct.VerifyWith(d.Key, d.PrevKey, secret, stored)
		now := d.now()
		if !found || !match || acct.Status(now) != "active" {
			fail(http.StatusUnauthorized, codeInvalidServiceSecret, invalidSecretMessage)
			return
		}

		// From here the caller has proved the secret, so specific reasons are safe to give.
		owner, ownerHighest, ok, err := d.ownerRole(r.Context(), acct.OwnerID)
		if err != nil {
			internalError(w, r, log, "load owner", err)
			return
		}
		if !ok {
			WriteError(w, r, http.StatusUnauthorized, "owner_disabled", "the owner of this service account is disabled")
			return
		}
		role := svcacct.EffectiveRole(ownerHighest, acct.MaxRole)
		if !svcacct.ValidRole(role) {
			WriteError(w, r, http.StatusForbidden, ReasonCLIRoleChanged, "the owner of this service account no longer holds a role")
			return
		}
		def, max := d.ttls()
		ttl := def
		if req.TTLSeconds != 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
			if req.TTLSeconds < 60 || ttl > max {
				writeFieldError(w, r, http.StatusBadRequest, "validation_failed", "ttl_seconds",
					fmt.Sprintf("ttl_seconds must be between 60 and %d", int64(max/time.Second)))
				return
			}
		}
		left := acct.ExpiresAt.Sub(now)
		if left < minServiceTokenTTL {
			// Too close to expiry to be worth a token (and too close for the row's own
			// expires_at > created_at check): treated as expired.
			fail(http.StatusUnauthorized, codeInvalidServiceSecret, invalidSecretMessage)
			return
		}
		if ttl > left {
			ttl = left
		}
		row, err := d.Store.IssueServiceToken(r.Context(), store.NewServiceToken{
			AccountID: acct.ID, OwnerID: owner.ID, Label: acct.Label, Role: role,
			ExpiresAt: now.Add(ttl), IP: ip,
		})
		if err != nil {
			internalError(w, r, log, "issue service token", err)
			return
		}
		signed, err := d.Signer.IssueCLI(token.CLIToken{
			ID: row.ID, Subject: owner.ID, Name: owner.Name + " (agent: " + acct.Label + ")",
			Role: role, Agent: acct.Label, TTL: row.ExpiresAt.Sub(now),
			ServiceAccountID: acct.ID, Scopes: acct.Scopes.Claim(),
		}, now)
		if err != nil {
			internalError(w, r, log, "sign service token", err)
			return
		}
		// Never log the secret or the token: the account id and label are enough.
		log.LogAttrs(r.Context(), slog.LevelInfo, "service_token_issued",
			slog.String("service_account", acct.ID), slog.String("label", acct.Label), slog.String("role", role),
			slog.String("request_id", RequestID(r.Context())))
		resp := exchangeResponse{AccessToken: signed, TokenType: "Bearer", ExpiresIn: int64(ttl / time.Second),
			ExpiresAt: row.ExpiresAt.UTC(), Role: role}
		resp.ServiceAccount.ID, resp.ServiceAccount.Label = acct.ID, acct.Label
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, resp)
	}
}

// ---------------------------------------------------------------------------
// Rate limiting
// ---------------------------------------------------------------------------

// ExchangeLimiter is a per-client-address limiter for the exchange route: a token
// bucket where every attempt costs 1 and a failed one costs 2 more. (Behind the MCP
// service every exchange arrives from that service's address, so the failure cost is kept
// low enough that its own failure budget cannot starve legitimate exchanges.) A legitimate agent
// exchanges a few times an hour; a guesser is stopped after a handful of failures. It
// sits behind the edge's own login limiter.
//
// In-process by default, which is right for one copy. With more than one, Share keeps
// the buckets in Valkey so the budget holds across every copy (otherwise a guesser gets
// N times the budget by landing on N copies). While Valkey cannot answer, the
// in-process buckets decide: a copy then enforces the full budget on what it sees, so an
// outage at worst multiplies the budget by the number of copies and never removes it.
// Failing closed instead would lock every agent out while Valkey is down, for a secret
// that is 256 random bits and not guessable at any of these rates.
type ExchangeLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	burst   float64
	refill  float64 // tokens per second

	shared *sharedlimit.Shared // nil: in-process only
}

type bucket struct {
	tokens float64
	at     time.Time
}

// NewExchangeLimiter builds a limiter: burst attempts at once, refilling one token per
// refillEvery.
func NewExchangeLimiter(burst int, refillEvery time.Duration) *ExchangeLimiter {
	return &ExchangeLimiter{buckets: map[string]*bucket{}, burst: float64(burst), refill: 1 / refillEvery.Seconds()}
}

func (l *ExchangeLimiter) take(ip string, now time.Time, cost float64, check bool) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[ip]
	if b == nil {
		if len(l.buckets) >= 10000 {
			for k, v := range l.buckets {
				if now.Sub(v.at) > time.Hour {
					delete(l.buckets, k)
				}
			}
			if len(l.buckets) >= 10000 {
				l.buckets = map[string]*bucket{}
			}
		}
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[ip] = b
	}
	if el := now.Sub(b.at).Seconds(); el > 0 {
		b.tokens += el * l.refill
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.at = now
	}
	if check && b.tokens < cost {
		return time.Duration((cost - b.tokens) / l.refill * float64(time.Second)), false
	}
	b.tokens -= cost
	return 0, true
}

// Share keeps the buckets in s, with the same burst and refill.
func (l *ExchangeLimiter) Share(s *sharedlimit.Shared) { l.shared = s }

func (l *ExchangeLimiter) sharedBucket() sharedlimit.Bucket {
	return sharedlimit.Bucket{Burst: l.burst, PerSecond: l.refill, IdleTTL: time.Hour}
}

// Allow charges one attempt; false carries how long until another would be allowed.
func (l *ExchangeLimiter) Allow(ctx context.Context, ip string, now time.Time) (time.Duration, bool) {
	if l.shared != nil {
		if wait, ok := l.shared.Take(ctx, ip, l.sharedBucket(), 1, true); ok {
			return wait, wait == 0
		}
	}
	return l.take(ip, now, 1, true)
}

// Fail charges the extra cost of a failed attempt.
func (l *ExchangeLimiter) Fail(ctx context.Context, ip string, now time.Time) {
	if l.shared != nil {
		if _, ok := l.shared.Take(ctx, ip, l.sharedBucket(), 2, false); ok {
			return
		}
	}
	l.take(ip, now, 2, false)
}

// decodeOptionalBody reads a small JSON object into dst and reports whether it did. It
// exists for the exchange's header form, where a body is allowed but never required.
func decodeOptionalBody(r *http.Request, dst any) bool {
	return json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(dst) == nil
}

// exchangeIP is the address the exchange is rate limited by. Normally the client's. A
// request that proves it comes from the MCP service (the shared key in X-Otomo-Trusted-Key,
// compared in constant time) may name the real caller in X-Otomo-Client-Ip, so a guesser
// behind the service is limited by its own address and cannot spend the service's. Anything
// else, including a wrong key or an unparseable address, falls back to the peer address.
func (d ServiceAccountDeps) exchangeIP(r *http.Request) string {
	ip := clientIP(r)
	if d.TrustedKey == "" {
		return ip
	}
	got := r.Header.Get("X-Otomo-Trusted-Key")
	if subtle.ConstantTimeCompare([]byte(got), []byte(d.TrustedKey)) != 1 {
		return ip
	}
	if p := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Otomo-Client-Ip"))); p != nil {
		return p.String()
	}
	return ip
}
