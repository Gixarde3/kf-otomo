// Package playerauth verifies the access token a player presents to chat's player listener.
//
// It is the player half of services/session/internal/auth (and Economy's copy of it), reduced to
// what chat needs and copied for the same reason Economy's is: internal packages cannot be shared
// across modules, and importing Session's would tie chat's release to Session's internals. The
// scheme is the platform's: Auth's Ed25519 key set (the JWKS file Auth exports in a deployment,
// the URL for local development), the algorithm pinned to EdDSA, issuer and audience checked
// against the token's own claims, and a `sub` that must be a player UUID. A `roles` claim on a
// player token is never read.
package playerauth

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
	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/jwksfile"
)

// fetchTimeout bounds one JWKS request.
const fetchTimeout = 5 * time.Second

// Rejection reasons: the COM-5 code of a 401 and the same strings Session, Economy and Gateway use.
const (
	ReasonMissingToken     = "missing_token"
	ReasonInvalidSignature = "invalid_signature"
	ReasonExpired          = "expired"
	ReasonAudienceMismatch = "aud_mismatch"
	ReasonIssuerMismatch   = "iss_mismatch"
	ReasonInvalidToken     = "invalid_token"
)

// Verifier checks player tokens against Auth's key set.
type Verifier struct {
	url      string
	issuer   string
	audience string
	refresh  time.Duration
	skew     time.Duration
	log      *slog.Logger

	// kf is nil until the first fetch completes: a nil key set rejects everything, which is
	// the right direction to be wrong in for a process that has seen no public key yet.
	kf atomic.Pointer[keyfunc.Keyfunc]
	// file, when set, is the only key source and the URL is never fetched.
	file *jwksfile.Loader
}

// NewURLVerifier returns a Verifier that fetches Auth's JWKS from url. For local development.
func NewURLVerifier(url, issuer, audience string, refresh, skew time.Duration, log *slog.Logger) *Verifier {
	return &Verifier{url: url, issuer: issuer, audience: audience, refresh: refresh, skew: skew, log: orDefault(log)}
}

// NewFileVerifier returns a Verifier whose keys come from the JWKS file Auth exports. The file is
// re-stat'ed periodically; a missing or unparseable file keeps the last good set.
func NewFileVerifier(path, issuer, audience string, skew time.Duration, log *slog.Logger) *Verifier {
	log = orDefault(log)
	return &Verifier{issuer: issuer, audience: audience, skew: skew, log: log,
		file: jwksfile.New(path, jwksfile.DefaultInterval, log)}
}

func orDefault(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.Default()
	}
	return log
}

// Start begins loading keys and returns immediately: chat must listen whether or not Auth is up
// yet. Until keys arrive every token is rejected.
func (v *Verifier) Start(ctx context.Context) {
	if v.file != nil {
		v.file.Start(ctx)
		return
	}
	go func() {
		kf, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{v.url}, keyfunc.Override{
			HTTPTimeout:     fetchTimeout,
			RefreshInterval: v.refresh,
			RefreshErrorHandlerFunc: func(string) func(context.Context, error) {
				return func(ctx context.Context, err error) {
					v.log.WarnContext(ctx, "player jwks refresh failed", "url", v.url, "err", err)
				}
			},
		})
		if err != nil {
			v.log.ErrorContext(ctx, "cannot build the player jwks client; every player token will be rejected",
				"url", v.url, "err", err)
			return
		}
		v.kf.Store(&kf)
	}()
}

// Ready reports whether at least one key has been loaded.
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

// Source names what the verifier reads, for a readiness message.
func (v *Verifier) Source() string {
	if v.file != nil {
		return v.file.Path()
	}
	return v.url
}

type claims struct {
	jwt.RegisteredClaims
	// Roles is parsed so a token that carries one still parses, and never read.
	Roles []string `json:"roles,omitempty"`
}

// Verify checks one bearer token and returns the player's id, or the reason it was rejected.
func (v *Verifier) Verify(ctx context.Context, token string) (string, string) {
	if token == "" {
		return "", ReasonMissingToken
	}
	keys := v.keyfunc()
	if keys == nil {
		return "", ReasonInvalidToken
	}
	c := &claims{}
	parsed, err := jwt.ParseWithClaims(token, c, keys.KeyfuncCtx(ctx),
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer(v.issuer),
		jwt.WithAudience(v.audience),
		jwt.WithLeeway(v.skew),
		jwt.WithExpirationRequired(),
	)
	if err != nil || !parsed.Valid {
		return "", ReasonFor(err)
	}
	id, err := uuid.Parse(c.Subject)
	if err != nil {
		return "", ReasonInvalidToken
	}
	return id.String(), ""
}

func (v *Verifier) keyfunc() keyfunc.Keyfunc {
	if v.file != nil {
		return v.file.Keyfunc()
	}
	if kf := v.kf.Load(); kf != nil {
		return *kf
	}
	return nil
}

// ReasonFor maps a parse failure onto one of the reasons above. Signature failures come first (a
// forged token's other claims mean nothing) and the issuer before the audience (it names which
// domain a wrong-domain token came from).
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

// MessageFor is the human half of the COM-5 body, deliberately vague about which claim failed.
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

// BearerToken returns the token from the Authorization header, or "".
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}
