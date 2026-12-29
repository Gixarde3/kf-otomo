package jwksfile_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/jwksfile"
)

type testKey struct {
	kid  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newKey(t *testing.T, kid string) testKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{kid: kid, pub: pub, priv: priv}
}

func (k testKey) jwk() map[string]any {
	return map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": k.kid,
		"x": base64.RawURLEncoding.EncodeToString(k.pub), "use": "sig", "alg": "EdDSA"}
}

func (k testKey) sign(t *testing.T) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.RegisteredClaims{
		Issuer: "https://auth.otomo.internal", Audience: jwt.ClaimStrings{"otomo:player"},
		Subject: "3f0c1a52-0f7e-4b6a-9a2e-5b8f0f0b8f21", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	})
	tok.Header["kid"] = k.kid
	s, err := tok.SignedString(k.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeSet(t *testing.T, path string, keys ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, path, raw)
}

// writeRaw replaces the file and moves its modification time on, so a reload sees a
// change even on a filesystem with coarse timestamps.
func writeRaw(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	bump := time.Now().Add(time.Duration(len(raw)) * time.Second)
	if err := os.Chtimes(path, bump, bump); err != nil {
		t.Fatal(err)
	}
}

// verify parses tok with the gateway's player-domain options against the loader.
func verify(l *jwksfile.Loader, tok string) error {
	kf := l.Keyfunc()
	if kf == nil {
		return errors.New("no key set loaded")
	}
	_, err := jwt.Parse(tok, kf.KeyfuncCtx(context.Background()),
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer("https://auth.otomo.internal"),
		jwt.WithAudience("otomo:player"),
		jwt.WithExpirationRequired(),
	)
	return err
}

type logCapture struct{ buf bytes.Buffer }

func (c *logCapture) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(&c.buf, nil))
}

func (c *logCapture) warnings() int { return strings.Count(c.buf.String(), `"level":"WARN"`) }

func TestALoaderThatNeverLoadedRejectsEveryToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	var logs logCapture
	l := jwksfile.New(path, time.Hour, logs.logger())
	l.Reload(context.Background())
	if l.Ready() || l.Keyfunc() != nil {
		t.Fatal("a loader with no file reports ready")
	}
	if err := verify(l, newKey(t, "k").sign(t)); err == nil {
		t.Error("a token verified with no key set loaded")
	}
	if logs.warnings() != 1 || !strings.Contains(logs.buf.String(), "every token on this domain is rejected") {
		t.Errorf("want one warning saying tokens are rejected, got:\n%s", logs.buf.String())
	}
}

func TestAKeyFromTheFileVerifiesAndAForgedKeyDoesNot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	good, forged := newKey(t, "auth-1"), newKey(t, "auth-1")
	writeSet(t, path, good.jwk())
	l := jwksfile.New(path, time.Hour, nil)
	if !l.Reload(context.Background()) || !l.Ready() {
		t.Fatal("the file did not load")
	}
	if err := verify(l, good.sign(t)); err != nil {
		t.Errorf("a token signed by the file's key was refused: %v", err)
	}
	// 01-auth §10, forged key: same kid, another private key. The verifier never
	// learns the forged key, so its token fails the signature check.
	if err := verify(l, forged.sign(t)); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("a forged token = %v, want a signature failure", err)
	}
	if err := verify(l, newKey(t, "unknown-kid").sign(t)); !errors.Is(err, jwt.ErrTokenUnverifiable) {
		t.Errorf("a token with an unknown kid = %v, want unverifiable", err)
	}
}

// TestKeysThatAreNotOKPEdDSAAreIgnoredAndLoggedOncePerReload is 01-auth R2.
func TestKeysThatAreNotOKPEdDSAAreIgnoredAndLoggedOncePerReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	good := newKey(t, "auth-1")
	rsa := map[string]any{"kty": "RSA", "kid": "rsa-1", "alg": "RS256", "n": "AQAB", "e": "AQAB"}
	wrongAlg := good.jwk()
	wrongAlg["kid"], wrongAlg["alg"] = "es-1", "ES256"
	writeSet(t, path, good.jwk(), rsa, wrongAlg)

	var logs logCapture
	l := jwksfile.New(path, time.Hour, logs.logger())
	l.Reload(context.Background())
	if err := verify(l, good.sign(t)); err != nil {
		t.Fatalf("the EdDSA key does not verify: %v", err)
	}
	if _, err := l.Keyfunc().Storage().KeyRead(context.Background(), "rsa-1"); err == nil {
		t.Error("the RSA key entered the key set")
	}
	if _, err := l.Keyfunc().Storage().KeyRead(context.Background(), "es-1"); err == nil {
		t.Error("a key with alg ES256 entered the key set")
	}
	out := logs.buf.String()
	if strings.Count(out, "ignoring keys") != 1 || !strings.Contains(out, "rsa-1 (RSA/RS256)") || !strings.Contains(out, "es-1 (OKP/ES256)") {
		t.Errorf("want one line naming both ignored keys, got:\n%s", out)
	}
	l.Reload(context.Background()) // unchanged file: no reload, no second line
	if strings.Count(logs.buf.String(), "ignoring keys") != 1 {
		t.Error("an unchanged file logged the ignored keys again")
	}
}

func TestAFileWithOnlyForeignKeysIsNotLoaded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	writeSet(t, path, map[string]any{"kty": "RSA", "kid": "rsa-1", "alg": "RS256", "n": "AQAB", "e": "AQAB"})
	l := jwksfile.New(path, time.Hour, nil)
	l.Reload(context.Background())
	if l.Ready() {
		t.Error("a file with no EdDSA key made the loader ready")
	}
}

// TestMissingOrBrokenFileKeepsTheLastGoodSet is 01-auth R3 and §13 item 17.
func TestMissingOrBrokenFileKeepsTheLastGoodSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	key := newKey(t, "auth-1")
	writeSet(t, path, key.jwk())
	var logs logCapture
	l := jwksfile.New(path, time.Hour, logs.logger())
	l.Reload(context.Background())
	tok := key.sign(t)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		l.Reload(context.Background())
	}
	if err := verify(l, tok); err != nil || !l.Ready() {
		t.Fatalf("after the file was deleted: ready %v, verify %v; want the last good set", l.Ready(), err)
	}
	if got := logs.warnings(); got != 1 {
		t.Errorf("a deleted file logged %d warnings over three checks, want one", got)
	}

	writeRaw(t, path, []byte(`{"keys":[`))
	l.Reload(context.Background())
	if err := verify(l, tok); err != nil {
		t.Errorf("after the file became unparseable: %v; want the last good set", err)
	}
	if got := logs.warnings(); got != 2 {
		t.Errorf("an unparseable file logged %d warnings in all, want 2", got)
	}
}

// TestARotatedFileIsPickedUpAndARemovedKeyDies covers reload on change and 01-auth
// §10's stale-key row: once a kid leaves the file, its tokens stop verifying.
func TestARotatedFileIsPickedUpAndARemovedKeyDies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	old, next := newKey(t, "auth-1"), newKey(t, "auth-2")
	writeSet(t, path, old.jwk())
	l := jwksfile.New(path, time.Hour, nil)
	l.Reload(context.Background())
	if l.Reload(context.Background()) {
		t.Error("an unchanged file was reloaded")
	}

	writeSet(t, path, old.jwk(), next.jwk())
	if !l.Reload(context.Background()) {
		t.Fatal("a changed file was not reloaded")
	}
	if verify(l, old.sign(t)) != nil || verify(l, next.sign(t)) != nil {
		t.Fatal("during the rotation both keys must verify")
	}

	writeSet(t, path, next.jwk())
	l.Reload(context.Background())
	if err := verify(l, old.sign(t)); err == nil {
		t.Error("a token signed by the retired key still verifies")
	}
	if err := verify(l, next.sign(t)); err != nil {
		t.Errorf("the current key stopped verifying: %v", err)
	}
}

func TestStartLoadsAtOnceAndPollsForAFileThatAppearsLater(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	l := jwksfile.New(path, 20*time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.Start(ctx)
	if l.Ready() {
		t.Fatal("ready before the file exists")
	}
	key := newKey(t, "auth-1")
	writeSet(t, path, key.jwk())
	deadline := time.Now().Add(5 * time.Second)
	for !l.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("the loader never picked up the file")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := verify(l, key.sign(t)); err != nil {
		t.Errorf("verify: %v", err)
	}
}
