package server_test

import (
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

	"github.com/otomo-live/otomo/services/matchmaker/internal/api"
	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/server"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

const (
	playerIssuer   = "https://auth.otomo.internal"
	playerAudience = "otomo:player"
	playerSubject  = "018f4a3e-1c2d-7abc-8def-0000000000a1"
)

// minted is one key set and the tokens signed with it: a valid player token, and one carrying the
// staff audience. The second stands in for a token from the other identity domain — same key, same
// issuer — so a refusal of it can only come from the audience check, which is the property that
// keeps one domain's token out of the other's routes.
type minted struct {
	player   string
	staff    string
	verifier *player.Verifier
}

func playerTokens(t *testing.T) minted {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig", "kid": "player-1",
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	if err := os.WriteFile(path, jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	verifier := player.NewFileVerifier(path, playerIssuer, playerAudience, 30*time.Second)
	verifier.Start(t.Context())
	if !verifier.Ready(t.Context()) {
		t.Fatal("the verifier did not load the key set it was given")
	}

	sign := func(audience string) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"iss": playerIssuer, "aud": audience, "sub": playerSubject,
			"exp": time.Now().Add(time.Hour).Unix(),
		})
		tok.Header["kid"] = "player-1"
		signed, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	return minted{player: sign(playerAudience), staff: sign("otomo:staff"), verifier: verifier}
}

// stubPlayerHandlers answers every player route with 204, so a status below is the guard's answer
// and never a handler's.
func stubPlayerHandlers() map[string]http.Handler {
	handlers := map[string]http.Handler{}
	for _, rt := range api.PlayerRoutes() {
		handlers[rt.Pattern()] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}
	return handlers
}

// playerServerDeps is a server with both route tables wired to stubs and a real player verifier.
// Every test in this package needs it now that the public listener has routes: a server with
// player routes and no verifier refuses to start, which is the property the guard depends on.
func playerServerDeps(t *testing.T, keys *servicekey.Keys, internal map[string]http.Handler) server.Deps {
	t.Helper()
	tokens := playerTokens(t)
	return server.Deps{
		Handlers:       internal,
		PlayerHandlers: stubPlayerHandlers(),
		Player:         tokens.verifier,
		Keys:           keys,
	}
}

// TestPublicRoutesRequireAPlayerToken is the public listener's authorisation contract: every
// player route answers 401 to no token and to a token from the other identity domain, and reaches
// its handler with a player token. Nothing about the path can move a call out of the player
// domain, and a request that is not a player is refused before any handler runs.
func TestPublicRoutesRequireAPlayerToken(t *testing.T) {
	tokens := playerTokens(t)
	keys, _ := newKeys(t)
	public, _ := startURLs(t, server.Deps{
		Handlers:       stubHandlers(),
		PlayerHandlers: stubPlayerHandlers(),
		Player:         tokens.verifier,
		Keys:           keys,
	})

	for _, rt := range api.PlayerRoutes() {
		url := public + rt.Path
		if status, code := request(t, rt.Method, url, ""); status != http.StatusUnauthorized || code != player.ReasonMissingToken {
			t.Errorf("%s with no token: status %d code %q, want 401 missing_token", rt.Pattern(), status, code)
		}
		if status, code := request(t, rt.Method, url, "Bearer "+tokens.staff); status != http.StatusUnauthorized || code != player.ReasonAudienceMismatch {
			t.Errorf("%s with a staff token: status %d code %q, want 401 aud_mismatch", rt.Pattern(), status, code)
		}
		if status, _ := request(t, rt.Method, url, "Bearer "+tokens.player); status != http.StatusNoContent {
			t.Errorf("%s with a player token: status %d, want the handler's 204", rt.Pattern(), status)
		}
	}
}

// TestPublicUnknownPathIs404WithAPlayerToken: with a token, a path nobody registered says so and
// nothing more. Without one it is a 401 like any other player path, so an unauthenticated caller
// cannot map the surface.
func TestPublicUnknownPathIs404WithAPlayerToken(t *testing.T) {
	tokens := playerTokens(t)
	keys, _ := newKeys(t)
	public, _ := startURLs(t, server.Deps{
		Handlers:       stubHandlers(),
		PlayerHandlers: stubPlayerHandlers(),
		Player:         tokens.verifier,
		Keys:           keys,
	})

	if status, code := request(t, http.MethodGet, public+"/api/player/match/ticket", "Bearer "+tokens.player); status != http.StatusNotFound || code != "not_found" {
		t.Fatalf("an unknown player path: status %d code %q, want 404 not_found", status, code)
	}
	if status, code := request(t, http.MethodGet, public+"/api/player/match/ticket", ""); status != http.StatusUnauthorized || code != player.ReasonMissingToken {
		t.Fatalf("an unknown player path with no token: status %d code %q, want 401 missing_token", status, code)
	}
}

// TestPublicRoutesRefuseToStartWithoutAVerifier: player handlers and no verifier would be a
// listener that admits everyone. It is a start-up failure instead, in the same spirit as a route
// with no handler.
func TestPublicRoutesRefuseToStartWithoutAVerifier(t *testing.T) {
	err := server.New(testConfig(), server.Deps{
		Handlers:       stubHandlers(),
		PlayerHandlers: stubPlayerHandlers(),
	}).Run(t.Context())
	if err == nil {
		t.Fatal("a server with player routes and no verifier started")
	}
}

// TestPublicHandlerWithoutARouteIsRefused: the two tables must agree in both directions, so a
// handler nobody can reach is a start that stops rather than dead code.
func TestPublicHandlerWithoutARouteIsRefused(t *testing.T) {
	tokens := playerTokens(t)
	handlers := stubPlayerHandlers()
	handlers[http.MethodPut+" "+api.PlayerMatchPath] = http.NotFoundHandler()

	err := server.New(testConfig(), server.Deps{
		Handlers:       stubHandlers(),
		PlayerHandlers: handlers,
		Player:         tokens.verifier,
	}).Run(t.Context())
	if err == nil {
		t.Fatal("a server with a player handler that has no route started")
	}
}
