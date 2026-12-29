package authn

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"gateway/gateway/internal/router"
)

// fileKey is a key published only through a JWKS file, never over HTTP.
type fileKey struct {
	kid  string
	priv ed25519.PrivateKey
}

func writeKeyFile(t *testing.T, path, kid string) fileKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": kid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return fileKey{kid: kid, priv: priv}
}

func (k fileKey) sign(t *testing.T, claims Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = k.kid
	s, err := tok.SignedString(k.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// callPlayerRoute runs one request with token through the player-domain middleware
// and returns the status.
func callPlayerRoute(t *testing.T, reg *Registry, token string) int {
	t.Helper()
	route := router.Route{Method: http.MethodGet, Pattern: "/api/player/session/", Group: router.GroupPlayer}
	h := RequireGroup(reg, standardIssuers(router.GroupPlayer), 30*time.Second)(route,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	r := httptest.NewRequest(http.MethodGet, "/api/player/session/me", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// TestPlayerDomainTrustsTheFileAndNeverFetchesTheURL is 01-auth R1 and the
// file-wins rule: with both set, keys come from the file only, and a key served at
// the URL (what a container answering as auth:8080 would publish) is never trusted.
func TestPlayerDomainTrustsTheFileAndNeverFetchesTheURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	exported := writeKeyFile(t, path, "auth-1")
	impostor := newTestJWKS(t, "auth-1")

	reg := NewRegistryFromSources(map[router.Group]Source{
		router.GroupPlayer: {File: path, URL: impostor.url()},
	})
	reg.Start(t.Context())
	waitReady(t, reg, true)

	if got := callPlayerRoute(t, reg, exported.sign(t, validPlayerClaims())); got != http.StatusOK {
		t.Errorf("a token signed by the exported key = %d, want 200", got)
	}
	if got := callPlayerRoute(t, reg, impostor.sign(t, validPlayerClaims())); got != http.StatusUnauthorized {
		t.Errorf("a token signed by the key served at the URL = %d, want 401", got)
	}
	if n := impostor.fetchCount(); n != 0 {
		t.Errorf("the URL was fetched %d times; with a file configured it must never be", n)
	}
}

// TestNoLoadedFileRejectsEveryPlayerTokenAndReadinessNamesThePath is 01-auth R1's
// NOT OK case: a missing file is not a reason to fall back to the URL.
func TestNoLoadedFileRejectsEveryPlayerTokenAndReadinessNamesThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	fallback := newTestJWKS(t, "auth-1")
	reg := NewRegistryFromSources(map[router.Group]Source{
		router.GroupPlayer: {File: path, URL: fallback.url()},
	})
	reg.Start(t.Context())

	if reg.Ready(t.Context()) {
		t.Fatal("ready with no file loaded")
	}
	if got := callPlayerRoute(t, reg, fallback.sign(t, validPlayerClaims())); got != http.StatusUnauthorized {
		t.Errorf("a token = %d with no file loaded, want 401", got)
	}
	if msg := reg.NotReady(t.Context()); !strings.Contains(msg, path) {
		t.Errorf("NotReady = %q, want it to name %s", msg, path)
	}
	if fallback.fetchCount() != 0 {
		t.Error("a missing file made the registry fall back to the URL")
	}

	writeKeyFile(t, path, "auth-1")
	// The 30 s re-stat would pick this up; the test does not wait for it.
	reg.sources[router.GroupPlayer].file.Reload(t.Context())
	if !reg.Ready(t.Context()) || reg.NotReady(t.Context()) != "" {
		t.Errorf("after the file appeared: ready %v, NotReady %q", reg.Ready(t.Context()), reg.NotReady(t.Context()))
	}
}

// TestStaffDomainStillFetchesItsURL: staff verification is unchanged by the player
// file source.
func TestStaffDomainStillFetchesItsURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	writeKeyFile(t, path, "auth-1")
	staff := newTestJWKS(t, "staff-1")
	reg := NewRegistryFromSources(map[router.Group]Source{
		router.GroupPlayer: {File: path},
		router.GroupStaff:  {URL: staff.url()},
	})
	reg.Start(t.Context())
	waitReady(t, reg, true)
	if staff.fetchCount() == 0 {
		t.Error("the staff JWKS was never fetched")
	}
}
