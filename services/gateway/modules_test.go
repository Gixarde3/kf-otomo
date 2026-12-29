package main

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"gateway/gateway/internal/router"
	"gateway/gateway/modules"
)

// With GATEWAY_MODULE_ROUTES on, main serves the compiled table unchanged, and names the
// modules it loaded.
func TestModuleRoutesServeTheCompiledTable(t *testing.T) {
	routes, names, err := moduleRoutes(router.BuildRoutes(), modules.FS)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(routes, router.BuildRoutes()) {
		t.Fatal("the module table differs from the compiled one")
	}
	if len(names) == 0 || names[0] != "telemetry" {
		t.Fatalf("modules %v", names)
	}
}

// A manifest whose rate_limit is not the bucket this gateway gives the route is a failed
// start, in either direction: a named bucket the pattern is not in, or none for a pattern
// that has one.
func TestModuleRoutesRefuseAWrongBucket(t *testing.T) {
	for name, route := range map[string]string{
		"declared, not assigned": `{"method":"POST","path":"/api/player/telemetry/batch","upstream":"telemetry","class":"telemetry.write","issuer":"player","rate_limit":"match"}`,
		"assigned, not declared": `{"method":"POST","path":"/api/player/telemetry/batch","upstream":"telemetry","class":"telemetry.write","issuer":"player"}`,
	} {
		fsys := fstest.MapFS{"telemetry/module.json": {Data: []byte(`{"manifest_version":1,"name":"telemetry","version":"1.0.0","otomo":">=1.0.0","routes":[` + route + `]}`)}}
		if _, _, err := moduleRoutes(router.BuildRoutes(), fsys); err == nil || !strings.Contains(err.Error(), "rate_limit") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// rateLimitName is the one place a pattern's bucket is chosen; registerRoutes uses it.
func TestRateLimitNameIsABucket(t *testing.T) {
	for _, r := range router.BuildRoutes() {
		name := rateLimitName(r.Pattern)
		found := false
		for _, n := range router.RateLimitNames {
			found = found || n == name
		}
		if !found {
			t.Errorf("%s: bucket %q is not in router.RateLimitNames", r.MuxPattern(), name)
		}
	}
}
