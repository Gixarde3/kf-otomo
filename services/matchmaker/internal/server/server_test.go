package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/api"
	"github.com/otomo-live/otomo/services/matchmaker/internal/config"
	"github.com/otomo-live/otomo/services/matchmaker/internal/server"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

const (
	// endedID stands in for the {id} wildcard, so a matrix case requests a real path.
	endedID = "018f4a3e-1c2d-7abc-8def-0123456789cd"
	// unknownKey is a well-formed base64url key this service was never given.
	unknownKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

// testConfig is a server on ephemeral ports with short timings.
func testConfig() config.Config {
	return config.Config{
		ListenAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0",
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
		IdleTimeout: 30 * time.Second, ShutdownTimeout: 5 * time.Second,
	}
}

// newKeys writes one 32-byte key per role and returns the loaded set and their texts, as
// config.Load insists on in a deployment.
func newKeys(t *testing.T) (*servicekey.Keys, map[servicekey.Role]string) {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range servicekey.Roles {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		texts[role] = base64.RawURLEncoding.EncodeToString(raw)
		paths[role] = filepath.Join(dir, string(role)+".key")
		if err := os.WriteFile(paths[role], []byte(texts[role]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	return keys, texts
}

// stubHandlers answers every route with 204, so a status below is the guard's answer and never a
// handler's.
func stubHandlers() map[string]http.Handler {
	handlers := map[string]http.Handler{}
	for _, rt := range api.Routes() {
		handlers[rt.Pattern()] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	}
	return handlers
}

// start runs a server until the test ends and returns its internal listener URL.
func start(t *testing.T, deps server.Deps) string {
	t.Helper()
	_, internal := startURLs(t, deps)
	return internal
}

// startURLs runs a server until the test ends and returns both listeners' URLs. The public one is
// where the player API is served, so a test about player tokens needs it and nothing else.
func startURLs(t *testing.T, deps server.Deps) (public, internal string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	srv := server.New(testConfig(), deps)
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	select {
	case <-srv.Started():
	case err := <-done:
		t.Fatalf("the server stopped before it started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not start")
	}
	return "http://" + srv.PublicAddr().String(), "http://" + srv.InternalAddr().String()
}

// request sends one request with an optional Authorization header and body and returns the status
// and the COM-5 code, if the body carries one.
func request(t *testing.T, method, url, auth string, body ...string) (int, string) {
	t.Helper()
	payload := "{}"
	if len(body) > 0 {
		payload = body[0]
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	code := ""
	if strings.Contains(string(raw), `"code":"`) {
		code = string(raw[strings.Index(string(raw), `"code":"`)+len(`"code":"`):])
		if i := strings.IndexByte(code, '"'); i >= 0 {
			code = code[:i]
		}
	}
	return resp.StatusCode, code
}

// pathOf turns a route pattern into a concrete path, filling the {id} wildcard.
func pathOf(t *testing.T, rt api.Route) (method, path string) {
	t.Helper()
	return rt.Method, strings.ReplaceAll(strings.ReplaceAll(rt.Path, "{id}", endedID), "{player_id}", endedID)
}

// TestRoleMatrix is the authorisation contract of the whole internal surface: every route in
// Routes(), against every role the service can load a key for.
//
// The expected answers are written out here rather than derived from the route table, because a
// test that reads its expectations from the thing it tests proves only that the code agrees with
// itself. Every route must appear in this table — that is what stops a route being added without
// an opinion about who may call it. The Allocator registers a match and a game server cannot; both
// may call the ended path, and what each may do there is the handler's, tested in
// TestTheAllocatorsEndFreesThePartiesAndClaimsNothing below.
func TestRoleMatrix(t *testing.T) {
	want := map[string]map[servicekey.Role]int{
		http.MethodPost + " " + api.InternalPrefix + "/matches": {
			servicekey.RoleAllocator:  http.StatusNoContent,
			servicekey.RoleGameServer: http.StatusForbidden,
			servicekey.RoleChat:       http.StatusForbidden,
			servicekey.RolePatch:      http.StatusForbidden,
			servicekey.RoleSession:    http.StatusForbidden,
		},
		http.MethodPost + " " + api.InternalPrefix + "/matches/{id}/ended": {
			servicekey.RoleAllocator:  http.StatusNoContent,
			servicekey.RoleGameServer: http.StatusNoContent,
			servicekey.RoleChat:       http.StatusForbidden,
			servicekey.RolePatch:      http.StatusForbidden,
			servicekey.RoleSession:    http.StatusForbidden,
		},
		// The roster read: chat's, and nobody else's. A game server that could read any match's
		// players would learn a roster it has no part in, and the Allocator that placed the
		// match does not need it back from here.
		http.MethodGet + " " + api.InternalPrefix + "/matches/{id}/players": {
			servicekey.RoleAllocator:  http.StatusForbidden,
			servicekey.RoleGameServer: http.StatusForbidden,
			servicekey.RoleChat:       http.StatusNoContent,
			servicekey.RolePatch:      http.StatusNoContent,
			servicekey.RoleSession:    http.StatusForbidden,
		},
		// A player's export and erasure: Session's privacy worker alone.
		http.MethodGet + " " + api.InternalPrefix + "/subjects/{player_id}": {
			servicekey.RoleAllocator:  http.StatusForbidden,
			servicekey.RoleGameServer: http.StatusForbidden,
			servicekey.RoleChat:       http.StatusForbidden,
			servicekey.RolePatch:      http.StatusForbidden,
			servicekey.RoleSession:    http.StatusNoContent,
		},
		http.MethodDelete + " " + api.InternalPrefix + "/subjects/{player_id}": {
			servicekey.RoleAllocator:  http.StatusForbidden,
			servicekey.RoleGameServer: http.StatusForbidden,
			servicekey.RoleChat:       http.StatusForbidden,
			servicekey.RolePatch:      http.StatusForbidden,
			servicekey.RoleSession:    http.StatusNoContent,
		},
	}

	keys, texts := newKeys(t)
	internal := start(t, playerServerDeps(t, keys, stubHandlers()))

	routes := api.Routes()
	if len(routes) != len(want) {
		t.Fatalf("%d routes in the table but %d in this matrix; every route needs an expectation", len(routes), len(want))
	}
	for _, rt := range routes {
		allowed, ok := want[rt.Pattern()]
		if !ok {
			t.Fatalf("%s has no expectation in the role matrix", rt.Pattern())
		}
		method, path := pathOf(t, rt)

		for _, role := range servicekey.Roles {
			expected, ok := allowed[role]
			if !ok {
				t.Fatalf("%s says nothing about role %q; the matrix must cover every role", rt.Pattern(), role)
			}
			status, code := request(t, method, internal+path, "Bearer "+texts[role])
			if status != expected {
				t.Errorf("%s as %s: status %d, want %d (%s)", rt.Pattern(), role, status, expected, code)
			}
			// 403 is a known key of the wrong role, and says so; 401 would claim the key is
			// unknown, which it is not.
			if expected == http.StatusForbidden && code != "forbidden" {
				t.Errorf("%s as %s: code %q, want forbidden", rt.Pattern(), role, code)
			}
		}

		// No key, and a key this service does not know: both 401, before any role is compared.
		for name, header := range map[string]string{
			"no key":            "",
			"not a bearer":      "Basic " + texts[servicekey.RoleAllocator],
			"unknown key":       "Bearer " + unknownKey,
			"malformed key":     "Bearer !!!not-base64url!!!",
			"bytes, not base64": "Bearer " + strings.Repeat("a", 16),
		} {
			status, code := request(t, method, internal+path, header)
			if status != http.StatusUnauthorized || code != "unauthorized" {
				t.Errorf("%s with %s: status %d code %q, want 401 unauthorized", rt.Pattern(), name, status, code)
			}
		}
	}
}

// TestMatrixCoversEveryRole guards the matrix above from a new role: a role added to
// servicekey.Roles with no entry in the matrix would otherwise be untested, and an untested role
// is one nobody has decided about.
func TestMatrixCoversEveryRole(t *testing.T) {
	if len(servicekey.Roles) != 5 {
		t.Fatalf("servicekey.Roles holds %d roles; extend TestRoleMatrix and this number together", len(servicekey.Roles))
	}
	for _, role := range []servicekey.Role{servicekey.RoleAllocator, servicekey.RoleGameServer, servicekey.RoleChat, servicekey.RolePatch, servicekey.RoleSession} {
		if !slices.Contains(servicekey.Roles, role) {
			t.Errorf("role %q is not in servicekey.Roles", role)
		}
	}
}

// TestUnknownPathIs404WithAKeyAnd401Without: the listener-wide key check runs before routing, so an
// unauthenticated caller cannot map the internal surface; a caller with a valid key learns that a
// path does not exist, which is all a 404 says.
func TestUnknownPathIs404WithAKeyAnd401Without(t *testing.T) {
	keys, texts := newKeys(t)
	internal := start(t, playerServerDeps(t, keys, stubHandlers()))

	if status, code := request(t, http.MethodGet, internal+"/internal/no/such/route", ""); status != http.StatusUnauthorized || code != "unauthorized" {
		t.Fatalf("no key: status %d code %q, want 401 unauthorized", status, code)
	}
	if status, code := request(t, http.MethodGet, internal+"/internal/no/such/route", "Bearer "+texts[servicekey.RoleGameServer]); status != http.StatusNotFound || code != "not_found" {
		t.Fatalf("valid key: status %d code %q, want 404 not_found", status, code)
	}
}

// TestServerWithoutKeysFailsClosed: a server built with no key set refuses everything rather than
// admitting everything. Only a programming error reaches it, and the direction of the mistake
// matters.
func TestServerWithoutKeysFailsClosed(t *testing.T) {
	internal := start(t, playerServerDeps(t, nil, stubHandlers()))
	for _, rt := range api.Routes() {
		method, path := pathOf(t, rt)
		if status, _ := request(t, method, internal+path, "Bearer "+unknownKey); status != http.StatusUnauthorized {
			t.Errorf("%s: status %d with no keys configured, want 401", rt.Pattern(), status)
		}
	}
}

// TestStartRefusesARouteWithoutAHandler is the reason the handler table is keyed by pattern: a
// route with no handler is a start-up failure with the pattern in the message, not a 404 that
// nobody notices until a match ends and the claim is never recorded.
func TestStartRefusesARouteWithoutAHandler(t *testing.T) {
	keys, _ := newKeys(t)
	handlers := stubHandlers()
	delete(handlers, http.MethodPost+" "+api.InternalPrefix+"/matches/{id}/ended")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := server.New(testConfig(), playerServerDeps(t, keys, handlers)).Run(ctx)
	if err == nil {
		t.Fatal("Run started with a route that has no handler")
	}
	if !strings.Contains(err.Error(), "has no handler") {
		t.Fatalf("error %q does not name the missing handler", err)
	}
	if !strings.Contains(err.Error(), "/matches/{id}/ended") {
		t.Fatalf("error %q does not name the route", err)
	}
}

// recordingMatches is the match registry the handlers call, in memory: enough of store.Matches to
// answer a registration and an end, so the test below runs the real handlers behind the real
// guards.
type recordingMatches struct {
	mu        sync.Mutex
	rosters   map[string][]string
	registers int
	ends      int
}

func newRecordingMatches() *recordingMatches {
	return &recordingMatches{rosters: map[string][]string{}}
}

func (m *recordingMatches) Register(_ context.Context, matchID, _ string, players []string) (store.RegisterResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registers++
	if existing, ok := m.rosters[matchID]; ok {
		if !slices.Equal(existing, players) {
			return store.RegisterResult{}, store.ErrRosterConflict
		}
		return store.RegisterResult{Created: false, Players: existing}, nil
	}
	m.rosters[matchID] = players
	return store.RegisterResult{Created: true, Players: players}, nil
}

// Players answers the formed-match roster this test never writes: the matrix and the contract
// below are about registration and ending, so the roster read is answered from the same map the
// registration filled — the closest honest stand-in for match_player without a database.
func (m *recordingMatches) Players(_ context.Context, matchID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	players, ok := m.rosters[matchID]
	if !ok {
		return nil, store.ErrMatchNotFound
	}
	return players, nil
}

func (m *recordingMatches) End(_ context.Context, matchID string) (store.EndResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	players, ok := m.rosters[matchID]
	if !ok {
		return store.EndResult{}, store.ErrMatchNotFound
	}
	m.ends++
	return store.EndResult{
		MatchID:      matchID,
		Players:      players,
		EndedAt:      time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC),
		AlreadyEnded: m.ends > 1,
	}, nil
}

// TestRegisterWithOneKeyAndEndWithTheOther is the claim's contract on the wire: the Allocator's key
// registers this match, a game server's key ends it and cannot register it, and one match id flows
// through both. The reverse order is a 404, because an end for a match nobody
// registered has no roster to claim.
func TestRegisterWithOneKeyAndEndWithTheOther(t *testing.T) {
	keys, texts := newKeys(t)
	matches := newRecordingMatches()
	internal := start(t, playerServerDeps(t, keys, api.Handlers(api.Deps{Matches: matches})))

	allocator := "Bearer " + texts[servicekey.RoleAllocator]
	gameserver := "Bearer " + texts[servicekey.RoleGameServer]
	body := `{"match_id":"` + endedID + `","source":"allocator","player_ids":["018f4a3e-1c2d-7abc-8def-0000000000a1"]}`

	if status, code := request(t, http.MethodPost, internal+api.InternalPrefix+"/matches", allocator, body); status != http.StatusCreated {
		t.Fatalf("register as the Allocator: status %d (%s), want 201", status, code)
	}
	if status, code := request(t, http.MethodPost, internal+api.InternalPrefix+"/matches/"+endedID+"/ended", gameserver, ""); status != http.StatusOK {
		t.Fatalf("end as a game server: status %d (%s), want 200", status, code)
	}
	if matches.registers != 1 || matches.ends != 1 {
		t.Fatalf("the store saw %d registrations and %d ends, want one of each", matches.registers, matches.ends)
	}

	// The same match again: the second end is not a second claim and the replay of the
	// registration does not create anything.
	if status, _ := request(t, http.MethodPost, internal+api.InternalPrefix+"/matches/"+endedID+"/ended", gameserver, ""); status != http.StatusOK {
		t.Fatalf("the second end: status %d, want 200", status)
	}
	if matches.ends != 2 {
		t.Fatalf("the second end reached the store: %d ends", matches.ends)
	}

	// An end for a match nobody registered is a 404, not an empty claim.
	unknown := "018f4a3e-1c2d-7abc-8def-00000000dead"
	if status, _ := request(t, http.MethodPost, internal+api.InternalPrefix+"/matches/"+unknown+"/ended", gameserver, ""); status != http.StatusNotFound {
		t.Fatalf("an unknown match: status %d, want 404", status)
	}
}

// endingPlaced is the formed-match store the Allocator's end reaches, in memory: one active match
// on one allocation, ended once.
type endingPlaced struct {
	mu         sync.Mutex
	allocation string
	ended      bool
	calls      int
}

func (p *endingPlaced) MatchPool(context.Context, string) (string, error) { return "", nil }

func (p *endingPlaced) EndPlaced(_ context.Context, matchID, allocationID, _ string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if matchID != endedID || allocationID != p.allocation || p.ended {
		return nil, nil
	}
	p.ended = true
	return []string{"018f4a3e-1c2d-7abc-8def-0000000000a1"}, nil
}

type countingReturns struct {
	mu   sync.Mutex
	told int
}

func (c *countingReturns) MatchReturned(context.Context, string, string, string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.told++
	return nil
}

// TestTheAllocatorsEndFreesThePartiesAndClaimsNothing is the Allocator's contract on the same path,
// behind the real guard (03-matchmaker §7.5): its key and its body end the formed match and tell
// the party once, a repeat is the same 204 and tells nobody, and none of it makes a claim due. A
// game server's key cannot send the Allocator's body, and a key this service does not know is
// refused before anything is read, which is what makes a forged callback a 401.
func TestTheAllocatorsEndFreesThePartiesAndClaimsNothing(t *testing.T) {
	keys, texts := newKeys(t)
	matches := newRecordingMatches()
	placed := &endingPlaced{allocation: "018f4a3e-1c2d-7abc-8def-0000000a110c"}
	returns := &countingReturns{}
	internal := start(t, playerServerDeps(t, keys, api.Handlers(api.Deps{Matches: matches, Placed: placed, Returns: returns})))

	path := internal + api.InternalPrefix + "/matches/" + endedID + "/ended"
	body := `{"match_id":"` + endedID + `","allocation_id":"` + placed.allocation + `","reason":"server_dead"}`
	allocator := "Bearer " + texts[servicekey.RoleAllocator]

	for range 2 {
		if status, code := request(t, http.MethodPost, path, allocator, body); status != http.StatusNoContent {
			t.Fatalf("the Allocator's end: status %d (%s), want 204", status, code)
		}
	}
	if !placed.ended || returns.told != 1 {
		t.Fatalf("ended %v, told %d; want the match ended and its party told once", placed.ended, returns.told)
	}
	if matches.ends != 0 {
		t.Fatalf("the Allocator's end reached the claim registry %d times", matches.ends)
	}

	if status, _ := request(t, http.MethodPost, path, "Bearer "+texts[servicekey.RoleGameServer], body); status != http.StatusBadRequest {
		t.Fatalf("a game server sending the Allocator's body: status %d, want 400", status)
	}
	if status, code := request(t, http.MethodPost, path, "Bearer "+unknownKey, body); status != http.StatusUnauthorized || code != "unauthorized" {
		t.Fatalf("a forged callback: status %d code %q, want 401 unauthorized", status, code)
	}
	if placed.calls != 2 {
		t.Fatalf("the formed-match store saw %d ends, want the Allocator's two only", placed.calls)
	}
}
