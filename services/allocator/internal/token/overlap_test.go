package token_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/token"
)

// TestJWKSPublishesTheOverlapKey is the rotation contract: while two keys are published, a
// ticket signed by either verifies against the one document, and each key is listed once.
func TestJWKSPublishesTheOverlapKey(t *testing.T) {
	signingPub, signingPriv := mustKey(t)
	overlapPub, overlapPriv := mustKey(t)

	doc := token.JWKS(signingPub, overlapPub, signingPub)
	var set token.JWKSet
	if err := json.Unmarshal(doc, &set); err != nil {
		t.Fatalf("unmarshal JWKS: %v", err)
	}
	if len(set.Keys) != 2 {
		t.Fatalf("len(keys) = %d, want 2 (a repeated key is listed once)", len(set.Keys))
	}
	if set.Keys[0].Kid != token.Thumbprint(signingPub) || set.Keys[1].Kid != token.Thumbprint(overlapPub) {
		t.Errorf("kids = %q, %q; want the signing key first, then the overlap key", set.Keys[0].Kid, set.Keys[1].Kid)
	}
	if !bytes.Equal(token.JWKS(signingPub), token.JWKS(signingPub, signingPub)) {
		t.Error("a single key passed twice changes the document")
	}

	// A verifier built from the published document, the way the proxy builds one.
	published := make(map[string]ed25519.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			t.Fatalf("x of %s is not base64url: %v", k.Kid, err)
		}
		published[k.Kid] = ed25519.PublicKey(x)
	}
	verifier := token.NewVerifier(published, "iss", "aud", time.Second, nil)
	for name, priv := range map[string]ed25519.PrivateKey{"signing": signingPriv, "overlap": overlapPriv} {
		ticket, _, err := token.NewIssuer(priv, "iss", "aud", time.Minute, nil).Issue("player", "alloc", "server", token.Bind{})
		if err != nil {
			t.Fatalf("Issue with the %s key: %v", name, err)
		}
		if _, err := verifier.Verify(ticket); err != nil {
			t.Errorf("a ticket signed with the %s key does not verify: %v", name, err)
		}
	}

	// Once the overlap ends, the retired key's tickets are refused.
	alone := token.NewVerifier(map[string]ed25519.PublicKey{token.Thumbprint(signingPub): signingPub}, "iss", "aud", time.Second, nil)
	ticket, _, err := token.NewIssuer(overlapPriv, "iss", "aud", time.Minute, nil).Issue("player", "alloc", "server", token.Bind{})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := alone.Verify(ticket); err == nil {
		t.Error("a ticket signed with a key no longer published verifies")
	}
}
