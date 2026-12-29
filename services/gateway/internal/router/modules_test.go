package router

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"gateway/gateway/modules"
)

var rateLimits = RateLimitNames

func loadShipped(t *testing.T) []Module {
	t.Helper()
	mods, err := LoadModules(modules.FS, rateLimits)
	if err != nil {
		t.Fatal(err)
	}
	if len(mods) == 0 {
		t.Fatal("no module manifest is embedded")
	}
	return mods
}

// moduleTable is the table GATEWAY_MODULE_ROUTES serves.
func moduleTable(t *testing.T) []Route {
	t.Helper()
	routes, err := WithModules(BuildRoutes(), loadShipped(t))
	if err != nil {
		t.Fatal(err)
	}
	return routes
}

// TestModuleManifests validates every manifest this gateway ships, with the gateway's own
// rules: one token issuer per route, a class in the registry, no duplicate route, every
// path under the module's prefix, a bucket the gateway has. ci/scripts/route-classes.sh
// runs it, so a manifest route is held to the same rules as a compiled one.
func TestModuleManifests(t *testing.T) {
	for _, mod := range loadShipped(t) {
		if len(mod.Routes) == 0 {
			t.Errorf("module %s declares no route", mod.Manifest.Name)
		}
	}
}

// TestModuleRoutesMatchCompiled is the switch's promise: with GATEWAY_MODULE_ROUTES on, the
// table is identical to the compiled one, row for row and in the same order, so turning it
// on changes nothing a client can see. A manifest edited without the compiled table (or
// the other way round) fails here.
func TestModuleRoutesMatchCompiled(t *testing.T) {
	compiled := BuildRoutes()
	fromModules := moduleTable(t)
	for _, mod := range loadShipped(t) {
		var want []Route
		for _, r := range compiled {
			if strings.HasPrefix(r.Pattern, "/api/player/"+mod.Manifest.Name+"/") || r.Pattern == "/api/player/"+mod.Manifest.Name {
				want = append(want, r)
			}
		}
		if len(want) == 0 {
			t.Errorf("module %s: the compiled table has no row under its prefix", mod.Manifest.Name)
		}
		if !reflect.DeepEqual(mod.Routes, want) {
			t.Errorf("module %s:\nmanifest %+v\ncompiled %+v", mod.Manifest.Name, mod.Routes, want)
		}
	}
	if len(compiled) != len(fromModules) {
		t.Fatalf("compiled table has %d rows, module table %d", len(compiled), len(fromModules))
	}
	for i := range compiled {
		if !reflect.DeepEqual(compiled[i], fromModules[i]) {
			t.Errorf("row %d: compiled %+v, from modules %+v", i, compiled[i], fromModules[i])
		}
	}
}

func TestWithModulesReplacesOnlyItsPrefix(t *testing.T) {
	base := []Route{
		{Method: "GET", Pattern: "/api/player/a/x", Upstream: "a"},
		{Method: "GET", Pattern: "/api/player/ab/x", Upstream: "ab"},
		{Method: "GET", Pattern: "/api/player/a/y", Upstream: "a"},
		{Method: "GET", Pattern: "/api/player/b", Upstream: "b"},
	}
	fsys := fstest.MapFS{"a/module.json": {Data: []byte(`{"manifest_version":1,"name":"a","version":"2.0.0","otomo":">=1.0.0",
		"routes":[{"method":"POST","path":"/api/player/a/z","upstream":"a2","class":"session.write","issuer":"player"}]}`)}}
	mods, err := LoadModules(fsys, rateLimits)
	if err != nil {
		t.Fatal(err)
	}
	got, err := WithModules(base, mods)
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, r := range got {
		patterns = append(patterns, r.MuxPattern())
	}
	want := "POST /api/player/a/z,GET /api/player/ab/x,GET /api/player/b"
	if strings.Join(patterns, ",") != want {
		t.Fatalf("got %v, want %s", patterns, want)
	}
	if _, err := WithModules(base, append(mods, mods...)); err == nil {
		t.Fatal("a module loaded twice was accepted")
	}
}

func TestLoadModulesRefuses(t *testing.T) {
	cases := map[string]string{
		"folder and name differ": `{"manifest_version":1,"name":"b","version":"1.0.0","otomo":">=1.0.0",
			"routes":[{"method":"GET","path":"/api/player/b/x","upstream":"b","class":"session.read","issuer":"player"}]}`,
		"no issuer": `{"manifest_version":1,"name":"a","version":"1.0.0","otomo":">=1.0.0",
			"routes":[{"method":"GET","path":"/api/player/a/x","upstream":"a","class":"session.read"}]}`,
		"unknown bucket": `{"manifest_version":1,"name":"a","version":"1.0.0","otomo":">=1.0.0",
			"routes":[{"method":"GET","path":"/api/player/a/x","upstream":"a","class":"session.read","issuer":"player","rate_limit":"a"}]}`,
	}
	for name, doc := range cases {
		if _, err := LoadModules(fstest.MapFS{"a/module.json": {Data: []byte(doc)}}, rateLimits); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
