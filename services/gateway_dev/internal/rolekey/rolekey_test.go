package rolekey

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// validKey is 32 random-looking bytes in the base64url form generate-secrets.sh
// writes: 43 characters, no padding.
const validKey = "3Jc0k5w9bT1o8gZ2mQx7vN4rL6sY0aH5dE9fU1iP2kM"

func writeKey(t *testing.T, dir, role, text string) string {
	t.Helper()
	path := filepath.Join(dir, role+".key")
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The role names are the contract's and ops's, and all three are required: a
// missing one is a role that could never reach the admin API.
func TestParse_RequiresEveryRole(t *testing.T) {
	full := "viewer=/a.key,live_ops=/b.key,admin=/c.key"
	paths, err := Parse(full)
	if err != nil {
		t.Fatalf("Parse(%q): %v", full, err)
	}
	if len(paths) != 3 || paths["live_ops"] != "/b.key" {
		t.Fatalf("Parse(%q) = %v, want three entries", full, paths)
	}

	if got, err := Parse("   "); err != nil || len(got) != 0 {
		t.Fatalf("Parse(empty) = %v, %v; want an empty map and no error", got, err)
	}

	for _, tc := range []struct{ name, raw string }{
		{"missing admin", "viewer=/a.key,live_ops=/b.key"},
		{"unknown role", "viewer=/a.key,live_ops=/b.key,admin=/c.key,operator=/d.key"},
		{"duplicate", "viewer=/a.key,viewer=/b.key,live_ops=/c.key,admin=/d.key"},
		{"no path", "viewer=,live_ops=/b.key,admin=/c.key"},
		{"not a pair", "viewer"},
	} {
		if _, err := Parse(tc.raw); err == nil {
			t.Errorf("%s: Parse(%q) succeeded, want an error", tc.name, tc.raw)
		}
	}
}

func TestLoad_PresentsEachRolesOwnKey(t *testing.T) {
	dir := t.TempDir()
	paths := map[string]string{
		"viewer":   writeKey(t, dir, "viewer", validKey),
		"live_ops": writeKey(t, dir, "live_ops", otherKey('B')),
		"admin":    writeKey(t, dir, "admin", otherKey('C')),
	}
	keys, err := Load(paths)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	for role, want := range map[router.Role]string{
		router.RoleViewer:  validKey,
		router.RoleLiveOps: otherKey('B'),
		router.RoleAdmin:   otherKey('C'),
	} {
		got, ok := keys.Bearer(role)
		if !ok {
			t.Fatalf("%s: no key", role)
		}
		if got != "Bearer "+want {
			t.Errorf("%s: Bearer() = %q, want the file's text as a bearer value", role, got)
		}
	}
	if _, ok := keys.Bearer(0); ok {
		t.Error("Bearer(0) returned a key; a token with no staff role has none")
	}
}

// A key file that is not a 32-byte base64url key is refused at startup, and the
// error names the file without printing it.
func TestLoad_RefusesBadKeys(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"not base64url", "not a key!"},
		{"too short", base64.RawURLEncoding.EncodeToString([]byte("short"))},
	} {
		dir := t.TempDir()
		paths := map[string]string{
			"viewer":   writeKey(t, dir, "viewer", tc.text),
			"live_ops": writeKey(t, dir, "live_ops", otherKey('B')),
			"admin":    writeKey(t, dir, "admin", otherKey('C')),
		}
		_, err := Load(paths)
		if err == nil {
			t.Errorf("%s: Load succeeded, want an error", tc.name)
			continue
		}
		if strings.Contains(err.Error(), tc.text) && tc.text != "" {
			t.Errorf("%s: the error prints key material: %v", tc.name, err)
		}
	}

	missing := map[string]string{
		"viewer":   filepath.Join(t.TempDir(), "absent.key"),
		"live_ops": filepath.Join(t.TempDir(), "absent.key"),
		"admin":    filepath.Join(t.TempDir(), "absent.key"),
	}
	if _, err := Load(missing); err == nil {
		t.Error("Load with no key files succeeded, want an error")
	}
}

// otherKey is a distinct 43-character base64url key, so two roles cannot share
// one by accident.
func otherKey(seed byte) string {
	out := []byte(validKey)
	out[0] = seed
	return string(out)
}
