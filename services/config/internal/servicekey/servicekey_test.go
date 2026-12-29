package servicekey_test

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/servicekey"
)

// keyFile writes a key file and returns its path. The key is n distinct bytes, encoded the
// way deploy/scripts/generate-secrets.sh writes it: base64url, no padding.
func keyFile(t *testing.T, dir, role string, n byte) (string, string) {
	t.Helper()

	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = n
	}
	text := base64.RawURLEncoding.EncodeToString(raw)
	path := filepath.Join(dir, role+".key")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path, text
}

// TestAuthorizeIsUnauthorizedForbiddenOrAdmitted walks the three answers: no key and an
// unknown key are 401, a key for a configured role the route does not admit is 403, and the
// admitted role is let through.
func TestAuthorizeIsUnauthorizedForbiddenOrAdmitted(t *testing.T) {
	dir := t.TempDir()
	gamePath, gameKey := keyFile(t, dir, "config_gameserver", 1)
	sessionPath, sessionKey := keyFile(t, dir, "config_session", 2)

	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGameserver:  gamePath,
		servicekey.Role("session"): sessionPath,
	})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	tests := []struct {
		name    string
		header  string
		want    int
		matched servicekey.Role
	}{
		{"no header", "", http.StatusUnauthorized, ""},
		{"not a bearer token", gameKey, http.StatusUnauthorized, ""},
		{"a bearer token that is not a key", "Bearer c2hvcnQ", http.StatusUnauthorized, ""},
		{"unknown key", "Bearer " + base64.RawURLEncoding.EncodeToString(make([]byte, 32)), http.StatusUnauthorized, ""},
		{"a player token", "Bearer eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJwIn0.c2ln", http.StatusUnauthorized, ""},
		{"another role", "Bearer " + sessionKey, http.StatusForbidden, servicekey.Role("session")},
		{"the gameserver key", "Bearer " + gameKey, 0, servicekey.RoleGameserver},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role, status := keys.Authorize(tt.header, servicekey.BundleRoles...)
			if status != tt.want {
				t.Fatalf("status = %d, want %d", status, tt.want)
			}
			if role != tt.matched {
				t.Errorf("matched role = %q, want %q", role, tt.matched)
			}
		})
	}
}

// TestNilKeysAdmitsNobody is the fail-closed direction: a service started without a key has
// to refuse everybody rather than everybody but the first.
func TestNilKeysAdmitsNobody(t *testing.T) {
	var keys *servicekey.Keys
	if _, status := keys.Authorize("Bearer "+padded32(), servicekey.BundleRoles...); status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
	if got := keys.Roles(); len(got) != 0 {
		t.Errorf("nil keys report roles %v", got)
	}
}

// padded32 is a 32-byte base64url key, the shortest a key file may hold.
func padded32() string {
	return base64.RawURLEncoding.EncodeToString(make([]byte, 32))
}

// TestLoadKeysReportsEveryProblemAtOnce covers the start-up check: a short key, a file that
// is not base64url, a key shared by two roles and a missing file are all named in one error,
// and no key material appears in it.
func TestLoadKeysReportsEveryProblemAtOnce(t *testing.T) {
	dir := t.TempDir()
	good, _ := keyFile(t, dir, "good", 3)
	short := filepath.Join(dir, "short.key")
	if err := os.WriteFile(short, []byte(base64.RawURLEncoding.EncodeToString([]byte("too short"))), 0o600); err != nil {
		t.Fatal(err)
	}
	notBase64 := filepath.Join(dir, "notb64.key")
	if err := os.WriteFile(notBase64, []byte("this is not base64url !!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	sameText, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := filepath.Join(dir, "duplicate.key")
	if err := os.WriteFile(duplicate, sameText, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGameserver:  short,
		servicekey.Role("session"): notBase64,
		servicekey.Role("ops"):     duplicate,
		servicekey.Role("gateway"): good,
		servicekey.Role("nobody"):  filepath.Join(dir, "absent.key"),
	})
	if err == nil {
		t.Fatal("LoadKeys accepted a set of broken key files")
	}

	message := err.Error()
	for _, want := range []string{"at least 32", "not base64url", "share a key", "absent.key"} {
		if !strings.Contains(message, want) {
			t.Errorf("error %q does not mention %q", message, want)
		}
	}
	// Key material is a secret even when it is wrong; the error must not carry it.
	if strings.Contains(message, string(sameText)) {
		t.Error("the error leaked key material")
	}
}

// TestLoadKeysAcceptsPaddedBase64 covers the spelling difference between an operator who
// pasted a padded key and the generator, which writes it unpadded.
func TestLoadKeysAcceptsPaddedBase64(t *testing.T) {
	dir := t.TempDir()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = 9
	}
	padded := base64.URLEncoding.EncodeToString(raw) // padded
	path := filepath.Join(dir, "padded.key")
	if err := os.WriteFile(path, []byte(padded), 0o600); err != nil {
		t.Fatal(err)
	}

	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleGameserver: path})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	if role, status := keys.Authorize("Bearer "+padded, servicekey.BundleRoles...); status != 0 || role != servicekey.RoleGameserver {
		t.Errorf("padded key: role %q status %d, want the gameserver role and no error", role, status)
	}
}

// TestRolesReportsWhatIsConfigured keeps the start-up log honest: the roles a service reports
// are the roles whose keys it loaded.
func TestRolesReportsWhatIsConfigured(t *testing.T) {
	dir := t.TempDir()
	path, _ := keyFile(t, dir, "config_gameserver", 4)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleGameserver: path})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	roles := keys.Roles()
	if len(roles) != 1 || roles[0] != servicekey.RoleGameserver {
		t.Errorf("Roles() = %v, want [gameserver]", roles)
	}
	// A copy, so a caller cannot mutate the service's own set.
	roles[0] = "other"
	if got := keys.Roles()[0]; got != servicekey.RoleGameserver {
		t.Error("Roles() returned the backing slice")
	}
}
