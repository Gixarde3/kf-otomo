// Package auth verifies the tokens this service is called with, from two separate identity
// domains.
//
// Player routes take Auth-issued player tokens (`iss https://auth.otomo.internal`, `aud
// otomo:player`); the small staff surface under /api/admin/telemetry takes admin-auth staff tokens
// (`aud otomo:staff`). The two are verified against different key sets, different issuers and
// different audiences, so a token from one domain is refused on the other's routes by the
// mechanism itself rather than by a role check — the same separation every other service with an
// admin surface keeps.
//
// There is one Verifier type built two ways rather than one verifier with a mode flag reading
// the same code: the difference is which claims are required (a player's `sub` must be a UUID
// because it is the key money is filed under; a staff subject is admin-auth's account id).
//
// Verification is an independent second check behind Gateway's (COM-4 and
// 00-common-stack.md §1a): a private network keeps outsiders out, but every service still
// verifies issuer and audience itself rather than treating "this came from inside the
// network" as authorization. So rejecting a token is the normal outcome of being called
// directly, and only the second line of defence.
//
// The verifier is services/session/internal/auth's player half, copied: internal packages
// cannot be shared across modules, and the alternative — importing Session's verifier — would
// make one service's release depend on another's internals.
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/jwksfile"
)

// fetchTimeout bounds one JWKS request. Without it the library's own default is a minute,
// which is long enough for a half-open connection to stall start-up.
const fetchTimeout = 5 * time.Second

// Rejection reasons. These are the values of telemetry_token_rejected_total{reason} and, at the
// same time, the COM-5 error code in the response body, so an operator reading a client's 401
// and an operator reading the metric are looking at the same string. The set is deliberately
// identical to Gateway's, Session's and Config's.
const (
	ReasonMissingToken     = "missing_token"
	ReasonInvalidSignature = "invalid_signature"
	ReasonExpired          = "expired"
	ReasonAudienceMismatch = "aud_mismatch"
	ReasonIssuerMismatch   = "iss_mismatch"
	// ReasonInvalidToken is the fallback for a token that is well-formed JSON but fails for
	// a reason outside that closed list: malformed structure, a missing or unusable subject,
	// a not-yet-valid `nbf`, or an unparseable signing method. A JWKS that has not been
	// fetched yet surfaces as invalid_signature, because a `kid` that resolves to nothing is
	// an unverifiable token — nothing was verified.
	ReasonInvalidToken = "invalid_token"
)

// Verifier checks tokens against Auth's player JWKS. The key set is built once and lives for
// the process: keyfunc starts a refresh goroutine before the first fetch, so building one per
// request would leak a goroutine per call.
type Verifier struct {
	url      string
	issuer   string
	audience string
	refresh  time.Duration
	skew     time.Duration

	// kf is nil until the first fetch completes. A nil client rejects everything, which is
	// the correct direction to be wrong in for a process that has not yet seen any public
	// key.
	kf atomic.Pointer[keyfunc.Keyfunc]

	// file, when set, is the only key source: the JWKS the issuer exports, read from a mount
	// (01-auth §5.2). The URL is then never fetched.
	file *jwksfile.Loader

	// staff marks the admin-auth domain: the subject is not a player UUID and the token's
	// `roles` claim is read, where a player token's is ignored.
	staff bool
}

// NewPlayerVerifier returns a Verifier that fetches Auth's JWKS from url. It exists for local
// development; a deployment reads the exported file instead.
func NewPlayerVerifier(url, issuer, audience string, refresh, skew time.Duration) *Verifier {
	return &Verifier{url: url, issuer: issuer, audience: audience, refresh: refresh, skew: skew}
}

// NewPlayerFileVerifier returns a Verifier whose keys come from the JWKS file Auth exports.
// The file is re-stat'ed every jwksfile.DefaultInterval; a missing or unparseable file keeps
// the last good set, and until a set has loaded every token is rejected.
func NewPlayerFileVerifier(path, issuer, audience string, skew time.Duration) *Verifier {
	return &Verifier{
		issuer: issuer, audience: audience, skew: skew,
		file: jwksfile.New(path, jwksfile.DefaultInterval, nil),
	}
}

// NewStaffVerifier returns a Verifier for admin-auth's staff domain, fetching its JWKS from url.
// It exists for local development; a deployment reads the exported file instead.
func NewStaffVerifier(url, issuer, audience string, refresh, skew time.Duration) *Verifier {
	return &Verifier{url: url, issuer: issuer, audience: audience, refresh: refresh, skew: skew, staff: true}
}

// NewStaffFileVerifier returns a Verifier for admin-auth's staff domain whose keys come from the
// JWKS file admin-auth exports.
func NewStaffFileVerifier(path, issuer, audience string, skew time.Duration) *Verifier {
	return &Verifier{
		issuer: issuer, audience: audience, skew: skew, staff: true,
		file: jwksfile.New(path, jwksfile.DefaultInterval, nil),
	}
}

// URL is the JWKS endpoint this verifier was built on, or "" for a file verifier. It exists
// so a readiness message can name the endpoint that has not answered yet.
func (v *Verifier) URL() string { return v.url }

// File is the JWKS file this verifier reads, or "" for a URL verifier.
func (v *Verifier) File() string {
	if v.file == nil {
		return ""
	}
	return v.file.Path()
}

// Start begins fetching the keys and returns immediately: the service must be able to listen
// whether or not Auth is up yet, and an unavailable JWKS endpoint must never keep the process
// from starting. Until keys arrive every request is rejected and /readyz reports 503 — which
// is the honest description of a service that cannot verify anyone.
func (v *Verifier) Start(ctx context.Context) {
	if v.file != nil {
		v.file.Start(ctx)
		return
	}
	go func() {
		kf, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{v.url}, keyfunc.Override{
			HTTPTimeout: fetchTimeout,
			// NoErrorReturnFirstHTTPReq stays at its default of true, so an unreachable
			// endpoint yields a working-but-empty client rather than an error. keyfunc's
			// ticker then keeps retrying until the service appears.
			RefreshInterval: v.refresh,
			RefreshErrorHandlerFunc: func(string) func(context.Context, error) {
				return func(ctx context.Context, err error) {
					// Warn, not Error: this fires every refresh interval for as long as the
					// issuer is not deployed, and Error there would be noise an operator
					// learns to ignore. /readyz is the signal that says whether it matters.
					slog.WarnContext(ctx, "jwks refresh failed", "url", v.url, "err", err)
				}
			},
		})
		if err != nil {
			slog.ErrorContext(ctx, "cannot build the jwks client; every player token will be rejected",
				"url", v.url, "err", err)
			return
		}
		v.kf.Store(&kf)
		slog.InfoContext(ctx, "jwks client started", "url", v.url, "issuer", v.issuer)
	}()
}

// Ready reports whether at least one key has been fetched. A refresh that failed after a
// successful one keeps the previous keys and stays ready.
func (v *Verifier) Ready(ctx context.Context) bool {
	if v.file != nil {
		return v.file.Ready()
	}
	kf := v.kf.Load()
	if kf == nil {
		return false
	}
	keys, err := (*kf).Storage().KeyReadAll(ctx)
	return err == nil && len(keys) > 0
}

// Source names what the verifier reads, for a readiness message that has to say which thing
// is missing.
func (v *Verifier) Source() string {
	if v.file != nil {
		return v.file.Path()
	}
	return v.url
}

// Verify checks one bearer token and returns either the verified identity or the reason it
// was rejected. A "" reason means the token was accepted, and the identity is then non-nil.
//
// The algorithm is pinned to EdDSA, which is what stops an algorithm-substitution attack, and
// issuer and audience are checked against the token's own claims rather than inferred from
// which key set answered — that is what stops a staff token being accepted here even if the
// two domains ever shared a key by accident. A `roles` claim on a player token is ignored:
// this service has no role to grant.
func (v *Verifier) Verify(ctx context.Context, token string) (*Identity, string) {
	if token == "" {
		return nil, ReasonMissingToken
	}

	keys := v.keyfunc()
	if keys == nil {
		return nil, ReasonInvalidToken
	}

	if v.staff {
		claims := &staffClaims{}
		parsed, err := jwt.ParseWithClaims(token, claims,
			keys.KeyfuncCtx(ctx),
			jwt.WithValidMethods([]string{"EdDSA"}),
			jwt.WithIssuer(v.issuer),
			jwt.WithAudience(v.audience),
			jwt.WithLeeway(v.skew),
			jwt.WithExpirationRequired(),
		)
		if err != nil || !parsed.Valid || claims.Subject == "" {
			return nil, ReasonFor(err)
		}
		return &Identity{Roles: claims.Roles, Name: claims.Name, Actor: claims.Subject, ServiceAccount: claims.SA}, ""
	}

	claims := &playerClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims,
		keys.KeyfuncCtx(ctx),
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithLeeway(v.skew),
		jwt.WithExpirationRequired(),
	)
	if err != nil || !parsed.Valid {
		return nil, ReasonFor(err)
	}
	if claims.Subject == "" {
		return nil, ReasonInvalidToken
	}
	// A player's `sub` is the primary key of the account this service files money under, so
	// a subject that is not a UUID can only ever produce a failed cast deep inside a query.
	// Refusing it at the edge turns that into a clean 401.
	id, err := uuid.Parse(claims.Subject)
	if err != nil {
		return nil, ReasonInvalidToken
	}
	return &Identity{Subject: id}, ""
}

// keyfunc returns the current key set, or nil when none has arrived yet.
func (v *Verifier) keyfunc() keyfunc.Keyfunc {
	if v.file != nil {
		return v.file.Keyfunc()
	}
	if kf := v.kf.Load(); kf != nil {
		return *kf
	}
	return nil
}

// ReasonFor maps a parse failure onto one of the reasons above.
//
// Signature and key-resolution failures come first: a forged token's other claims are
// meaningless, so labelling it "expired" because it also happens to be stale would point an
// operator at the wrong cause. Issuer is tested before audience, because a token from another
// domain is wrong on both and the issuer is the one that names *which* domain it came from.
func ReasonFor(err error) string {
	switch {
	case err == nil:
		return ReasonInvalidToken
	case errors.Is(err, jwt.ErrTokenSignatureInvalid), errors.Is(err, jwt.ErrTokenUnverifiable):
		return ReasonInvalidSignature
	case errors.Is(err, jwt.ErrTokenExpired):
		return ReasonExpired
	case errors.Is(err, jwt.ErrTokenInvalidIssuer):
		return ReasonIssuerMismatch
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return ReasonAudienceMismatch
	default:
		return ReasonInvalidToken
	}
}

// MessageFor is the human-readable half of the COM-5 body. Deliberately vague about which key
// or claim disagreed: the reason code carries what an operator needs, and a client does not
// need to be told how to forge a better token.
func MessageFor(reason string) string {
	switch reason {
	case ReasonMissingToken:
		return "an access token is required"
	case ReasonExpired:
		return "the access token has expired"
	case ReasonAudienceMismatch, ReasonIssuerMismatch:
		return "the access token was not issued for this service"
	default:
		return "the access token is not valid"
	}
}

// BearerToken returns the token from the Authorization header, or "" when the header is
// absent or not a bearer credential.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// playerClaims is the wire shape a player token is parsed into: registered claims only, plus an
// ignored `roles` array so a token carrying one still parses. A player has no role to grant here;
// ignoring the claim is what stops a forged `roles: ["admin"]` on an otherwise valid player token
// from reaching a staff route.
type playerClaims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles,omitempty"`
}

// staffClaims is the wire shape an admin-auth staff token is parsed into. `roles` and `name` are
// admin-auth's own claims (06-auth-identity-contract.md §5).
type staffClaims struct {
	jwt.RegisteredClaims
	Roles []string `json:"roles,omitempty"`
	Name  string   `json:"name,omitempty"`
	// SA is set on a token exchanged from a service-account secret (admin-auth's service
	// accounts). Only its presence is read here: such a token never reaches a telemetry route.
	SA string `json:"sa,omitempty"`
}
