// Package player verifies the Auth-issued access tokens the matchmaker's public listener
// accepts (design/19 MM-5), and carries the verified identity through the request
// context.
//
// It is the third service to hold a copy of this code — Session and Economy hold the others —
// and that is deliberate: the services are separate modules with separate release cycles, and
// `00-common-stack.md` §1a makes re-verifying the token inside the service that owns the data a
// rule rather than a nicety. Gateway's check protects the network; this one protects the queue,
// because a matchmaker that trusted a header would let anything on otomo-net queue any party.
//
// What is verified is the player identity domain (06-auth-identity-contract.md §4): EdDSA only,
// a required `exp`, the pinned issuer and audience, and a `sub` that must be a UUID — a player id
// is the primary key of everything the caller can reach, so a subject that is not one is refused
// before a handler sees it. A `roles` claim is ignored even when a token carries one: player
// tokens have no roles, and a matchmaker route never asks for one.
package player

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
)

// fetchTimeout bounds one JWKS request when the keys come from a URL. Without it the library's
// default is a minute, long enough for a half-open connection to stall start-up.
const fetchTimeout = 5 * time.Second

// Rejection reasons. These are the COM-5 error codes in the response body, so the 401 a client
// sees and the reason an operator reads in a log line are the same string. The set is the one
// Gateway and Session use, so one refusal has one name across the platform.
const (
	ReasonMissingToken     = "missing_token"
	ReasonInvalidSignature = "invalid_signature"
	ReasonExpired          = "expired"
	ReasonAudienceMismatch = "aud_mismatch"
	ReasonIssuerMismatch   = "iss_mismatch"
	// ReasonInvalidToken is the fallback for a token that is well-formed JSON but fails for a
	// reason outside that closed list: a malformed structure, a missing or unusable subject, a
	// not-yet-valid `nbf`, or an unparseable signing method. A key set that has not arrived yet
	// lands here too when the client exists but holds no key.
	ReasonInvalidToken = "invalid_token"
)

// Identity is a verified player token.
type Identity struct {
	// Subject is the `sub` claim: the player's UUID, as Auth minted it.
	Subject string
}

// PlayerUUID returns the subject as a UUID. It cannot fail: Verify refuses a token whose `sub`
// is not a UUID before returning an Identity, so a zero UUID here means a caller constructed
// an Identity by hand — a bug in this service, not a client error.
func (i *Identity) PlayerUUID() uuid.UUID {
	id, err := uuid.Parse(i.Subject)
	if err != nil {
		return uuid.UUID{}
	}
	return id
}

// claimsKey is the context key a verified Identity is stored under. It is an unexported struct
// type, so no importing package can collide with it.
type claimsKey struct{}

// WithIdentity returns a copy of ctx carrying id.
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, claimsKey{}, id)
}

// IdentityFrom returns the verified identity stored by WithIdentity, or nil when the request
// carries none — which can only happen on a route whose guard was not applied, and is a bug in
// the route table rather than a client error.
func IdentityFrom(ctx context.Context) *Identity {
	id, _ := ctx.Value(claimsKey{}).(*Identity)
	return id
}

// playerClaims is the wire shape a player token is parsed into: the registered claims only.
// Parsing into a struct with no `roles` field is part of the point: a staff role in a player
// token is not merely ignored, it is never read.
type playerClaims struct {
	jwt.RegisteredClaims
}

// Verifier checks player tokens against one key source: the JWKS file Auth exports, or — in
// local development only — Auth's JWKS over HTTP. It never holds both, and the file wins when a
// deployment configures one, because the file is the trust root (01-auth §5.2).
type Verifier struct {
	issuer   string
	audience string
	skew     time.Duration

	// url and refresh are the URL mode; a URL verifier stores its client here once built.
	url     string
	refresh time.Duration
	kf      atomic.Pointer[keyfunc.Keyfunc]

	// file is the file mode, nil for a URL verifier.
	file *fileKeys
}

// NewFileVerifier returns a Verifier whose keys come from the JWKS file Auth exports into a
// read-only mount. The file is re-stat'ed every fileInterval; a missing or unparseable file
// keeps the last good set, and until a set has loaded every token is refused.
func NewFileVerifier(path, issuer, audience string, skew time.Duration) *Verifier {
	return &Verifier{
		issuer: issuer, audience: audience, skew: skew,
		file: &fileKeys{path: path},
	}
}

// NewURLVerifier returns a Verifier whose keys are fetched from url. It exists for local
// development, where no exported JWKS file is mounted; a deployment configures the file instead.
func NewURLVerifier(url, issuer, audience string, refresh, skew time.Duration) *Verifier {
	return &Verifier{
		issuer: issuer, audience: audience, skew: skew,
		url: url, refresh: refresh,
	}
}

// File is the JWKS file this verifier reads, or "" for a URL verifier. It is what a start-up
// log line and a readiness message name.
func (v *Verifier) File() string {
	if v.file == nil {
		return ""
	}
	return v.file.path
}

// URL is the JWKS endpoint a URL verifier fetches, or "" for a file verifier.
func (v *Verifier) URL() string { return v.url }

// Start begins loading the keys and returns immediately. The process must be able to listen
// whether or not Auth has written its file yet: until a key set has loaded every player request
// is refused and /readyz reports the verifier as not ready, which is the honest description of a
// service that cannot verify anyone.
//
// The context ends the refresh; cancelling it does not close the listeners.
func (v *Verifier) Start(ctx context.Context) {
	if v.file != nil {
		v.file.start(ctx)
		return
	}
	go func() {
		built, err := keyfunc.NewDefaultOverrideCtx(ctx, []string{v.url}, keyfunc.Override{
			HTTPTimeout: fetchTimeout,
			// NoErrorReturnFirstHTTPReq keeps its default of true, so an unreachable endpoint
			// yields a working-but-empty client and the library's ticker keeps retrying.
			RefreshInterval: v.refresh,
			RefreshErrorHandlerFunc: func(string) func(context.Context, error) {
				return func(ctx context.Context, err error) {
					// Warn, not Error: this repeats every refresh interval for as long as Auth is
					// not up, and /readyz is the signal that says whether it matters.
					slog.WarnContext(ctx, "jwks refresh failed", "url", v.url, "err", err)
				}
			},
		})
		if err != nil {
			// Only a malformed URL or key set reaches here, never an unavailable host. This
			// verifier can never admit anyone; the process keeps serving and /readyz stays 503.
			slog.ErrorContext(ctx, "cannot build the jwks client; every player token will be rejected",
				"url", v.url, "err", err)
			return
		}
		v.kf.Store(&built)
		slog.InfoContext(ctx, "jwks client started", "url", v.url, "issuer", v.issuer)
	}()
}

// Ready reports whether a key set is loaded, so readiness can say why no player can be
// admitted. A refresh that fails after a good one keeps the previous keys and stays ready.
func (v *Verifier) Ready(ctx context.Context) bool {
	if v.file != nil {
		return v.file.ready()
	}
	built := v.kf.Load()
	if built == nil {
		return false
	}
	keys, err := (*built).Storage().KeyReadAll(ctx)
	return err == nil && len(keys) > 0
}

// Verify checks one bearer token and returns either the verified identity or the reason it was
// rejected. A "" reason means the token was accepted, and the identity is then non-nil.
func (v *Verifier) Verify(ctx context.Context, token string) (*Identity, string) {
	if token == "" {
		return nil, ReasonMissingToken
	}
	keys := v.keyfunc()
	if keys == nil {
		return nil, ReasonInvalidToken
	}

	claims := &playerClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims,
		keys.KeyfuncCtx(ctx),
		// Pinning the algorithm is what prevents algorithm substitution: without it
		// ParseWithClaims trusts whatever `alg` the token header names.
		jwt.WithValidMethods([]string{"EdDSA"}),
		// iss and aud are checked against the token's own claims, not inferred from which key
		// set answered, so a staff token is refused on a player route even if the two domains
		// ever shared a key.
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
	if _, err := uuid.Parse(claims.Subject); err != nil {
		return nil, ReasonInvalidToken
	}
	return &Identity{Subject: claims.Subject}, ""
}

// keyfunc returns the current key set, or nil when none has arrived yet.
func (v *Verifier) keyfunc() keyfunc.Keyfunc {
	if v.file != nil {
		return v.file.keyfunc()
	}
	if built := v.kf.Load(); built != nil {
		return *built
	}
	return nil
}

// ReasonFor maps a parse failure onto one of the reasons above.
//
// Signature and key-resolution failures come first: a forged token's other claims are
// meaningless, so labelling it "expired" because it also happens to be stale points an operator
// at the wrong cause. Issuer is then tested before audience, because a token from the other
// domain is wrong on both claims at once and the issuer names which domain it came from.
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

// BearerToken returns the token from the Authorization header, or "" when the header is absent
// or is not a bearer credential.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}
