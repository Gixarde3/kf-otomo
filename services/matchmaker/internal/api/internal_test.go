package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// newKey writes a fresh 32-byte key to a file and returns its text and path.
func newKey(t *testing.T) (string, string) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	text := base64.RawURLEncoding.EncodeToString(raw)
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return text, path
}

// internalServer is the internal listener as runServe builds it: RequireKey around a
// router whose only route counts its calls.
func internalServer(t *testing.T) (*httptest.Server, string, *atomic.Int32) {
	t.Helper()
	allocatorKey, path := newKey(t)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleAllocator: path})
	if err != nil {
		t.Fatal(err)
	}
	var reached atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/matchmaker/probe", func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", NotFound)
	srv := httptest.NewServer(RequireKey(keys, mux))
	t.Cleanup(srv.Close)
	return srv, allocatorKey, &reached
}

func call(t *testing.T, method, url, auth string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body.Error.Code
}

func TestInternalCallWithoutItsKeyIs401(t *testing.T) {
	srv, _, reached := internalServer(t)
	other, _ := newKey(t)
	for name, auth := range map[string]string{
		"no header":     "",
		"not bearer":    "Basic abc",
		"unknown key":   "Bearer " + other,
		"empty bearer":  "Bearer ",
		"malformed key": "Bearer !!!",
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/internal/matchmaker/probe", "/internal/no/such/route"} {
				status, code := call(t, http.MethodPost, srv.URL+path, auth)
				if status != http.StatusUnauthorized || code != "unauthorized" {
					t.Fatalf("%s: status %d code %q, want 401 unauthorized", path, status, code)
				}
			}
		})
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("an unauthenticated call reached a route %d times", n)
	}
}

func TestInternalCallWithTheAllocatorKeyReachesTheRouter(t *testing.T) {
	srv, key, reached := internalServer(t)
	if status, _ := call(t, http.MethodPost, srv.URL+"/internal/matchmaker/probe", "Bearer "+key); status != http.StatusNoContent {
		t.Fatalf("probe: status %d, want 204", status)
	}
	if status, code := call(t, http.MethodGet, srv.URL+"/internal/no/such/route", "Bearer "+key); status != http.StatusNotFound || code != "not_found" {
		t.Fatalf("unknown route: status %d code %q, want 404 not_found", status, code)
	}
	if n := reached.Load(); n != 1 {
		t.Fatalf("probe reached %d times, want 1", n)
	}
}
