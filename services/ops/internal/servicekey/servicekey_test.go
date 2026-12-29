package servicekey_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

// newKeyFile writes a generated key the way generate-secrets.sh does and returns its
// path and text.
func newKeyFile(t *testing.T, name string) (string, string) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	text := base64.RawURLEncoding.EncodeToString(raw)
	path := filepath.Join(t.TempDir(), name+".key")
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, text
}

// fixture is the snapshot's three callers plus one role the snapshot does not admit.
type fixture struct {
	keys                          *servicekey.Keys
	gateway, auth, session, other string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	gp, gk := newKeyFile(t, "ops_gateway")
	ap, ak := newKeyFile(t, "ops_auth")
	sp, sk := newKeyFile(t, "ops_session")
	op, ok := newKeyFile(t, "ops_other")
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGateway: gp, servicekey.RoleAuth: ap, servicekey.RoleSession: sp, "dashboard": op,
	})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{keys: keys, gateway: gk, auth: ak, session: sk, other: ok}
}

var snapshotRoles = []servicekey.Role{servicekey.RoleGateway, servicekey.RoleAuth, servicekey.RoleSession}

// TestEachEnforcerKeyIsAdmitted is the 200 half of 02-ops-gates R4.
func TestEachEnforcerKeyIsAdmitted(t *testing.T) {
	f := newFixture(t)
	for role, key := range map[servicekey.Role]string{
		servicekey.RoleGateway: f.gateway, servicekey.RoleAuth: f.auth, servicekey.RoleSession: f.session,
	} {
		got, status := f.keys.Authorize("Bearer "+key, snapshotRoles...)
		if status != 0 || got != role {
			t.Errorf("%s key: role %q status %d, want %s and 0", role, got, status, role)
		}
	}
}

// TestMissingMalformedAndUnknownKeysAre401 is R4's no-key case.
func TestMissingMalformedAndUnknownKeysAre401(t *testing.T) {
	f := newFixture(t)
	_, unknown := newKeyFile(t, "stranger")
	for name, header := range map[string]string{
		"no header":        "",
		"wrong scheme":     "Basic " + f.gateway,
		"bearer, no token": "Bearer ",
		"not base64url":    "Bearer !!!!",
		"unknown key":      "Bearer " + unknown,
		"truncated key":    "Bearer " + f.gateway[:20],
	} {
		if _, status := f.keys.Authorize(header, snapshotRoles...); status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, status)
		}
	}
}

// TestAKnownKeyOfAnotherRoleIs403 is R4's wrong-role case: the key is genuine, the
// route does not admit its role.
func TestAKnownKeyOfAnotherRoleIs403(t *testing.T) {
	f := newFixture(t)
	if role, status := f.keys.Authorize("Bearer "+f.other, snapshotRoles...); status != http.StatusForbidden || role != "dashboard" {
		t.Errorf("another role's key: role %q status %d, want dashboard and 403", role, status)
	}
}

func TestANilKeySetAdmitsNobody(t *testing.T) {
	f := newFixture(t)
	var none *servicekey.Keys
	if _, status := none.Authorize("Bearer "+f.gateway, snapshotRoles...); status != http.StatusUnauthorized {
		t.Errorf("nil keys: status %d, want 401", status)
	}
}

func TestLoadKeysRefusesSharedShortAndMissingKeysWithoutPrintingThem(t *testing.T) {
	path, text := newKeyFile(t, "ops_gateway")
	short := filepath.Join(t.TempDir(), "short.key")
	_ = os.WriteFile(short, []byte("c2hvcnQ"), 0o600)
	_, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGateway: path, servicekey.RoleAuth: path,
		servicekey.RoleSession: short, "missing": filepath.Join(t.TempDir(), "absent.key"),
	})
	if err == nil {
		t.Fatal("LoadKeys accepted a shared, a short and a missing key")
	}
	for _, want := range []string{"share a key", "holds 5 bytes", "absent.key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), text) {
		t.Error("the error carries key material")
	}
}

func TestReadKeyReturnsTheTextAndRefusesWhatIsNotAKey(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.key")
	text := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if err := os.WriteFile(good, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := servicekey.ReadKey(good); err != nil || got != text {
		t.Errorf("ReadKey = %q, %v", got, err)
	}

	short := filepath.Join(dir, "short.key")
	if err := os.WriteFile(short, []byte("c2hvcnQ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := servicekey.ReadKey(short); err == nil || strings.Contains(err.Error(), "c2hvcnQ") {
		t.Errorf("a short key = %v", err)
	}
	if _, err := servicekey.ReadKey(filepath.Join(dir, "missing.key")); err == nil {
		t.Error("a missing key was accepted")
	}
}
