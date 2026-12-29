package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// writeServiceKeys writes one service key per name into dir, as deploy/scripts/generate-secrets.sh
// does: 32 random bytes, base64url without padding, one line. An existing key is kept.
func writeServiceKeys(dir string, names []string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, n := range names {
		path := filepath.Join(dir, n+".key")
		if _, err := os.Stat(path); err == nil {
			continue
		}
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(b)+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writeStaffKey writes the staff identity stand-in: an Ed25519 private key (PKCS#8 PEM) and
// the JWKS document that publishes its public half. The staff domain is not part of the player
// protocol; it exists so the runner can publish content and read operator state the way an
// operator would, without running the admin identity service.
func writeStaffKey(pemPath, jwksPath string) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return err
	}
	doc := map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": staffKid(pub), "x": base64.RawURLEncoding.EncodeToString(pub),
		"alg": "EdDSA", "use": "sig",
	}}}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(jwksPath, raw, 0o644)
}

// staffKid is the RFC 7638 thumbprint of an Ed25519 public key.
func staffKid(pub ed25519.PublicKey) string {
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + base64.RawURLEncoding.EncodeToString(pub) + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// readStaffKey loads the PEM writeStaffKey wrote.
func readStaffKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an Ed25519 key", path)
	}
	return priv, nil
}

// mintStaffToken signs a short-lived staff token with the given roles.
func mintStaffToken(priv ed25519.PrivateKey, issuer, audience string, roles ...string) (string, error) {
	pub := priv.Public().(ed25519.PublicKey)
	now := time.Now().Unix()
	header := map[string]string{"alg": "EdDSA", "kid": staffKid(pub), "typ": "JWT"}
	claims := map[string]any{
		"iss": issuer, "aud": []string{audience}, "sub": "conformance-runner", "name": "conformance runner",
		"roles": roles, "iat": now, "nbf": now - 5, "exp": now + 600,
	}
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sig := ed25519.Sign(priv, []byte(signing))
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// jwtClaims decodes a JWT's payload without verifying it: the runner reads the subject of a
// player token the adapter reports, and checks the token against the stack by using it.
func jwtClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a compact JWS")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}
	return claims, nil
}
