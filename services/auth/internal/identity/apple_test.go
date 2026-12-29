package identity_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
)

const (
	aBundle   = "com.example.game"
	aServices = "com.example.game.web"
	aSub      = "001234.0123456789abcdef0123456789abcdef.0789"
	aNonce    = "raw-nonce-generated-by-the-game-0123456789"
)

func hashedNonce(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

type appleRig struct {
	idp  *fakeIdP
	a    *identity.Apple
	obs  *recordingObserver
	key  rsaTestKey
	logs *bytes.Buffer
}

// newAppleRig points the Apple provider at a fake key set; nothing reaches the network.
func newAppleRig(t *testing.T, requireNonce bool) *appleRig {
	t.Helper()
	key := newTestKey(t, "apple-k1")
	idp := &fakeIdP{jwksKeys: []rsaTestKey{key}}
	srv := httptest.NewServer(idp)
	t.Cleanup(srv.Close)
	logs := &bytes.Buffer{}
	a := identity.NewApple(identity.AppleSettings{
		ClientIDs: []string{aBundle, aServices}, JWKSURL: srv.URL + "/certs",
		Timeout: 2 * time.Second, RequireNonce: requireNonce,
	}, nil, slog.New(slog.NewTextHandler(logs, nil)))
	obs := &recordingObserver{}
	a.SetObserver(obs)
	clk := &clock{t: epoch}
	identity.SetAppleClock(a, clk.now)
	return &appleRig{idp: idp, a: a, obs: obs, key: key, logs: logs}
}

func appleTokenClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss": "https://appleid.apple.com", "aud": aBundle, "sub": aSub,
		"iat": epoch.Add(-time.Minute).Unix(), "exp": epoch.Add(9 * time.Minute).Unix(),
		"nonce": hashedNonce(aNonce), "email": "relay@privaterelay.example", "nonce_supported": true,
	}
}

func appleBody(token, nonce string) json.RawMessage {
	m := map[string]string{"identity_token": token}
	if nonce != "" {
		m["nonce"] = nonce
	}
	b, _ := json.Marshal(m)
	return b
}

func wantRefusal(t *testing.T, err error, status int, code, check string) {
	t.Helper()
	var ref *identity.Refusal
	if !errors.As(err, &ref) {
		t.Fatalf("got %v, want a refusal %d %s/%s", err, status, code, check)
	}
	if ref.Status != status || ref.Code != code || ref.Check != check {
		t.Fatalf("refusal = %d %s/%s, want %d %s/%s", ref.Status, ref.Code, ref.Check, status, code, check)
	}
}

// A valid identity token for either configured client id signs in as ("apple", sub), with a
// single-use record of the token's hash until its expiry. The email is never read, and the
// key set is fetched once and cached.
func TestApple_SignsInWithAValidTokenForEitherClientID(t *testing.T) {
	r := newAppleRig(t, true)
	for _, aud := range []string{aBundle, aServices} {
		c := appleTokenClaims()
		c["aud"] = aud
		tok := signRS256(t, r.key, c, nil)
		sub, err := r.a.Authenticate(context.Background(), appleBody(tok, aNonce))
		if err != nil {
			t.Fatalf("aud %s: %v", aud, err)
		}
		sum := sha256.Sum256([]byte(tok))
		if sub.Method != "apple" || sub.ExternalID != aSub || sub.DisplayHint != "0789" || sub.SingleUse == nil ||
			sub.SingleUse.Method != "apple" || !bytes.Equal(sub.SingleUse.Hash, sum[:]) ||
			!sub.SingleUse.ExpiresAt.After(epoch.Add(9*time.Minute)) {
			t.Errorf("aud %s: subject = %+v", aud, sub)
		}
	}
	if strings.Contains(r.logs.String(), aSub) || strings.Contains(r.logs.String(), "privaterelay") {
		t.Errorf("the logs carry the subject or the email: %s", r.logs.String())
	}
	if got := r.idp.jwksFetches.Load(); got != 1 {
		t.Errorf("key set fetched %d times for two sign-ins, want 1 (cached)", got)
	}
	if got := r.obs.checks; len(got) != 2 || got[0] != "apple:ok" {
		t.Errorf("checks = %v", got)
	}
}

// Every check refuses with its own name: issuer, audience, expiry, issued in the future,
// nonce (wrong, the raw value instead of its hash, or absent from the token), a missing
// subject, a signature by another key, and an algorithm other than RS256.
func TestApple_RefusesEachBadClaim(t *testing.T) {
	r := newAppleRig(t, true)
	other := newTestKey(t, "apple-k1") // same kid, different key: the signature fails
	cases := map[string]struct {
		mutate func(jwt.MapClaims)
		key    *rsaTestKey
		nonce  string
		check  string
	}{
		"issuer":         {mutate: func(c jwt.MapClaims) { c["iss"] = "https://accounts.google.com" }, check: "iss"},
		"audience":       {mutate: func(c jwt.MapClaims) { c["aud"] = "com.someone.else" }, check: "aud"},
		"expired":        {mutate: func(c jwt.MapClaims) { c["exp"] = epoch.Add(-5 * time.Minute).Unix() }, check: "exp"},
		"issued later":   {mutate: func(c jwt.MapClaims) { c["iat"] = epoch.Add(10 * time.Minute).Unix() }, check: "exp"},
		"wrong nonce":    {nonce: "a-different-raw-nonce", check: "nonce"},
		"raw nonce":      {mutate: func(c jwt.MapClaims) { c["nonce"] = aNonce }, check: "nonce"},
		"no token nonce": {mutate: func(c jwt.MapClaims) { delete(c, "nonce") }, check: "nonce"},
		"no subject":     {mutate: func(c jwt.MapClaims) { delete(c, "sub") }, check: "sub"},
		"signature":      {key: &other, check: "signature"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := appleTokenClaims()
			if tc.mutate != nil {
				tc.mutate(c)
			}
			k := r.key
			if tc.key != nil {
				k = *tc.key
			}
			nonce := aNonce
			if tc.nonce != "" {
				nonce = tc.nonce
			}
			_, err := r.a.Authenticate(context.Background(), appleBody(signRS256(t, k, c, nil), nonce))
			wantRefusal(t, err, http.StatusUnauthorized, "invalid_credential", tc.check)
		})
	}

	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, appleTokenClaims())
	hs.Header["kid"] = "apple-k1"
	raw, _ := hs.SignedString([]byte("a shared secret is not Apple's key"))
	_, err := r.a.Authenticate(context.Background(), appleBody(raw, aNonce))
	wantRefusal(t, err, http.StatusUnauthorized, "invalid_credential", "alg")
}

// With the nonce required (the default), a body without one is malformed; with it off, a
// body without one is accepted, but one that sends a nonce must still match.
func TestApple_NonceRequirement(t *testing.T) {
	r := newAppleRig(t, true)
	tok := signRS256(t, r.key, appleTokenClaims(), nil)
	if _, err := r.a.Authenticate(context.Background(), appleBody(tok, "")); !errors.Is(err, identity.ErrMalformed) {
		t.Errorf("no nonce with the nonce required = %v, want malformed", err)
	}

	loose := newAppleRig(t, false)
	c := appleTokenClaims()
	delete(c, "nonce")
	if _, err := loose.a.Authenticate(context.Background(), appleBody(signRS256(t, loose.key, c, nil), "")); err != nil {
		t.Errorf("no nonce with the nonce optional = %v, want a sign-in", err)
	}
	_, err := loose.a.Authenticate(context.Background(), appleBody(signRS256(t, loose.key, appleTokenClaims(), nil), "not-the-nonce"))
	wantRefusal(t, err, http.StatusUnauthorized, "invalid_credential", "nonce")
}

// Off by default: no client id is 503 provider_not_configured before anything is read or
// fetched. A key set that cannot be fetched is 503 provider_unavailable, the server's fault.
// A body of the wrong shape is malformed.
func TestApple_NotConfiguredUnavailableAndMalformed(t *testing.T) {
	off := identity.NewApple(identity.AppleSettings{}, nil, nil)
	_, err := off.Authenticate(context.Background(), appleBody("x.y.z", aNonce))
	wantRefusal(t, err, http.StatusServiceUnavailable, "provider_not_configured", "not_configured")
	var nilApple *identity.Apple
	if nilApple.Configured() {
		t.Error("a nil provider reports configured")
	}

	r := newAppleRig(t, true)
	r.idp.jwksStatus = http.StatusInternalServerError
	_, err = r.a.Authenticate(context.Background(), appleBody(signRS256(t, r.key, appleTokenClaims(), nil), aNonce))
	wantRefusal(t, err, http.StatusServiceUnavailable, "provider_unavailable", "jwks")

	for _, body := range []string{`{}`, `{"identity_token": ""}`, `not json`, `{"identity_token": "` + strings.Repeat("a", 17<<10) + `"}`} {
		if _, err := r.a.Authenticate(context.Background(), json.RawMessage(body)); !errors.Is(err, identity.ErrMalformed) {
			t.Errorf("body %.40q = %v, want malformed", body, err)
		}
	}
}
