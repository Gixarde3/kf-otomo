package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/proxy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// The environment relay, end to end through the production wiring: a "local" gateway
// (the production stack) whose registry names a "remote" gateway (staging), each with
// its own staff signing keys, its own stub services and its own token set.

// twoEnvironments builds the remote first, then a local gateway that relays to it.
func twoEnvironments(t *testing.T) (local, remote *policyGW) {
	t.Helper()
	remote = buildPolicyGWWith(t, map[string]string{"GATEWAY_DEV_ENVIRONMENT": "staging"})
	file := filepath.Join(t.TempDir(), "environments.yaml")
	doc := "local:\n  name: production\n  label: Live game\nenvironments:\n" +
		"  - name: staging\n    kind: staging\n    label: Test copy of the game\n    upstream: " + remote.url + "\n"
	if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	local = buildPolicyGWWith(t, map[string]string{
		"GATEWAY_DEV_ENVIRONMENT":       "production",
		"GATEWAY_DEV_ENVIRONMENTS_FILE": file,
	})
	return local, remote
}

type viaResult struct {
	status int
	code   string
	// reached is whether the request arrived at the remote's stub service.
	reached bool
}

// doVia sends the request to `entry`, and reports whether it reached `target`'s stub.
func doVia(t *testing.T, entry, target *policyGW, method, path, token string) viaResult {
	t.Helper()
	before := target.upstreamHits.Load()
	status, code, _ := entry.doProxied(t, method, path, token)
	return viaResult{status, code, target.upstreamHits.Load() > before}
}

// Defence in depth: the relay path is the same role table as the upstream. Every staff
// route, for every kind of token, answers through /env/staging exactly as it does when
// asked of the remote directly, and a refusal never reaches a service.
func TestRelay_RoleMatrixIsTheUpstreamsMatrix(t *testing.T) {
	local, remote := twoEnvironments(t)

	kinds := []string{"none", "garbage", "expired_staff", "player", "no_roles", "viewer", "live_ops", "admin"}
	for _, r := range staffRoutes() {
		for _, kind := range kinds {
			name := r.Method + " " + r.Pattern + " " + kind
			direct := doVia(t, remote, remote, probeMethod(r), probePath(r), remote.tokens[kind])
			viaRelay := doVia(t, local, remote, probeMethod(r), "/env/staging"+probePath(r), remote.tokens[kind])
			if direct != viaRelay {
				t.Errorf("%s: direct %+v, through the relay %+v", name, direct, viaRelay)
			}
		}
	}
	if n := local.upstreamHits.Load(); n != 0 {
		t.Errorf("%d relayed requests reached the LOCAL environment's services", n)
	}
}

// The role bars are restated from the policy rather than only compared with the
// upstream's own answers, so a regression on both sides at once still fails.
func TestRelay_RoleBarsHoldThroughTheRelay(t *testing.T) {
	local, remote := twoEnvironments(t)
	rank := map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}
	for _, r := range staffRoutes() {
		for kind, have := range rank {
			got := doVia(t, local, remote, probeMethod(r), "/env/staging"+probePath(r), remote.tokens[kind])
			wantOK := have >= int(r.MinRole)
			if wantOK && (got.status != http.StatusOK || !got.reached) {
				t.Errorf("%s %s as %s: %+v, want it served", r.Method, r.Pattern, kind, got)
			}
			if !wantOK && (got.status != http.StatusForbidden || got.code != "insufficient_role" || got.reached) {
				t.Errorf("%s %s as %s: %+v, want 403 insufficient_role, not reached", r.Method, r.Pattern, kind, got)
			}
		}
	}
}

// Each environment keeps its own accounts: a token minted by the local admin-auth does
// not verify on the remote, and the relay does not accept it in its stead.
func TestRelay_TokensAreNotInterchangeable(t *testing.T) {
	local, remote := twoEnvironments(t)
	for _, kind := range []string{"viewer", "live_ops", "admin"} {
		got := doVia(t, local, remote, http.MethodGet, "/env/staging/api/admin/dashboard/overview", local.tokens[kind])
		if got.status != http.StatusUnauthorized || got.reached {
			t.Errorf("a local %s token through the relay: %+v, want 401 not reached", kind, got)
		}
	}
	// And the remote's token is no good for the local environment's own routes.
	if got := doVia(t, local, local, http.MethodGet, "/api/admin/dashboard/overview", remote.tokens["admin"]); got.status != http.StatusUnauthorized {
		t.Errorf("a remote token on a local route: %+v, want 401", got)
	}
}

// The relay is not a general proxy: only admin-auth and the staff routes of a registered
// environment, and nothing that names a host.
func TestRelay_IsNotAnOpenProxy(t *testing.T) {
	local, remote := twoEnvironments(t)
	admin := remote.tokens["admin"]
	for _, p := range []string{
		"/env/other/api/admin/dashboard/overview", // not in the registry
		"/env/production/api/admin/dashboard/overview",
		"/env/staging/admin/",       // the remote's static UI
		"/env/staging/api/player/x", // player plane
		"/env/staging/.well-known/jwks.json",
		"/env/staging/env/staging/api/admin/dashboard/overview", // relay into relay
		"/env/http:/evil.example/api/admin/dashboard/overview",
		"/env/127.0.0.1:1/api/admin/dashboard/overview",
	} {
		got := doVia(t, local, remote, http.MethodGet, p, admin)
		if got.status == http.StatusOK || got.reached {
			t.Errorf("GET %s: %+v, want it refused and not relayed", p, got)
		}
	}
}

func TestRelay_AdminAuthIsRelayed(t *testing.T) {
	local, remote := twoEnvironments(t)
	got := doVia(t, local, remote, http.MethodPost, "/env/staging/admin-auth/login", "")
	if got.status != http.StatusOK || !got.reached {
		t.Errorf("login through the relay: %+v", got)
	}
}

func getJSON(t *testing.T, gw *policyGW, path, token string, into any) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, gw.url+path, nil)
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
	b, _ := io.ReadAll(resp.Body)
	if into != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(b, into); err != nil {
			t.Fatalf("%s: %v in %q", path, err, b)
		}
	}
	return resp.StatusCode
}

// GET /api/admin/env: every gateway says which environment it is, viewer and up.
func TestSelfDescription(t *testing.T) {
	local, remote := twoEnvironments(t)

	type self struct{ Name, Kind, Label string }
	var got self
	if st := getJSON(t, local, "/api/admin/env", local.tokens["viewer"], &got); st != 200 {
		t.Fatalf("status %d", st)
	}
	if got != (self{"production", "production", "Live game"}) {
		t.Errorf("local self = %+v", got)
	}
	// The same question, asked of the remote through the relay, is answered by the remote.
	if st := getJSON(t, local, "/env/staging/api/admin/env", remote.tokens["viewer"], &got); st != 200 {
		t.Fatalf("relayed status %d", st)
	}
	if got != (self{"staging", "staging", "Test copy of the game"}) {
		t.Errorf("remote self = %+v", got)
	}

	for _, p := range []string{"/api/admin/env", "/api/admin/environments"} {
		for _, kind := range []string{"none", "garbage", "player", "expired_staff"} {
			if st := getJSON(t, local, p, local.tokens[kind], nil); st != http.StatusUnauthorized {
				t.Errorf("%s with %s: %d, want 401", p, kind, st)
			}
		}
		if st := getJSON(t, local, p, local.tokens["no_roles"], nil); st != http.StatusForbidden {
			t.Errorf("%s with no roles: %d, want 403", p, st)
		}
	}
}

func TestEnvironmentsListHasProbe(t *testing.T) {
	local, _ := twoEnvironments(t)
	var list struct {
		Environments []struct {
			Name, Label, Kind string
			Local, Reachable  bool
		}
	}
	if st := getJSON(t, local, "/api/admin/environments", local.tokens["viewer"], &list); st != 200 {
		t.Fatalf("status %d", st)
	}
	if len(list.Environments) != 2 {
		t.Fatalf("list = %+v", list)
	}
	l, r := list.Environments[0], list.Environments[1]
	if !l.Local || l.Name != "production" || !l.Reachable {
		t.Errorf("local row = %+v", l)
	}
	if r.Local || r.Name != "staging" || r.Kind != "staging" || !r.Reachable {
		t.Errorf("remote row = %+v", r)
	}
}

// Without a registry file nothing changes: no relay routes, and the gateway still says
// which environment it is.
func TestSingleEnvironmentMode(t *testing.T) {
	gw := buildPolicyGWWith(t, map[string]string{"GATEWAY_DEV_ENVIRONMENT": "staging", "GATEWAY_DEV_ENVIRONMENTS_FILE": ""})
	status, code, proxied := gw.doProxied(t, http.MethodGet, "/env/staging/api/admin/dashboard/overview", gw.tokens["admin"])
	if status != http.StatusNotFound || code != "not_found" || proxied {
		t.Errorf("relay path in single mode: %d %q proxied=%v, want the plain 404", status, code, proxied)
	}
	var list struct{ Environments []struct{ Name string } }
	if st := getJSON(t, gw, "/api/admin/environments", gw.tokens["viewer"], &list); st != 200 || len(list.Environments) != 1 || list.Environments[0].Name != "staging" {
		t.Errorf("list = %d %+v", st, list)
	}
}

func TestUnsetEnvironmentReportsUnknownKind(t *testing.T) {
	gw := buildPolicyGWWith(t, map[string]string{"GATEWAY_DEV_ENVIRONMENT": "", "GATEWAY_DEV_ENVIRONMENTS_FILE": ""})
	var got struct{ Name, Kind string }
	if st := getJSON(t, gw, "/api/admin/env", gw.tokens["viewer"], &got); st != 200 || got.Kind != "unknown" {
		t.Errorf("unset environment: %d %+v, want kind unknown", st, got)
	}
}

// A bad registry stops the process at start-up, saying what is wrong.
func TestBadRegistryStopsStartUp(t *testing.T) {
	dir := t.TempDir()
	n := 0
	write := func(doc string) string {
		n++
		p := filepath.Join(dir, "e"+strings.Repeat("x", n)+".yaml")
		if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"remote host":  {map[string]string{"GATEWAY_DEV_ENVIRONMENT": "production", "GATEWAY_DEV_ENVIRONMENTS_FILE": write("environments:\n  - name: s\n    kind: staging\n    upstream: http://school.example.com:8090\n")}, "allow_non_loopback"},
		"missing file": {map[string]string{"GATEWAY_DEV_ENVIRONMENT": "production", "GATEWAY_DEV_ENVIRONMENTS_FILE": filepath.Join(dir, "absent.yaml")}, "environments file"},
		"no profile":   {map[string]string{"GATEWAY_DEV_ENVIRONMENT": "", "GATEWAY_DEV_ENVIRONMENTS_FILE": write("environments: []\n")}, "GATEWAY_DEV_ENVIRONMENT"},
		"bad kind env": {map[string]string{"GATEWAY_DEV_ENVIRONMENT": "live", "GATEWAY_DEV_ENVIRONMENTS_FILE": ""}, "GATEWAY_DEV_ENVIRONMENT"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			base := buildPolicyGW(t) // sets the baseline environment variables
			_ = base
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := config.Load()
			if err == nil {
				_, _, err = buildPublicMux(t.Context(), cfg, router.BuildRoutes(), proxy.NewRegistry(cfg.Upstreams))
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}
