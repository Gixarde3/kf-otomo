package main

// The ops admin routes: /api/admin/ops/maintenance through the production wiring
// against a stub ops.
//
// These tests hold the half of the contract that is this service's: a caller with
// no staff credential is refused at the edge and never reaches ops, a viewer may
// read and may not write, and a live_ops or admin caller reaches ops with the
// key for its own role on the wire - not the browser's token, which ops cannot
// read, and not a fixed higher key.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/proxy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/server"
)

// The three keys a test deployment writes, one per staff role. They are the text
// generate-secrets.sh produces: 32 random bytes, base64url, no padding.
var testRoleKeys = map[string]string{
	"viewer":   "M0kQ8cV2bR7nX5tY1aW9eZ3sD6fG4hJ8lP0oI2uK5mN",
	"live_ops": "Q7wE2rT9yU4iO1pA6sD3fG8hJ5kL0zX2cV7bN9mQ4wE",
	"admin":    "Z1xC4vB7nM2aS5dF8gH1jK4lP0oI3uY6tR9eW2qA5sD",
}

// writeRoleKeyFiles writes one key file per role and returns the
// role=path,role=path,role=path value GATEWAY_DEV_OPS_ADMIN_KEY_PATHS takes.
func writeRoleKeyFiles(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	parts := make([]string, 0, len(testRoleKeys))
	for role, key := range testRoleKeys {
		path := filepath.Join(dir, role+".key")
		if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, role+"="+path)
	}
	return strings.Join(parts, ",")
}

// opsStub records what reached the upstream. ops itself is tested in
// services/ops; what matters here is the request the edge builds.
type opsStub struct {
	srv *httptest.Server

	mu   sync.Mutex
	hits int
	last recordedRequest
}

type recordedRequest struct {
	Method        string
	Path          string
	Authorization string
	ActorID       string
	ActorName     string
}

func newOpsStub(t *testing.T) *opsStub {
	t.Helper()
	stub := &opsStub{}
	stub.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.hits++
		stub.last = recordedRequest{
			Method:        r.Method,
			Path:          r.URL.Path,
			Authorization: r.Header.Get("Authorization"),
			ActorID:       r.Header.Get("X-Otomo-Actor-Id"),
			ActorName:     r.Header.Get("X-Otomo-Actor-Name"),
		}
		stub.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"maintenance":{"revision":1,"mode":"off"}}`)
	}))
	t.Cleanup(stub.srv.Close)
	return stub
}

func (s *opsStub) snapshot() (int, recordedRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits, s.last
}

type opsGW struct {
	url    string
	client *http.Client
	stub   *opsStub
	tokens map[string]string
}

// buildOpsGW wires the gateway the way main does: config.Load (with the ops admin
// key set, unless withKeys is false), proxy.NewRegistry, verifyUpstreams and
// buildPublicMux, against the stub and an ephemeral staff JWKS.
func buildOpsGW(t *testing.T, withKeys bool) *opsGW {
	t.Helper()

	stub := newOpsStub(t)
	staff := newPolicyJWKS(t, "staff-key")
	routes := router.BuildRoutes()

	vars := map[string]string{
		"GATEWAY_DEV_LISTEN_ADDR":      "127.0.0.1:0",
		"GATEWAY_DEV_METRICS_ADDR":     "127.0.0.1:0",
		"GATEWAY_STAFF_JWKS_URL":       staff.srv.URL,
		"GATEWAY_STAFF_ISSUER":         policyStaffIssuer,
		"GATEWAY_STAFF_AUDIENCE":       policyStaffAudience,
		"GATEWAY_DEV_RATE_LIMIT_RPS":   "10000",
		"GATEWAY_DEV_RATE_LIMIT_BURST": "100000",
	}
	for _, r := range routes {
		vars["GATEWAY_DEV_UPSTREAM_"+strings.ToUpper(r.Upstream)+"_URL"] = stub.srv.URL
	}
	if withKeys {
		vars["GATEWAY_DEV_OPS_ADMIN_KEY_PATHS"] = writeRoleKeyFiles(t)
	} else {
		vars["GATEWAY_DEV_OPS_ADMIN_KEY_PATHS"] = ""
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	reg := proxy.NewRegistry(cfg.Upstreams)
	if err := verifyUpstreams(routes, reg); err != nil {
		t.Fatalf("verifyUpstreams: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	mux, jwks, err := buildPublicMux(ctx, cfg, routes, reg)
	if err != nil {
		t.Fatalf("buildPublicMux: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !jwks.Ready(ctx) {
		if time.Now().After(deadline) {
			t.Fatal("JWKS registry never became ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ts := httptest.NewServer(server.BuildPublicHandler(mux, nil))
	t.Cleanup(ts.Close)
	client := ts.Client()
	client.Timeout = 10 * time.Second

	return &opsGW{
		url:    ts.URL,
		client: client,
		stub:   stub,
		tokens: map[string]string{
			"none":     "",
			"garbage":  "not.a.jwt",
			"viewer":   staff.sign(t, policyStaffClaims("viewer")),
			"live_ops": staff.sign(t, policyStaffClaims("live_ops")),
			"admin":    staff.sign(t, policyStaffClaims("admin")),
		},
	}
}

func (gw *opsGW) do(t *testing.T, method, path, token string, body string) (status int, code string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, gw.url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := gw.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &envelope)
	}
	return resp.StatusCode, envelope.Error.Code
}

const maintenancePath = "/api/admin/ops/maintenance"
const updateGatePath = "/api/admin/ops/update-gate"

// opsWritePaths are the ops routes that need live_ops. The second one is why the
// prefix row is not enough on its own: a viewer reaches every /api/admin/ops/ read,
// and a write has to be listed here to be refused at the edge instead of at ops.
var opsWritePaths = []string{maintenancePath, updateGatePath}

// Acceptance: no staff credential, no entry. Every unusable credential is a 401
// at the edge and nothing reaches ops.
func TestOpsAdminRoute_UnauthenticatedIsRefusedAtTheEdge(t *testing.T) {
	gw := buildOpsGW(t, true)

	for _, path := range []string{maintenancePath, updateGatePath} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			for _, kind := range []string{"none", "garbage"} {
				status, code := gw.do(t, method, path, gw.tokens[kind], `{"mode":"off"}`)
				if status != http.StatusUnauthorized {
					t.Errorf("%s %s (%s): status=%d code=%q, want 401", method, path, kind, status, code)
				}
				if hits, _ := gw.stub.snapshot(); hits != 0 {
					t.Fatalf("%s %s (%s) reached the upstream %d times", method, path, kind, hits)
				}
			}
		}
	}
}

// Acceptance: a viewer reads. The request that reaches ops carries the viewer
// key, not the caller's token, and names the caller for the audit trail.
func TestOpsAdminRoute_ViewerMayRead(t *testing.T) {
	gw := buildOpsGW(t, true)

	// Both reads: the prefix row serves them, and a write row for one of them does
	// not shadow the other.
	for _, path := range []string{maintenancePath, updateGatePath} {
		status, code := gw.do(t, http.MethodGet, path, gw.tokens["viewer"], "")
		if status != http.StatusOK {
			t.Fatalf("viewer GET %s: status=%d code=%q, want 200", path, status, code)
		}
	}
	hits, seen := gw.stub.snapshot()
	if hits != 2 {
		t.Fatalf("ops saw %d requests, want 2", hits)
	}
	if want := "Bearer " + testRoleKeys["viewer"]; seen.Authorization != want {
		t.Errorf("ops saw Authorization %q, want the viewer key", seen.Authorization)
	}
	if seen.Authorization == "Bearer "+gw.tokens["viewer"] {
		t.Error("the staff token was forwarded to ops, which authenticates by key")
	}
	if seen.ActorID != "staff-1" {
		t.Errorf("ops saw actor id %q, want the token's subject", seen.ActorID)
	}
	if seen.Path != updateGatePath || seen.Method != http.MethodGet {
		t.Errorf("ops saw %s %s, want GET %s (the prefix is not stripped)", seen.Method, seen.Path, updateGatePath)
	}
}

// Acceptance: a viewer may not write. The refusal is the edge's own 403 and ops
// never sees the request.
func TestOpsAdminRoute_ViewerMayNotWrite(t *testing.T) {
	for _, path := range opsWritePaths {
		t.Run(path, func(t *testing.T) {
			gw := buildOpsGW(t, true)

			status, code := gw.do(t, http.MethodPut, path, gw.tokens["viewer"], `{"mode":"off"}`)
			if status != http.StatusForbidden || code != "insufficient_role" {
				t.Fatalf("viewer PUT %s: status=%d code=%q, want 403 insufficient_role", path, status, code)
			}
			if hits, _ := gw.stub.snapshot(); hits != 0 {
				t.Fatalf("a refused write reached ops %d times", hits)
			}
		})
	}
}

// Acceptance: live_ops writes, and ops sees the live_ops key. admin is the same
// route with the admin key - the key follows the caller's role, so an admin is
// never downgraded to a live_ops key and a live_ops never gets the admin one.
func TestOpsAdminRoute_LiveOpsAndAdminMayWrite(t *testing.T) {
	for _, path := range opsWritePaths {
		for _, role := range []string{"live_ops", "admin"} {
			t.Run(role+" "+path, func(t *testing.T) {
				gw := buildOpsGW(t, true)

				status, code := gw.do(t, http.MethodPut, path, gw.tokens[role], `{"mode":"off"}`)
				if status != http.StatusOK {
					t.Fatalf("%s PUT %s: status=%d code=%q, want 200", role, path, status, code)
				}
				hits, seen := gw.stub.snapshot()
				if hits != 1 {
					t.Fatalf("ops saw %d requests, want 1", hits)
				}
				if want := "Bearer " + testRoleKeys[role]; seen.Authorization != want {
					t.Errorf("ops saw Authorization %q, want the %s key", seen.Authorization, role)
				}
				if seen.ActorID != "staff-1" {
					t.Errorf("ops saw actor id %q, want the token's subject", seen.ActorID)
				}
				if seen.Path != path || seen.Method != http.MethodPut {
					t.Errorf("ops saw %s %s, want PUT %s (the prefix is not stripped)", seen.Method, seen.Path, path)
				}
			})
		}
	}
}

// Acceptance: the routes are registered even with no key set - so the edge still
// answers 401 to an anonymous caller - but an authenticated caller gets a 503
// that says what is missing instead of a proxied request ops would 401.
func TestOpsAdminRoute_NoKeySetRefusesTheCaller(t *testing.T) {
	gw := buildOpsGW(t, false)

	status, code := gw.do(t, http.MethodGet, maintenancePath, gw.tokens["viewer"], "")
	if status != http.StatusServiceUnavailable || code != "unavailable" {
		t.Fatalf("viewer GET without keys: status=%d code=%q, want 503 unavailable", status, code)
	}
	if hits, _ := gw.stub.snapshot(); hits != 0 {
		t.Fatalf("a request with no upstream credential reached ops %d times", hits)
	}

	status, _ = gw.do(t, http.MethodGet, maintenancePath, "", "")
	if status != http.StatusUnauthorized {
		t.Fatalf("anonymous GET without keys: status=%d, want 401", status)
	}
}
