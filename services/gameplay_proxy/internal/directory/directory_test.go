package directory

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// testLogger keeps the directory's warnings out of the test output.
func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestRefreshKeepsLastGoodOnFailure pins the recovery rule: a poll that fails or
// answers a non-2xx leaves the previous snapshot in place, and the bearer key is
// actually sent.
func TestRefreshKeepsLastGoodOnFailure(t *testing.T) {
	var fail atomic.Bool
	var hits atomic.Int32
	body := []byte(`{"servers":[{"server_id":"gs-1","internal_addr":"127.0.0.1:1","state":"busy"}]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	d := New(Config{URL: srv.URL, Key: "test-key", Refresh: time.Hour, Client: srv.Client(), Logger: testLogger()})
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if s, ok := d.Lookup("gs-1"); !ok || s.InternalAddr != "127.0.0.1:1" {
		t.Fatalf("Lookup(gs-1) = %+v, %v; want the published server", s, ok)
	}

	fail.Store(true)
	if err := d.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh succeeded while the Allocator was failing")
	}
	if _, ok := d.Lookup("gs-1"); !ok {
		t.Fatal("a failed refresh dropped the last good table")
	}
	if !d.Loaded() {
		t.Fatal("Loaded went false after a failed refresh")
	}
}

// TestRefreshIgnoresTransportsItDoesNotServe is the requirement that a proxy next to a
// room server stays healthy: a directory entry of a transport the proxy does not carry is
// left out of the routing table, so a ticket for it answers "unknown server" instead of
// opening a session that forwards nowhere. Readiness is the load-bearing part — the
// proxy's /readyz reports 503 while the snapshot has never loaded, so Loaded() must stay
// true with a snapshot that holds only servers this proxy cannot carry.
func TestRefreshIgnoresTransportsItDoesNotServe(t *testing.T) {
	body := []byte(`{"servers":[` +
		`{"server_id":"gs-udp","internal_addr":"127.0.0.1:1","state":"busy","transport":"otomo-udp"},` +
		`{"server_id":"room-sg-1","internal_addr":"127.0.0.1:2","state":"free","transport":"photon"},` +
		`{"server_id":"gs-legacy","internal_addr":"127.0.0.1:3","state":"free"}` +
		`]}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	d := New(Config{URL: srv.URL, Key: "test-key", Refresh: time.Hour, Client: srv.Client(), Logger: testLogger()})
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if s, ok := d.Lookup("gs-udp"); !ok || s.Transport != "otomo-udp" {
		t.Errorf("Lookup(gs-udp) = %+v, %v; want the proxied server", s, ok)
	}
	// A server registered before the Allocator published the field has no transport and
	// must still be served: a mixed-version rollout cannot be allowed to drop matches.
	if _, ok := d.Lookup("gs-legacy"); !ok {
		t.Error("Lookup(gs-legacy) missed a server with no transport field")
	}
	if s, ok := d.Lookup("room-sg-1"); ok {
		t.Errorf("Lookup(room-sg-1) = %+v, true; want it left out of the table", s)
	}
	if got, want := d.Len(), 2; got != want {
		t.Errorf("Len = %d, want %d", got, want)
	}
	if !d.Loaded() {
		t.Error("Loaded = false; /readyz would report 503 because the pool holds a transport this proxy does not carry")
	}
}

// TestRefreshWithOnlyUnservedServersStaysReady is readiness at its narrowest: a deployment
// whose whole pool is room servers leaves the proxy with nothing to route and nothing to
// complain about.
func TestRefreshWithOnlyUnservedServersStaysReady(t *testing.T) {
	body := []byte(`{"servers":[{"server_id":"room-sg-1","state":"free","transport":"photon"}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	d := New(Config{URL: srv.URL, Key: "test-key", Refresh: time.Hour, Client: srv.Client(), Logger: testLogger()})
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !d.Loaded() {
		t.Error("Loaded = false with a directory of room servers only")
	}
	if d.Len() != 0 {
		t.Errorf("Len = %d, want 0", d.Len())
	}
}

// TestRoomsOnlyInRelayMode: a p2p_host room is served with its facts in relay mode and left
// out otherwise, so an old-mode proxy answers OTNO 4 for it as it does for photon.
func TestRoomsOnlyInRelayMode(t *testing.T) {
	body := []byte(`{"servers":[{"server_id":"room-0123456789abcdef0123456789abcdef","internal_addr":"relay",` +
		`"state":"reserved","transport":"p2p_host","room":{"allocation_id":"a","host_player_id":"h","max_slots":3}}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)

	for _, relay := range []bool{false, true} {
		d := New(Config{URL: srv.URL, Key: "k", Refresh: time.Hour, Client: srv.Client(), Logger: testLogger(), Relay: relay})
		if err := d.Refresh(t.Context()); err != nil {
			t.Fatalf("refresh: %v", err)
		}
		s, ok := d.Lookup("room-0123456789abcdef0123456789abcdef")
		if ok != relay {
			t.Fatalf("relay=%v: Lookup found=%v", relay, ok)
		}
		if relay && (!s.IsRoom() || s.Room.MaxSlots != 3 || s.Room.HostPlayerID != "h") {
			t.Fatalf("room = %+v", s)
		}
		if d.Generation() != 1 {
			t.Fatalf("generation = %d", d.Generation())
		}
	}
}
