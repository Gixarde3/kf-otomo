package main

import (
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/proxy"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

func TestVerifyUpstreams_MissingUpstreamFails(t *testing.T) {
	routes := []router.Route{
		{Method: "GET", Pattern: "/api/test", Upstream: "missing-svc"},
	}
	reg := proxy.NewRegistry(map[string]*url.URL{})

	err := verifyUpstreams(routes, reg)
	if err == nil {
		t.Fatal("expected error for missing upstream, got nil")
	}
	if !strings.Contains(err.Error(), "missing-svc") {
		t.Errorf("error %q does not mention the missing upstream key", err)
	}
}

func TestVerifyUpstreams_AllPresentSucceeds(t *testing.T) {
	u, _ := url.Parse("http://localhost:8080")
	routes := []router.Route{
		{Method: "GET", Pattern: "/api/a", Upstream: "svc-a"},
		{Method: "POST", Pattern: "/api/b", Upstream: "svc-b"},
	}
	reg := proxy.NewRegistry(map[string]*url.URL{
		"svc-a": u,
		"svc-b": u,
	})

	if err := verifyUpstreams(routes, reg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestVerifyClassesRefusesToStart is R26 on the staff edge: the real table starts, and a
// row with no class or a class outside the registry stops the process.
func TestVerifyClassesRefusesToStart(t *testing.T) {
	if err := verifyClasses(router.BuildRoutes()); err != nil {
		t.Fatalf("the real table: %v", err)
	}
	for name, class := range map[string]string{"no class": "", "unknown class": "admin.all"} {
		routes := []router.Route{{Method: "GET", Pattern: "/api/admin/x", Class: class}}
		if err := verifyClasses(routes); err == nil || !strings.Contains(err.Error(), "/api/admin/x") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSmokeScriptRegistersEveryRoutesUpstream: the smoke script starts the real binary, which
// refuses to start when a route names an upstream with no GATEWAY_DEV_UPSTREAM_<NAME>_URL (verifyUpstreams
// above). A route added with a new upstream and a smoke script left as it was fails the
// Jenkins smoke stage and nothing else; this fails in the unit tests instead, naming the
// upstream.
func TestSmokeScriptRegistersEveryRoutesUpstream(t *testing.T) {
	script, err := os.ReadFile("testdata/smoke/smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^GATEWAY_DEV_UPSTREAM_([A-Z0-9_]+)_URL=`).FindAllStringSubmatch(string(script), -1) {
		set[strings.ToLower(m[1])] = true
	}
	for _, route := range router.BuildRoutes() {
		if !set[route.Upstream] {
			t.Errorf("route %s %s names upstream %q, which testdata/smoke/smoke.sh does not register (GATEWAY_DEV_UPSTREAM_%s_URL)",
				route.Method, route.Pattern, route.Upstream, strings.ToUpper(route.Upstream))
		}
	}
}

// TestSmokeScriptEnvironmentIsOneCommand: the smoke script hands the binary its configuration
// as a chain of NAME=value assignments joined by backslash continuations, ending at the binary.
// Anything after a continuation's backslash (a note, a stray word) ends the chain there, the
// remaining assignments become separate shell statements, and the binary starts with only the
// ones above the break: "GATEWAY_..._LISTEN_ADDR is required" in a Jenkins log, from a line
// that looks fine in a diff. Every assignment line must therefore end in " \".
func TestSmokeScriptEnvironmentIsOneCommand(t *testing.T) {
	script, err := os.ReadFile("testdata/smoke/smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	assignment := regexp.MustCompile(`^GATEWAY_[A-Z0-9_]+=`)
	for i, line := range strings.Split(string(script), "\n") {
		if assignment.MatchString(line) && !strings.HasSuffix(line, ` \`) {
			t.Errorf("testdata/smoke/smoke.sh:%d: %q does not end in a backslash continuation, so the lines after it are not part of the command", i+1, line)
		}
	}
}
