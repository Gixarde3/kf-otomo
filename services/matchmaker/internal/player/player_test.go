package player

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testIssuer   = "https://auth.otomo.internal"
	testAudience = "otomo:player"
	testKid      = "player-1"
	testPlayer   = "018f4a3e-1c2d-7abc-8def-00000000a001"
)

// keypair is one Ed25519 key with the JWKS document that publishes it, as Auth's export writes
// it (01-auth §5.2).
type keypair struct {
	priv ed25519.PrivateKey
	jwks []byte
}

func newKeypair(t *testing.T) keypair {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": testKid,
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return keypair{priv: priv, jwks: raw}
}

// sign mints a token with the given claims, expiring in an hour unless exp is given.
func (k keypair) sign(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = testKid
	signed, err := token.SignedString(k.priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func claimsWith(extra map[string]any) jwt.MapClaims {
	claims := jwt.MapClaims{
		"iss": testIssuer,
		"aud": testAudience,
		"sub": testPlayer,
	}
	for k, v := range extra {
		claims[k] = v
	}
	return claims
}

// writeJWKS writes the key set where the verifier reads it, as Auth's export would.
func writeJWKS(t *testing.T, k keypair) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	if err := os.WriteFile(path, k.jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newVerifier(t *testing.T) (*Verifier, keypair) {
	t.Helper()
	k := newKeypair(t)
	v := NewFileVerifier(writeJWKS(t, k), testIssuer, testAudience, 30*time.Second)
	v.file.reload(t.Context())
	if !v.Ready(t.Context()) {
		t.Fatal("the verifier did not load the key set it was given")
	}
	return v, k
}

func TestVerifyAcceptsAPlayerToken(t *testing.T) {
	v, k := newVerifier(t)
	id, reason := v.Verify(t.Context(), k.sign(t, claimsWith(nil)))
	if reason != "" {
		t.Fatalf("reason = %q, want the token accepted", reason)
	}
	if id.Subject != testPlayer {
		t.Fatalf("subject = %q, want %q", id.Subject, testPlayer)
	}
	if id.PlayerUUID().String() != testPlayer {
		t.Fatalf("PlayerUUID = %s", id.PlayerUUID())
	}
}

// TestVerifyIgnoresRoles: a player token carries no roles, and one that claims them is not
// granted anything by them — the package never even reads the field.
func TestVerifyIgnoresRoles(t *testing.T) {
	v, k := newVerifier(t)
	id, reason := v.Verify(t.Context(), k.sign(t, claimsWith(map[string]any{
		"roles": []string{"admin"},
	})))
	if reason != "" {
		t.Fatalf("reason = %q, want the token accepted", reason)
	}
	if id.Subject != testPlayer {
		t.Fatalf("subject = %q", id.Subject)
	}
}

func TestVerifyRefusesTokensThatAreNotPlayers(t *testing.T) {
	v, k := newVerifier(t)
	other := newKeypair(t)

	cases := map[string]struct {
		token string
		want  string
	}{
		"no token":           {"", ReasonMissingToken},
		"wrong audience":     {k.sign(t, claimsWith(map[string]any{"aud": "otomo:staff"})), ReasonAudienceMismatch},
		"wrong issuer":       {k.sign(t, claimsWith(map[string]any{"iss": "https://admin-auth.otomo.internal"})), ReasonIssuerMismatch},
		"expired":            {k.sign(t, claimsWith(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})), ReasonExpired},
		"another key":        {other.sign(t, claimsWith(nil)), ReasonInvalidSignature},
		"subject not a uuid": {k.sign(t, claimsWith(map[string]any{"sub": "player-7"})), ReasonInvalidToken},
		"no subject":         {k.sign(t, claimsWith(map[string]any{"sub": ""})), ReasonInvalidToken},
		"not a token at all": {"Bearer nothing", ReasonInvalidToken},
	}
	for name, c := range cases {
		id, reason := v.Verify(t.Context(), c.token)
		if reason != c.want {
			t.Errorf("%s: reason = %q, want %q", name, reason, c.want)
			continue
		}
		if id != nil {
			t.Errorf("%s: an accepted identity came back with a refusal", name)
		}
	}
}

// TestVerifyRefusesAnAlgorithmSubstitution: a token whose header says HS256 must not be verified
// with an Ed25519 public key as an HMAC secret. The pinned algorithm list is what stops it.
func TestVerifyRefusesAnAlgorithmSubstitution(t *testing.T) {
	v, k := newVerifier(t)
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claimsWith(nil))
	token.Header["kid"] = testKid
	signed, err := token.SignedString([]byte(k.priv))
	if err != nil {
		t.Fatal(err)
	}
	if _, reason := v.Verify(t.Context(), signed); reason != ReasonInvalidSignature {
		t.Fatalf("reason = %q, want %q", reason, ReasonInvalidSignature)
	}
}

// TestVerifyBeforeTheKeySetLoadsRefusesEveryone: a service that has not read a key yet admits
// nobody. This is the direction the mistake has to fail in.
func TestVerifyBeforeTheKeySetLoadsRefusesEveryone(t *testing.T) {
	k := newKeypair(t)
	v := NewFileVerifier(filepath.Join(t.TempDir(), "absent.json"), testIssuer, testAudience, 0)
	if v.Ready(t.Context()) {
		t.Fatal("a verifier that has read no key set reported ready")
	}
	if _, reason := v.Verify(t.Context(), k.sign(t, claimsWith(nil))); reason != ReasonInvalidToken {
		t.Fatalf("reason = %q, want %q", reason, ReasonInvalidToken)
	}
}

// TestReloadPicksUpARotatedFile: the file appears after start, and the verifier admits the token
// signed by the key it now holds — the file is re-read when its state changes, which is what
// makes a key rotation a reload rather than a restart.
func TestReloadPicksUpARotatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "player_jwks.json")
	v := NewFileVerifier(path, testIssuer, testAudience, 0)
	v.file.reload(t.Context())

	old := newKeypair(t)
	fresh := newKeypair(t)
	if err := os.WriteFile(path, fresh.jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	if !v.file.reload(t.Context()) {
		t.Fatal("reload did not install the new key set")
	}
	if _, reason := v.Verify(t.Context(), fresh.sign(t, claimsWith(nil))); reason != "" {
		t.Fatalf("the rotated key was refused: %q", reason)
	}
	if _, reason := v.Verify(t.Context(), old.sign(t, claimsWith(nil))); reason != ReasonInvalidSignature {
		t.Fatalf("the retired key was accepted: %q", reason)
	}
}
