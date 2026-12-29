// The OAuth 2.0 authorization-code provider: Google (design/21 §3.2) and, by
// configuration alone, any other provider that speaks the code flow (Discord, Twitch,
// a self-hosted OIDC server).
//
// The game runs the browser flow with PKCE and sends {code, code_verifier, redirect_uri}.
// Auth exchanges the code at the provider's token endpoint with its own client secret and
// learns who the player is one of two ways, chosen by configuration:
//
//   - ID token (OIDC, Google): the token response carries an RS256 ID token, whose
//     signature, issuer, audience, authorised party and expiry are all checked against
//     the provider's published keys. The subject is its sub.
//   - Userinfo (plain OAuth 2.0, Discord): the token response carries an access token,
//     which Auth presents once to the provider's userinfo endpoint; the subject is the
//     configured field (id, by default). The audience is implicit: the code was issued to
//     this deployment's client and redeemed with its secret.
//
// Why Auth exchanges the code rather than the client sending an ID token: the code is
// single use at the provider and PKCE ties it to the process that began the flow, so
// there is no nonce table to keep and no token that can be lifted from a client log and
// replayed (design/21 §3.2).
//
// Every URL here is operator configuration. Nothing from a request chooses where Auth
// connects; the one request-supplied URL, redirect_uri, is only checked against the
// allow-list and sent to the provider, which checks it again.
//
// Nothing here logs or returns the code, the verifier, the secret, a token, the subject,
// the redirect URI or a request URL. Outbound failures are reported by kind only.

package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// MethodGoogle is identity_binding.method for a Google identity.
const MethodGoogle = "google"

// Google's endpoints (design/21 §3.2, §3.3).
const (
	GoogleTokenURL = "https://oauth2.googleapis.com/token"
	GoogleJWKSURL  = "https://www.googleapis.com/oauth2/v3/certs"
)

// Bounds on what Auth reads from, and accepts as, a provider's answer.
const (
	maxOAuthResponse    = 64 << 10
	maxCodeLen          = 2048
	minVerifierLen      = 43
	maxVerifierLen      = 128
	maxRedirectURILen   = 512
	maxSubjectLen       = 255
	idTokenLeeway       = 60 * time.Second
	minLoopbackPort     = 1024
	maxLoopbackPort     = 65535
	maxIDTokenBytes     = 16 << 10
	oauthHintTailLength = 4
)

// OAuthSettings is one authorization-code provider's configuration.
type OAuthSettings struct {
	// Method is identity_binding.method and the label of every metric: "google", or the
	// configured name of a generic provider. It is validated by the caller.
	Method string
	// Label names the provider in messages to the player: "Google".
	Label string

	ClientID     string
	ClientSecret string // read from a file; never logged
	TokenURL     string
	// TokenAuth is how the client authenticates at the token endpoint: TokenAuthPost (the
	// default) sends client_id and client_secret in the form, TokenAuthBasic sends them as
	// HTTP Basic (RFC 6749 §2.3.1), which some providers (Epic Account Services among them)
	// require.
	TokenAuth string

	// ID token mode: JWKSURL and Issuers are set. Userinfo mode: UserinfoURL is set.
	// Exactly one of the two.
	JWKSURL   string
	Issuers   []string
	Algorithm string // "RS256" (the default); the only algorithm verified

	UserinfoURL  string
	SubjectField string // default "id"

	// RedirectURIs is the exact-match allow-list; AllowLoopback additionally admits an
	// RFC 8252 loopback redirect (http://127.0.0.1:port/ or http://[::1]:port/) on any
	// port, which is the only shape a desktop client can register.
	RedirectURIs  []string
	AllowLoopback bool

	Timeout time.Duration

	// Disabled turns the provider off whatever else is set: its configuration is
	// incomplete, and the caller has already said so at startup.
	Disabled bool
}

// The values of OAuthSettings.TokenAuth.
const (
	TokenAuthPost  = "post"
	TokenAuthBasic = "basic"
)

// OAuth verifies authorization codes for one provider. nil and the zero value are not
// configured and answer 503 provider_not_configured.
type OAuth struct {
	s        OAuthSettings
	client   *http.Client
	keys     *JWKSCache
	observer Observer
	log      *slog.Logger
	now      func() time.Time
}

// NewOAuth returns the provider for s. client may be nil. A settings value that is
// missing its client id, secret or token URL is "not configured", not an error: the
// provider is off and its routes answer 503 (design/21 §3.4).
func NewOAuth(s OAuthSettings, client *http.Client, log *slog.Logger) *OAuth {
	if log == nil {
		log = slog.Default()
	}
	if s.Algorithm == "" {
		s.Algorithm = "RS256"
	}
	if s.SubjectField == "" {
		s.SubjectField = "id"
	}
	if s.Label == "" {
		s.Label = s.Method
	}
	o := &OAuth{s: s, client: noRedirectClient(client), log: log, now: time.Now}
	if s.JWKSURL != "" {
		o.keys = NewJWKSCache(s.JWKSURL, client, s.Timeout)
	}
	return o
}

// NewGoogle returns the Google provider: the OIDC code flow against Google's endpoints
// (each overridable for the tests' fake), loopback redirects only, ID token mode.
func NewGoogle(clientID, secret, tokenURL, jwksURL string, timeout time.Duration, client *http.Client, log *slog.Logger) *OAuth {
	if tokenURL == "" {
		tokenURL = GoogleTokenURL
	}
	if jwksURL == "" {
		jwksURL = GoogleJWKSURL
	}
	return NewOAuth(OAuthSettings{
		Method: MethodGoogle, Label: "Google",
		ClientID: clientID, ClientSecret: secret, TokenURL: tokenURL,
		JWKSURL: jwksURL, Issuers: []string{"accounts.google.com", "https://accounts.google.com"},
		AllowLoopback: true, Timeout: timeout,
	}, client, log)
}

// Configured reports whether the provider has what it needs to run.
func (o *OAuth) Configured() bool {
	if o == nil || o.s.Disabled || o.s.ClientID == "" || o.s.ClientSecret == "" || o.s.TokenURL == "" {
		return false
	}
	return (o.keys != nil && len(o.s.Issuers) > 0) || o.s.UserinfoURL != ""
}

// SetObserver sets where the provider reports its checks. Call it before serving.
func (o *OAuth) SetObserver(ob Observer) {
	if o != nil {
		o.observer = ob
	}
}

// Method is the binding method.
func (o *OAuth) Method() string { return o.s.Method }

// Usage describes the body.
func (o *OAuth) Usage() string {
	return `body must be {"code": "<authorization code>", "code_verifier": "<PKCE verifier>", "redirect_uri": "<the redirect URI the browser flow used>"}`
}

// MaxBody is this provider's request-body cap.
func (o *OAuth) MaxBody() int64 { return maxProviderBody }

type oauthRequest struct {
	Code         *string `json:"code"`
	CodeVerifier *string `json:"code_verifier"`
	RedirectURI  *string `json:"redirect_uri"`
}

// Authenticate exchanges the code and verifies the answer.
func (o *OAuth) Authenticate(ctx context.Context, body json.RawMessage) (Subject, error) {
	if !o.Configured() {
		o.check(CheckNotConfigured)
		return Subject{}, NotConfigured(o.label())
	}
	var req oauthRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Code == nil || req.CodeVerifier == nil || req.RedirectURI == nil {
		return Subject{}, ErrMalformed
	}
	code, verifier, redirect := *req.Code, *req.CodeVerifier, *req.RedirectURI
	if code == "" || len(code) > maxCodeLen || !isPKCEVerifier(verifier) {
		return Subject{}, ErrMalformed
	}
	if !o.redirectAllowed(redirect) {
		o.check(CheckInvalid)
		return Subject{}, &Refusal{
			Status: http.StatusBadRequest, Code: "invalid_redirect_uri",
			Message: "redirect_uri is not one this server accepts",
			Length:  len(code), Check: "redirect_uri",
		}
	}

	tok, refusal := o.exchange(ctx, code, verifier, redirect)
	if refusal != nil {
		return Subject{}, refusal
	}
	var sub string
	if o.s.UserinfoURL != "" {
		sub, refusal = o.userinfo(ctx, tok.AccessToken, len(code))
	} else {
		sub, refusal = o.verifyIDToken(ctx, tok.IDToken, len(code))
	}
	if refusal != nil {
		return Subject{}, refusal
	}
	if !validSubject(sub) {
		o.check(CheckInvalid)
		return Subject{}, invalidCredential(len(code), "sub")
	}
	o.check(CheckOK)
	return Subject{Method: o.s.Method, ExternalID: sub, DisplayHint: tail(sub, oauthHintTailLength)}, nil
}

func (o *OAuth) label() string {
	if o == nil || o.s.Label == "" {
		return "This"
	}
	return o.s.Label
}

type tokenAnswer struct {
	IDToken     string `json:"id_token"`
	AccessToken string `json:"access_token"`
	Error       string `json:"error"`
}

// exchange redeems the code at the token endpoint.
func (o *OAuth) exchange(ctx context.Context, code, verifier, redirect string) (tokenAnswer, *Refusal) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirect)
	form.Set("client_id", o.s.ClientID)
	if o.s.TokenAuth != TokenAuthBasic {
		form.Set("client_secret", o.s.ClientSecret)
	}

	ctx, cancel := context.WithTimeout(ctx, o.s.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.s.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		o.log.LogAttrs(ctx, slog.LevelError, "oauth token request could not be built; check the token URL setting",
			slog.String("method", o.s.Method))
		o.check(CheckUnavailable)
		return tokenAnswer{}, Unavailable(o.label(), len(code), "token_request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if o.s.TokenAuth == TokenAuthBasic {
		// RFC 6749 §2.3.1: each half form-encoded before it is joined.
		req.SetBasicAuth(url.QueryEscape(o.s.ClientID), url.QueryEscape(o.s.ClientSecret))
	}

	start := time.Now()
	resp, err := o.client.Do(req)
	if o.observer != nil {
		o.observer.ProviderRequest(o.s.Method, time.Since(start))
	}
	if err != nil {
		return tokenAnswer{}, o.transportFailure(ctx, err, len(code), "token")
	}
	defer resp.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponse+1))
	if readErr == nil && len(raw) > maxOAuthResponse {
		readErr = errors.New("too large")
	}
	var ans tokenAnswer
	jsonErr := errors.New("unparsed")
	if readErr == nil {
		jsonErr = json.Unmarshal(raw, &ans)
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || (resp.StatusCode >= 300 && resp.StatusCode < 400):
		o.log.LogAttrs(ctx, slog.LevelWarn, "oauth token endpoint unavailable",
			slog.String("method", o.s.Method), slog.Int("status", resp.StatusCode))
		o.check(CheckUnavailable)
		return tokenAnswer{}, Unavailable(o.label(), len(code), "token_status")
	case resp.StatusCode == http.StatusUnauthorized || (jsonErr == nil && ans.Error == "invalid_client"):
		// Our client id or secret is wrong: the deployment's fault, not the caller's.
		o.log.LogAttrs(ctx, slog.LevelError, "oauth provider refused this server's client credentials; check the client id and client secret settings",
			slog.String("method", o.s.Method), slog.Int("status", resp.StatusCode))
		o.check(CheckKeyRefused)
		return tokenAnswer{}, Unavailable(o.label(), len(code), "token_client_refused")
	case resp.StatusCode != http.StatusOK:
		// invalid_grant: a used, expired or forged code, or a wrong verifier.
		o.check(CheckInvalid)
		return tokenAnswer{}, invalidCredential(len(code), "token_rejected")
	case jsonErr != nil:
		o.log.LogAttrs(ctx, slog.LevelWarn, "oauth token endpoint answered with a body that is not JSON",
			slog.String("method", o.s.Method))
		o.check(CheckUnavailable)
		return tokenAnswer{}, Unavailable(o.label(), len(code), "token_body")
	}
	return ans, nil
}

// transportFailure classifies a failed outbound call by kind. It never uses err.Error():
// Go's *url.Error prints the URL it failed on.
func (o *OAuth) transportFailure(ctx context.Context, err error, length int, what string) *Refusal {
	kind := "network"
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "timeout"
	}
	o.log.LogAttrs(ctx, slog.LevelWarn, "oauth provider unreachable",
		slog.String("method", o.s.Method), slog.String("kind", kind), slog.String("call", what))
	o.check(CheckUnavailable)
	return Unavailable(o.label(), length, what+"_"+kind)
}

// idClaims are the ID token claims Auth reads.
type idClaims struct {
	Issuer          string           `json:"iss"`
	Subject         string           `json:"sub"`
	Audience        jwt.ClaimStrings `json:"aud"`
	AuthorizedParty string           `json:"azp"`
	Expiry          *jwt.NumericDate `json:"exp"`
	IssuedAt        *jwt.NumericDate `json:"iat"`
}

func (c *idClaims) GetExpirationTime() (*jwt.NumericDate, error) { return c.Expiry, nil }
func (c *idClaims) GetIssuedAt() (*jwt.NumericDate, error)       { return c.IssuedAt, nil }
func (c *idClaims) GetNotBefore() (*jwt.NumericDate, error)      { return nil, nil }
func (c *idClaims) GetIssuer() (string, error)                   { return c.Issuer, nil }
func (c *idClaims) GetSubject() (string, error)                  { return c.Subject, nil }
func (c *idClaims) GetAudience() (jwt.ClaimStrings, error)       { return c.Audience, nil }

// verifyIDToken checks the ID token's signature against the provider's keys and then its
// issuer, audience, authorised party and times, in the order of design/21 §3.2.
func (o *OAuth) verifyIDToken(ctx context.Context, raw string, length int) (string, *Refusal) {
	if raw == "" || len(raw) > maxIDTokenBytes {
		o.check(CheckInvalid)
		return "", invalidCredential(length, "id_token")
	}
	// The header decides nothing but whether the token is refused: the algorithm is the
	// one configured (RS256), and there must be a kid to look the key up by.
	var hdr jwt.RegisteredClaims
	unverified, _, perr := jwt.NewParser().ParseUnverified(raw, &hdr)
	if perr != nil {
		return "", o.invalid(length, "alg")
	}
	if kid, _ := unverified.Header["kid"].(string); unverified.Method == nil || unverified.Method.Alg() != o.s.Algorithm || kid == "" {
		return "", o.invalid(length, "alg")
	}
	var keyFailure *Refusal
	claims := &idClaims{}
	// The algorithm is pinned here, never taken from the header: the header's alg decides
	// nothing but whether the token is refused. Claims validation is done below, by hand,
	// so each failure names its own check.
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{o.s.Algorithm}),
		jwt.WithoutClaimsValidation(),
	).ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" || len(kid) > 256 {
			return nil, errors.New("no kid")
		}
		key, kerr := o.keys.Key(ctx, kid)
		switch {
		case errors.Is(kerr, ErrKeysUnavailable):
			o.log.LogAttrs(ctx, slog.LevelWarn, "oauth provider keys unavailable", slog.String("method", o.s.Method))
			o.check(CheckUnavailable)
			keyFailure = Unavailable(o.label(), length, "jwks")
			return nil, kerr
		case kerr != nil:
			return nil, kerr
		}
		return key, nil
	})
	if keyFailure != nil {
		return "", keyFailure
	}
	if err != nil {
		return "", o.invalid(length, "signature")
	}

	now := o.now()
	switch {
	case !containsConstTime(o.s.Issuers, claims.Issuer):
		return "", o.invalid(length, "iss")
	case !audienceOK(claims, o.s.ClientID):
		return "", o.invalid(length, "aud")
	case claims.Expiry == nil || !claims.Expiry.Time.After(now.Add(-idTokenLeeway)) ||
		(claims.IssuedAt != nil && claims.IssuedAt.Time.After(now.Add(idTokenLeeway))):
		return "", o.invalid(length, "exp")
	}
	return claims.Subject, nil
}

func (o *OAuth) invalid(length int, check string) *Refusal {
	o.check(CheckInvalid)
	return invalidCredential(length, check)
}

// audienceOK is: the client id is among the audiences, and an authorised party, when
// present, is the client id too.
func audienceOK(c *idClaims, clientID string) bool {
	if !containsConstTime(c.Audience, clientID) {
		return false
	}
	return c.AuthorizedParty == "" || subtle.ConstantTimeCompare([]byte(c.AuthorizedParty), []byte(clientID)) == 1
}

// containsConstTime reports whether want is in list, comparing in constant time. The
// values are not secrets; the habit costs nothing and keeps every comparison of a token
// field the same shape.
func containsConstTime(list []string, want string) bool {
	found := 0
	for _, v := range list {
		found |= subtle.ConstantTimeCompare([]byte(v), []byte(want))
	}
	return found == 1
}

// userinfo presents the access token once to the provider's userinfo endpoint and reads
// the configured subject field.
func (o *OAuth) userinfo(ctx context.Context, accessToken string, length int) (string, *Refusal) {
	if accessToken == "" || len(accessToken) > maxIDTokenBytes {
		o.check(CheckInvalid)
		return "", invalidCredential(length, "access_token")
	}
	ctx, cancel := context.WithTimeout(ctx, o.s.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.s.UserinfoURL, nil)
	if err != nil {
		o.check(CheckUnavailable)
		return "", Unavailable(o.label(), length, "userinfo_request")
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := o.client.Do(req)
	if o.observer != nil {
		o.observer.ProviderRequest(o.s.Method, time.Since(start))
	}
	if err != nil {
		return "", o.transportFailure(ctx, err, length, "userinfo")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || (resp.StatusCode >= 300 && resp.StatusCode < 400):
		o.check(CheckUnavailable)
		return "", Unavailable(o.label(), length, "userinfo_status")
	case resp.StatusCode != http.StatusOK:
		o.check(CheckInvalid)
		return "", invalidCredential(length, "userinfo_status")
	}
	var doc map[string]json.RawMessage
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxOAuthResponse))
	if err := dec.Decode(&doc); err != nil {
		o.check(CheckUnavailable)
		return "", Unavailable(o.label(), length, "userinfo_body")
	}
	return subjectString(doc[o.s.SubjectField]), nil
}

// subjectString reads a JSON string or integer as the subject. Providers send numeric
// ids (Discord's are strings, others' numbers); an integer keeps its digits exactly.
func subjectString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if d.Decode(&n) == nil && !strings.ContainsAny(n.String(), ".eE-+") {
		return n.String()
	}
	return ""
}

func (o *OAuth) check(result string) {
	if o != nil && o.observer != nil {
		o.observer.ProviderCheck(o.s.Method, result)
	}
}

// redirectAllowed is the redirect_uri allow-list: an exact match against the configured
// list, or (when allowed) an RFC 8252 loopback address.
func (o *OAuth) redirectAllowed(raw string) bool {
	if raw == "" || len(raw) > maxRedirectURILen {
		return false
	}
	for _, c := range raw {
		if c < 0x21 || c > 0x7e || c == '\\' {
			return false
		}
	}
	if containsConstTime(o.s.RedirectURIs, raw) {
		return true
	}
	return o.s.AllowLoopback && IsLoopbackRedirect(raw)
}

// IsLoopbackRedirect reports http://127.0.0.1:{port}/... or http://[::1]:{port}/...,
// port 1024 to 65535, with no user info, query or fragment. "localhost" is refused: a
// hosts file can point it elsewhere (RFC 8252 §8.3).
func IsLoopbackRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.Opaque != "" || strings.Contains(raw, "#") {
		return false
	}
	host := u.Hostname()
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	port := u.Port()
	if port == "" || len(port) > 5 || (len(port) > 1 && port[0] == '0') {
		return false
	}
	n := 0
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= minLoopbackPort && n <= maxLoopbackPort
}

// isPKCEVerifier is RFC 7636's code_verifier: 43 to 128 characters of [A-Za-z0-9._~-].
func isPKCEVerifier(v string) bool {
	if len(v) < minVerifierLen || len(v) > maxVerifierLen {
		return false
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_', c == '~':
		default:
			return false
		}
	}
	return true
}

// validSubject is 1 to 255 printable ASCII characters with no whitespace. Provider
// subjects are opaque ids; anything else is refused rather than stored.
func validSubject(s string) bool {
	if s == "" || len(s) > maxSubjectLen {
		return false
	}
	for _, c := range s {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// Label is the provider's name as a player reads it ("Google").
func (o *OAuth) Label() string { return o.label() }
