package players

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
)

const testKey = "k3y-k3y-k3y-k3y-k3y-k3y-k3y-k3y-k3y-k3y"

func keyFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session_economy.key")
	if err := os.WriteFile(p, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func client(t *testing.T, h http.Handler) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, keyFile(t, testKey), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestCheckPlayerAnswers(t *testing.T) {
	known := uuid.New()
	var gotAuth, gotPath string
	c, _ := client(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/internal/session/players/"+known.String() {
			_, _ = w.Write([]byte(`{"player_id":"x","display_name":"someone"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"player_not_found","message":"no such player"}}`))
	}))

	if err := c.CheckPlayer(context.Background(), known); err != nil {
		t.Fatalf("known player: %v", err)
	}
	if gotAuth != "Bearer "+testKey || gotPath != "/internal/session/players/"+known.String() {
		t.Errorf("request = %q %q", gotAuth, gotPath)
	}
	if err := c.CheckPlayer(context.Background(), uuid.New()); !errors.Is(err, entitlement.ErrPlayerNotFound) {
		t.Fatalf("unknown player: err = %v, want ErrPlayerNotFound", err)
	}
}

// Anything that is not session's own 200 or player_not_found is "could not tell", never a yes and
// never a "no such player" that would hide a wiring fault behind a plausible answer.
func TestCheckPlayerFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"session 500":                  {500, `{"error":{"code":"internal_error"}}`},
		"key refused 401":              {401, `{"error":{"code":"unauthorized"}}`},
		"wrong role 403":               {403, `{"error":{"code":"forbidden"}}`},
		"bad id 400":                   {400, `{"error":{"code":"invalid_player_id"}}`},
		"a 404 that is not the player": {404, `<html>not found</html>`},
		"a 404 with another code":      {404, `{"error":{"code":"not_found"}}`},
		"a redirect":                   {302, ``},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := client(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 302 {
					w.Header().Set("Location", "http://elsewhere.invalid/")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			err := c.CheckPlayer(context.Background(), uuid.New())
			if !errors.Is(err, entitlement.ErrPlayersUnavailable) || errors.Is(err, entitlement.ErrPlayerNotFound) {
				t.Fatalf("err = %v, want ErrPlayersUnavailable only", err)
			}
		})
	}
}

func TestCheckPlayerUnreachableAndSlow(t *testing.T) {
	c, srv := client(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	if err := c.CheckPlayer(context.Background(), uuid.New()); !errors.Is(err, entitlement.ErrPlayersUnavailable) {
		t.Fatalf("closed server: err = %v, want ErrPlayersUnavailable", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	c2, err := New(slow.URL, keyFile(t, testKey), 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.CheckPlayer(context.Background(), uuid.New()); !errors.Is(err, entitlement.ErrPlayersUnavailable) {
		t.Fatalf("slow session: err = %v, want ErrPlayersUnavailable", err)
	}
}

func TestNewRefusesAnUnusableKey(t *testing.T) {
	if _, err := New("http://x", filepath.Join(t.TempDir(), "missing.key"), 0); err == nil {
		t.Error("a missing key file was accepted")
	}
	if _, err := New("http://x", keyFile(t, "   "), 0); err == nil {
		t.Error("an empty key file was accepted")
	}
}

func TestCreatedAtReadsTheProfile(t *testing.T) {
	c, _ := client(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/018f4a3e-1c2d-7abc-8def-0123456789e1"):
			_, _ = w.Write([]byte(`{"player_id":"x","created_at":"2026-11-01T00:00:00Z"}`))
		case strings.HasSuffix(r.URL.Path, "/018f4a3e-1c2d-7abc-8def-0123456789e2"):
			_, _ = w.Write([]byte(`{"player_id":"x"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"player_not_found"}}`))
		}
	}))
	at, err := c.CreatedAt(context.Background(), uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789e1"))
	if err != nil || !at.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("created_at = %v, %v", at, err)
	}
	if _, err := c.CreatedAt(context.Background(), uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789e2")); !errors.Is(err, entitlement.ErrPlayersUnavailable) {
		t.Errorf("an old session = %v, want unavailable", err)
	}
	if _, err := c.CreatedAt(context.Background(), uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789e3")); !errors.Is(err, entitlement.ErrPlayerNotFound) {
		t.Errorf("unknown = %v, want not found", err)
	}
}
