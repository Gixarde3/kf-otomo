package server_test

// Review test (2026-10-28): the staff boundary through the real listener, with both identity
// domains configured, distinct key pairs, and genuine D4 service keys.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/config"
	"github.com/otomo-live/otomo/services/economy/internal/server"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

func reviewJWKS(t *testing.T, dir, name string, pub ed25519.PublicKey) string {
	t.Helper()
	doc, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func reviewToken(t *testing.T, key ed25519.PrivateKey, iss, aud string, roles []string) string {
	t.Helper()
	c := jwt.MapClaims{"iss": iss, "aud": []string{aud}, "sub": playerID,
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix()}
	if roles != nil {
		c["roles"] = roles
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = testKid
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReviewStaffBoundaryEndToEnd(t *testing.T) {
	dir := t.TempDir()
	ppub, ppriv, _ := ed25519.GenerateKey(rand.Reader)
	spub, spriv, _ := ed25519.GenerateKey(rand.Reader)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	player := auth.NewPlayerFileVerifier(reviewJWKS(t, dir, "p.json", ppub), playerIssuer, playerAudience, 30*time.Second)
	staff := auth.NewStaffFileVerifier(reviewJWKS(t, dir, "s.json", spub), staffIssuer, staffAudience, 30*time.Second)
	player.Start(ctx)
	staff.Start(ctx)
	if !player.Ready(ctx) || !staff.Ready(ctx) {
		t.Fatal("verifiers not ready")
	}

	paths, texts := map[servicekey.Role]string{}, map[servicekey.Role]string{}
	for _, role := range servicekey.Roles {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		texts[role] = base64.RawURLEncoding.EncodeToString(b)
		paths[role] = filepath.Join(dir, string(role)+".key")
		_ = os.WriteFile(paths[role], []byte(texts[role]), 0o600)
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}

	handlers := map[string]http.Handler{}
	for _, rt := range api.Routes() {
		handlers[rt.Pattern()] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	srv := server.New(config.Config{ListenAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0",
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, ShutdownTimeout: 5 * time.Second},
		server.Deps{Handlers: handlers, Verifier: player, StaffVerifier: staff, Keys: keys, Version: "t"})
	go func() { _ = srv.Run(ctx) }()
	<-srv.Started()
	public := "http://" + srv.PublicAddr().String()

	creds := map[string]string{
		"none":                      "",
		"player token":              "Bearer " + reviewToken(t, ppriv, playerIssuer, playerAudience, nil),
		"player token roles=admin":  "Bearer " + reviewToken(t, ppriv, playerIssuer, playerAudience, []string{"admin"}),
		"player key, staff iss/aud": "Bearer " + reviewToken(t, ppriv, staffIssuer, staffAudience, []string{"admin"}),
		"gameserver service key":    "Bearer " + texts[servicekey.RoleGameServer],
		"matchmaker service key":    "Bearer " + texts[servicekey.RoleMatchmaker],
		"staff viewer":              "Bearer " + reviewToken(t, spriv, staffIssuer, staffAudience, []string{"viewer"}),
		"staff live_ops":            "Bearer " + reviewToken(t, spriv, staffIssuer, staffAudience, []string{"live_ops"}),
		"staff, no roles":           "Bearer " + reviewToken(t, spriv, staffIssuer, staffAudience, nil),
	}
	routes := []struct{ method, path string }{
		{"GET", "/api/admin/economy/players/" + playerID},
		{"GET", "/api/admin/economy/players/" + playerID + "/ledger"},
		{"GET", "/api/admin/economy/players/" + playerID + "/entitlements"},
		{"GET", "/api/admin/economy/reconciliation"},
		{"POST", "/api/admin/economy/grants"},
		{"GET", "/api/player/economy/wallet"},
	}
	order := []string{"none", "player token", "player token roles=admin", "player key, staff iss/aud",
		"gameserver service key", "matchmaker service key", "staff, no roles", "staff viewer", "staff live_ops"}
	for _, rt := range routes {
		line := rt.method + " " + rt.path[len("/api/"):]
		for _, name := range order {
			status, _ := do(t, rt.method, public+rt.path, creds[name])
			line += "\n      " + name + ": " + http.StatusText(status)
			allowed := status == http.StatusNoContent
			isStaff := name == "staff viewer" || name == "staff live_ops"
			isAdmin := rt.path[:len("/api/admin")] == "/api/admin"
			switch {
			case isAdmin && allowed && !isStaff:
				t.Errorf("%s reached %s %s", name, rt.method, rt.path)
			case isAdmin && rt.method == "POST" && allowed && name != "staff live_ops":
				t.Errorf("%s reached the staff grant", name)
			case !isAdmin && allowed && name != "player token" && name != "player token roles=admin":
				t.Errorf("%s reached the player route", name)
			}
		}
		t.Log(line)
	}
}
