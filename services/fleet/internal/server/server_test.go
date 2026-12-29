package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/agent"
	"github.com/otomo-live/otomo/services/fleet/internal/api"
	"github.com/otomo-live/otomo/services/fleet/internal/auth/authtest"
	"github.com/otomo-live/otomo/services/fleet/internal/link"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/server"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
)

// The whole service on loopback listeners: the staff API behind real staff tokens, the link listener
// with the real CA, and an agent enrolling with a token minted through the API.

type harness struct {
	t      *testing.T
	keys   *authtest.Keys
	public string
	link   string
	store  *store.Mem
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func start(t *testing.T) *harness {
	t.Helper()
	ca, err := pki.NewEphemeralCA("test CA", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMem()
	keys := authtest.New(t)
	pub, _ := net.Listen("tcp", "127.0.0.1:0")
	lnk, _ := net.Listen("tcp", "127.0.0.1:0")
	met, _ := net.Listen("tcp", "127.0.0.1:0")
	linkURL := "https://" + lnk.Addr().String()
	lk, err := link.New(link.Config{Jurisdiction: "core", Hosts: []string{"127.0.0.1"}, Log: quiet()}, ca, st)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Config{
		ShutdownTimeout: time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: time.Minute,
		LinkHandler: lk.Handler(), LinkTLS: lk.TLSConfig(),
		Handlers: api.Handlers(api.Deps{
			Store: st, CA: ca, Jurisdiction: "core", LocalRegion: "default", LinkURL: linkURL, Version: "v1.4.0",
			TokenTTL: 24 * time.Hour, TokenMaxTTL: 7 * 24 * time.Hour, Stale: 45 * time.Second, Offline: 5 * time.Minute, Log: quiet(),
		}),
		StaffVerifier: keys.Verifier, Collectors: lk.Collectors(), Version: "v1.4.0", Logger: quiet(),
		PublicListener: pub, LinkListener: lnk, MetricsLocal: met,
	})
	srv.SetReady(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	<-srv.Started()
	// The file verifier loads its key set on start; wait for it.
	deadline := time.Now().Add(5 * time.Second)
	for !keys.Verifier.Ready(context.Background()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return &harness{t: t, keys: keys, public: "http://" + pub.Addr().String(), link: linkURL, store: st}
}

func (h *harness) call(method, path, role string, body any) (int, map[string]any) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, h.public+path, rd)
	if role != "" {
		req.Header.Set("Authorization", "Bearer "+h.keys.Token(h.t, "staff-"+role, []string{role}, nil))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func code(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestRolesOnEveryRoute(t *testing.T) {
	h := start(t)
	cases := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/admin/fleet/regions", map[string]string{"id": "west-1"}},
		{"POST", "/api/admin/fleet/regions/west-1/tokens", nil},
		{"POST", "/api/admin/fleet/regions/west-1/nodes/n/revoke", nil},
		{"DELETE", "/api/admin/fleet/regions/west-1", nil},
	}
	for _, c := range cases {
		for _, role := range []string{"viewer", "live_ops"} {
			if status, body := h.call(c.method, c.path, role, c.body); status != http.StatusForbidden || code(body) != "insufficient_role" {
				t.Errorf("%s %s as %s: %d %v", c.method, c.path, role, status, body)
			}
		}
		if status, _ := h.call(c.method, c.path, "", c.body); status != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: %d", c.method, c.path, status)
		}
	}
	if status, _ := h.call("GET", "/api/admin/fleet", "viewer", nil); status != http.StatusOK {
		t.Errorf("viewer read: %d", status)
	}
	if status, _ := h.call("GET", "/api/admin/fleet", "", nil); status != http.StatusUnauthorized {
		t.Errorf("anonymous read: %d", status)
	}
}

func TestServiceAccountsAreRefused(t *testing.T) {
	h := start(t)
	req, _ := http.NewRequest("GET", h.public+"/api/admin/fleet", nil)
	req.Header.Set("Authorization", "Bearer "+h.keys.Token(t, "agent", []string{"admin"}, map[string]any{"sa": "sa-1"}))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("service account: %d", res.StatusCode)
	}
}

func TestAddRegionMintEnrolAndSeeItInTheView(t *testing.T) {
	h := start(t)
	status, body := h.call("POST", "/api/admin/fleet/regions", "admin", map[string]string{"id": "west-1", "label": "West 1"})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, body)
	}
	if status, body := h.call("POST", "/api/admin/fleet/regions", "admin", map[string]string{"id": "west-1"}); status != http.StatusConflict || code(body) != "region_exists" {
		t.Fatalf("duplicate: %d %v", status, body)
	}
	if status, body := h.call("POST", "/api/admin/fleet/regions", "admin", map[string]string{"id": "default"}); status != http.StatusConflict {
		t.Fatalf("the local region's id: %d %v", status, body)
	}
	if status, body := h.call("POST", "/api/admin/fleet/regions", "admin", map[string]string{"id": "West"}); status != http.StatusBadRequest {
		t.Fatalf("bad id: %d %v", status, body)
	}

	// Before any node enrols, the region is pending and says what to do.
	_, view := h.call("GET", "/api/admin/fleet", "viewer", nil)
	regions := view["regions"].([]any)
	if len(regions) != 1 || regions[0].(map[string]any)["state"] != "pending" {
		t.Fatalf("view before enrolment: %v", view)
	}

	if status, body := h.call("POST", "/api/admin/fleet/regions/west-1/tokens", "admin", map[string]string{"ttl": "1m"}); status != http.StatusBadRequest || code(body) != "invalid_ttl" {
		t.Fatalf("too short a ttl: %d %v", status, body)
	}
	if status, _ := h.call("POST", "/api/admin/fleet/regions/nowhere/tokens", "admin", nil); status != http.StatusNotFound {
		t.Fatalf("token for an unknown region: %d", status)
	}
	status, body = h.call("POST", "/api/admin/fleet/regions/west-1/tokens", "admin", map[string]string{"ttl": "2h"})
	if status != http.StatusCreated {
		t.Fatalf("mint: %d %v", status, body)
	}
	tok := body["token"].(string)
	if !strings.HasPrefix(tok, "otomo-enrol-1.") || body["link_url"] != h.link {
		t.Fatalf("mint body %v", body)
	}

	// The region host needs only the token: the link address is in it.
	a, err := agent.New(context.Background(), agent.Config{Token: tok, Node: "node-1", StateDir: t.TempDir(), Version: "v1.3.2", Log: quiet()})
	if err != nil {
		t.Fatalf("enrol: %v", err)
	}
	if err := a.Heartbeat(context.Background()); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	_, view = h.call("GET", "/api/admin/fleet", "viewer", nil)
	region := view["regions"].([]any)[0].(map[string]any)
	nodes := region["nodes"].([]any)
	if region["state"] != "active" || len(nodes) != 1 {
		t.Fatalf("view after enrolment: %v", view)
	}
	node := nodes[0].(map[string]any)
	if node["id"] != "node-1" || node["status"] != "online" || node["version"] != "v1.3.2" {
		t.Fatalf("node %v", node)
	}
	warnings := node["warnings"].([]any)
	if len(warnings) != 1 || warnings[0].(map[string]any)["code"] != "version_drift" {
		t.Fatalf("an agent one minor behind should show one drift warning: %v", warnings)
	}

	// Removing the region refuses the node from then on.
	if status, body := h.call("DELETE", "/api/admin/fleet/regions/west-1", "admin", nil); status != http.StatusOK || body["removed_at"] == nil {
		t.Fatalf("remove: %d %v", status, body)
	}
	if err := a.Heartbeat(context.Background()); err == nil {
		t.Fatal("a removed region's node still sends heartbeats")
	}
	if status, _ := h.call("POST", "/api/admin/fleet/regions/west-1/tokens", "admin", nil); status != http.StatusConflict {
		t.Fatalf("token for a removed region: %d", status)
	}
	if status, _ := h.call("DELETE", "/api/admin/fleet/regions/west-1", "admin", nil); status != http.StatusConflict {
		t.Fatalf("second removal: %d", status)
	}
}

func TestUnknownPathIs404(t *testing.T) {
	h := start(t)
	if status, body := h.call("GET", "/api/admin/fleet/nope", "admin", nil); status != http.StatusNotFound || code(body) != "not_found" {
		t.Fatalf("%d %v", status, body)
	}
}
