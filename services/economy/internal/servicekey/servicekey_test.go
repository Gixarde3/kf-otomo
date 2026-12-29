package servicekey

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeKey writes a random 32-byte key file and returns its text.
func writeKey(t *testing.T, dir, name string) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	text := base64.RawURLEncoding.EncodeToString(raw)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return text
}

func TestAuthorizeMatrix(t *testing.T) {
	dir := t.TempDir()
	presented := writeKey(t, dir, "economy_gameserver.key")
	keys, err := LoadKeys(map[Role]string{RoleGameServer: filepath.Join(dir, "economy_gameserver.key")})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"not a bearer credential", "Basic abcdef", http.StatusUnauthorized},
		{"bearer with no token", "Bearer ", http.StatusUnauthorized},
		{"an unrelated key", "Bearer " + base64.RawURLEncoding.EncodeToString(make([]byte, 32)), http.StatusUnauthorized},
		{"a token-shaped string", "Bearer eyJhbGciOiJFZERTQSJ9.e30.signature", http.StatusUnauthorized},
		{"the right key", "Bearer " + presented, 0},
		{"the right key, lower-case scheme", "bearer " + presented, 0},
	}
	for _, tc := range cases {
		role, status := keys.Authorize(tc.header, RoleGameServer)
		if status != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, status, tc.want)
		}
		if status == 0 && role != RoleGameServer {
			t.Errorf("%s: role = %q, want %q", tc.name, role, RoleGameServer)
		}
	}
}

// TestKeyOfAnUnauthorisedRoleIsForbidden: a genuine key the route does not admit is 403, not 401 —
// the caller's credential is fine, its permission is not.
func TestKeyOfAnUnauthorisedRoleIsForbidden(t *testing.T) {
	dir := t.TempDir()
	text := writeKey(t, dir, "economy_gameserver.key")
	keys, err := LoadKeys(map[Role]string{RoleGameServer: filepath.Join(dir, "economy_gameserver.key")})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	// A role that exists in the type but is not enabled by Roles().
	role, status := keys.Authorize("Bearer "+text, Role("ops"))
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", status)
	}
	if role != RoleGameServer {
		t.Errorf("role = %q, want the matched %q", role, RoleGameServer)
	}
}

// TestNilKeysMatchNothing: a service started without keys fails closed rather than open.
func TestNilKeysMatchNothing(t *testing.T) {
	var keys *Keys
	if _, status := keys.Authorize("Bearer " + base64.RawURLEncoding.EncodeToString(make([]byte, 32))); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 from a service with no keys", status)
	}
}

// TestLoadKeysRefusesProblems: a short key, a shared key and an unreadable file all stop the
// service, and no error ever repeats key material.
func TestLoadKeysRefusesProblems(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.key")
	if err := os.WriteFile(short, []byte(base64.RawURLEncoding.EncodeToString([]byte("tiny"))), 0o600); err != nil {
		t.Fatal(err)
	}
	shared := writeKey(t, dir, "shared.key")
	sharedPath := filepath.Join(dir, "shared2.key")
	if err := os.WriteFile(sharedPath, []byte(shared), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]map[Role]string{
		"short key":  {RoleGameServer: short},
		"missing":    {RoleGameServer: filepath.Join(dir, "nope.key")},
		"not base64": {RoleGameServer: writeText(t, dir, "b64.key", "not base64!!")},
		"shared":     {RoleGameServer: filepath.Join(dir, "shared.key"), Role("ops"): sharedPath},
	}
	for name, paths := range cases {
		_, err := LoadKeys(paths)
		if err == nil {
			t.Errorf("%s: LoadKeys accepted the set", name)
			continue
		}
		if strings.Contains(err.Error(), shared[:8]) {
			t.Errorf("%s: the error repeats key material: %v", name, err)
		}
	}
}

func writeText(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestTheTwoCallersCannotShareAKey is T1 at key loading: if the game server and the matchmaker
// could be configured with one file, the caller that asks for a payout would also hold the key that
// records the match authorising it. Pointing both roles at the same file is the likely mistake.
func TestTheTwoCallersCannotShareAKey(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, dir, "one.key")
	one := filepath.Join(dir, "one.key")
	_, err := LoadKeys(map[Role]string{RoleGameServer: one, RoleMatchmaker: one})
	if err == nil || !strings.Contains(err.Error(), "share a key") {
		t.Fatalf("LoadKeys with one file for both roles: err = %v, want a shared-key refusal", err)
	}
}

// TestEachCallerIsForbiddenTheOthersRoute: with both roles configured, each key authenticates as
// its own role and is 403, not 401, where only the other role is admitted.
func TestEachCallerIsForbiddenTheOthersRoute(t *testing.T) {
	dir := t.TempDir()
	texts := map[Role]string{
		RoleGameServer: writeKey(t, dir, "economy_gameserver.key"),
		RoleMatchmaker: writeKey(t, dir, "economy_matchmaker.key"),
	}
	keys, err := LoadKeys(map[Role]string{
		RoleGameServer: filepath.Join(dir, "economy_gameserver.key"),
		RoleMatchmaker: filepath.Join(dir, "economy_matchmaker.key"),
	})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	for presenter, other := range map[Role]Role{RoleGameServer: RoleMatchmaker, RoleMatchmaker: RoleGameServer} {
		if role, status := keys.Authorize("Bearer "+texts[presenter], other); status != http.StatusForbidden || role != presenter {
			t.Errorf("%s key on a %s-only route: role %q status %d, want %q and 403", presenter, other, role, status, presenter)
		}
		if role, status := keys.Authorize("Bearer "+texts[presenter], presenter); status != 0 || role != presenter {
			t.Errorf("%s key on its own route: role %q status %d, want %q and 0", presenter, role, status, presenter)
		}
	}
}
