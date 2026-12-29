package hostcheck

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func keyFile(t *testing.T, seed byte) (path, key string) {
	t.Helper()
	b := make([]byte, 32)
	for i := range b {
		b[i] = seed + byte(i)
	}
	key = base64.RawURLEncoding.EncodeToString(b)
	path = filepath.Join(t.TempDir(), "k.key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, key
}

const mid = "11111111-1111-4111-8111-111111111111"

func newClient(t *testing.T, alloc, mm http.Handler) (*Client, string, string) {
	t.Helper()
	as, ms := httptest.NewServer(alloc), httptest.NewServer(mm)
	t.Cleanup(as.Close)
	t.Cleanup(ms.Close)
	ap, ak := keyFile(t, 1)
	mp, mk := keyFile(t, 100)
	c, err := NewClient(as.URL+"/", ap, ms.URL, mp)
	if err != nil {
		t.Fatal(err)
	}
	return c, ak, mk
}

func TestHostAndPlayersPresentTheirOwnKeys(t *testing.T) {
	var allocAuth, mmAuth atomic.Value
	var wantAK, wantMK string
	c, ak, mk := newClient(t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allocAuth.Store(r.Header.Get("Authorization"))
			if r.URL.Path != "/internal/matches/"+mid+"/host" {
				t.Errorf("allocator path = %q", r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"match_id":"` + mid + `","transport":"p2p_host","host_player_id":"h1","status":"ended","room":"room-1","created_at":"2026-01-01T00:00:00Z","ended_at":"2026-01-01T01:00:00Z"}`))
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mmAuth.Store(r.Header.Get("Authorization"))
			if r.URL.Path != "/internal/matchmaker/matches/"+mid+"/players" {
				t.Errorf("matchmaker path = %q", r.URL.Path)
			}
			_, _ = w.Write([]byte(`{"match_id":"` + mid + `","player_ids":["h1","p2"]}`))
		}))
	wantAK, wantMK = ak, mk

	info, err := c.Host(context.Background(), mid)
	if err != nil || info.HostPlayerID != "h1" || info.EndedAt == nil || info.Transport != "p2p_host" {
		t.Fatalf("Host = %+v, %v", info, err)
	}
	players, err := c.Players(context.Background(), mid)
	if err != nil || len(players) != 2 {
		t.Fatalf("Players = %v, %v", players, err)
	}
	if allocAuth.Load() != "Bearer "+wantAK || mmAuth.Load() != "Bearer "+wantMK {
		t.Error("a service did not receive its own key")
	}
	if wantAK == wantMK {
		t.Error("the two keys must differ")
	}
}

func TestStatusesMapToTheErrorsTheHandlerTests(t *testing.T) {
	status := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	for code, want := range map[int]error{404: ErrNoMatch, 409: ErrNotP2P, 401: ErrUnavailable, 403: ErrUnavailable, 500: ErrUnavailable, 502: ErrUnavailable} {
		c, _, _ := newClient(t, status(code), status(code))
		if _, err := c.Host(context.Background(), mid); !errors.Is(err, want) {
			t.Errorf("Host %d = %v, want %v", code, err, want)
		}
	}
	c, _, _ := newClient(t, status(404), status(404))
	if _, err := c.Players(context.Background(), mid); !errors.Is(err, ErrNoMatch) {
		t.Errorf("Players 404 = %v", err)
	}
	c, _, _ = newClient(t, status(500), status(409))
	if _, err := c.Players(context.Background(), mid); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Players 409 = %v, want unavailable", err)
	}
}

func TestMalformedAnswersAreUnavailableNotAccepted(t *testing.T) {
	body := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) })
	}
	for _, s := range []string{`not json`, `{}`, `{"transport":"p2p_host"}`, `{"host_player_id":"h"}`} {
		c, _, _ := newClient(t, body(s), body(s))
		if _, err := c.Host(context.Background(), mid); !errors.Is(err, ErrUnavailable) {
			t.Errorf("Host(%q) = %v, want unavailable", s, err)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var evil atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { evil.Add(1) }))
	defer target.Close()
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) })
	c, _, _ := newClient(t, redirect, redirect)
	if _, err := c.Host(context.Background(), mid); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
	if evil.Load() != 0 {
		t.Error("the redirect was followed and a service key sent to it")
	}
}

func TestNewClientReportsEveryProblemWithoutKeyMaterial(t *testing.T) {
	short := filepath.Join(t.TempDir(), "short.key")
	_ = os.WriteFile(short, []byte("c2VjcmV0LXNob3J0"), 0o600)
	_, err := NewClient("ftp://x", filepath.Join(t.TempDir(), "missing"), "", short)
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"PATCH_ALLOCATOR_URL", "PATCH_ALLOCATOR_KEY_FILE", "PATCH_MATCHMAKER_URL", "PATCH_MATCHMAKER_KEY_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "c2VjcmV0") {
		t.Error("key material in the error")
	}
}

// The Allocator's answer must be about the match that was asked for, on a peer-hosted room.
func TestHostAnswerForAnotherMatchOrTransportIsRefused(t *testing.T) {
	answer := func(matchID, transport string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"match_id":"` + matchID + `","transport":"` + transport + `","host_player_id":"h1","status":"active"}`))
		})
	}
	for name, h := range map[string]http.Handler{
		"another match": answer("22222222-2222-4222-8222-222222222222", "p2p_host"),
		"dedicated":     answer(mid, "otomo-udp"),
	} {
		c, _, _ := newClient(t, h, h)
		if _, err := c.Host(context.Background(), mid); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrUnavailable", name, err)
		}
	}
	c, _, _ := newClient(t, answer(strings.ToUpper(mid), "p2p_host"), nil)
	if _, err := c.Host(context.Background(), mid); err != nil {
		t.Errorf("a case-different match id for the same match: %v", err)
	}
}
