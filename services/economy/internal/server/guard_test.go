package server

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/config"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// TestGuardsInternalRoles pins guardInternal's contract directly: an empty role list admits every
// role in servicekey.Roles, a narrowed one admits only what it names (403 for the rest, before the
// handler runs), and no key is 401 either way.
func TestGuardsInternalRoles(t *testing.T) {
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
	s := New(config.Config{}, Deps{Keys: keys})

	// An internal route whose Roles are empty admits every role servicekey knows, which is the
	// hazard the route table avoids by naming them: built from the list rather than written out, so
	// a role added to servicekey shows up here as a route that would have admitted it.
	everyRole := map[servicekey.Role]bool{}
	for _, role := range servicekey.Roles {
		everyRole[role] = true
	}

	for _, tc := range []struct {
		name  string
		roles []servicekey.Role
		admit map[servicekey.Role]bool
	}{
		{"no roles declared", nil, everyRole},
		{"matchmaker only", []servicekey.Role{servicekey.RoleMatchmaker}, map[servicekey.Role]bool{servicekey.RoleMatchmaker: true}},
		{"gameserver only", []servicekey.Role{servicekey.RoleGameServer}, map[servicekey.Role]bool{servicekey.RoleGameServer: true}},
		{"chat only", []servicekey.Role{servicekey.RoleChat}, map[servicekey.Role]bool{servicekey.RoleChat: true}},
	} {
		for _, role := range servicekey.Roles {
			ran := false
			h := s.guardInternal(tc.roles, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				ran = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.Header.Set("Authorization", "Bearer "+texts[role])
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			want := http.StatusForbidden
			if tc.admit[role] {
				want = http.StatusNoContent
			}
			if rec.Code != want {
				t.Errorf("%s, %s key: status = %d, want %d", tc.name, role, rec.Code, want)
			}
			if ran != tc.admit[role] {
				t.Errorf("%s, %s key: handler ran = %t, want %t", tc.name, role, ran, tc.admit[role])
			}
		}

		ran := false
		h := s.guardInternal(tc.roles, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true }))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != http.StatusUnauthorized || ran {
			t.Errorf("%s, no key: status = %d, handler ran = %t, want 401 and not run", tc.name, rec.Code, ran)
		}
	}
}
