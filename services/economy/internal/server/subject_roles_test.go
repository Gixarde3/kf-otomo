package server_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// TestGuardsTheSubjectRoutes: the export and the erase of a player (design/41) admit Session's key
// and no other, and are not on the player listener at all.
func TestGuardsTheSubjectRoutes(t *testing.T) {
	r := start(t)
	path := api.InternalPrefix + "/subjects/" + playerID
	call := func(method, url, header string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		cases := []struct {
			name   string
			header string
			status int
		}{
			{"session", "Bearer " + r.keys[servicekey.RoleSession], http.StatusOK},
			{"gameserver", "Bearer " + r.keys[servicekey.RoleGameServer], http.StatusForbidden},
			{"matchmaker", "Bearer " + r.keys[servicekey.RoleMatchmaker], http.StatusForbidden},
			{"chat", "Bearer " + r.keys[servicekey.RoleChat], http.StatusForbidden},
			{"no key", "", http.StatusUnauthorized},
		}
		for _, tc := range cases {
			if status, body := call(method, r.internal+path, tc.header); status != tc.status {
				t.Errorf("%s %s: status = %d, want %d (%s)", method, tc.name, status, tc.status, body)
			}
		}
		if status, body := call(method, r.public+path, "Bearer "+r.keys[servicekey.RoleSession]); status != http.StatusNotFound {
			t.Errorf("%s on the player listener: status = %d, want 404 (%s)", method, status, strings.TrimSpace(body))
		}
	}
}
