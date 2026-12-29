package servicekey_test

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/servicekey"
)

func writeKey(t *testing.T, dir, name string, n int) (string, []byte) {
	t.Helper()
	key := make([]byte, n)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, key
}

// A key file as generate-secrets.sh writes it loads; a missing, short or non-base64url one
// is refused with the role and path named, and two roles may not share a key.
func TestLoadKeys(t *testing.T) {
	dir := t.TempDir()
	good, _ := writeKey(t, dir, "auth_session.key", 32)
	if _, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleSession: good}); err != nil {
		t.Fatalf("a generated key: %v", err)
	}
	short, _ := writeKey(t, dir, "short.key", 16)
	bad := filepath.Join(dir, "bad.key")
	if err := os.WriteFile(bad, []byte("not base64url!"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing": filepath.Join(dir, "absent.key"), "short": short, "not base64url": bad,
	} {
		_, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleSession: path})
		if err == nil || !strings.Contains(err.Error(), "session") {
			t.Errorf("%s: %v, want an error naming the role", name, err)
		}
	}
	if _, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleSession: good, "other": good}); err == nil ||
		!strings.Contains(err.Error(), "share a key") {
		t.Errorf("two roles on one key: %v", err)
	}
}

// Require admits its own role's key and nothing else: no header or a non-bearer one is
// 401, an unknown key is 401, and another configured role's key is 403.
func TestRequire(t *testing.T) {
	session, other := make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(session)
	_, _ = rand.Read(other)
	keys := servicekey.FromBytes(map[servicekey.Role][]byte{servicekey.RoleSession: session, "other": other})
	h := keys.Require(servicekey.RoleSession, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	unknown := make([]byte, 32)
	_, _ = rand.Read(unknown)
	enc := base64.RawURLEncoding.EncodeToString
	for name, c := range map[string]struct {
		header string
		want   int
	}{
		"no header":         {"", http.StatusUnauthorized},
		"not a bearer":      {"Basic " + enc(session), http.StatusUnauthorized},
		"an unknown key":    {"Bearer " + enc(unknown), http.StatusUnauthorized},
		"another role's":    {"Bearer " + enc(other), http.StatusForbidden},
		"Session's own key": {"Bearer " + enc(session), http.StatusTeapot},
	} {
		req := httptest.NewRequest(http.MethodGet, "/internal/auth/x", nil)
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s = %d, want %d", name, rec.Code, c.want)
		}
	}
}
