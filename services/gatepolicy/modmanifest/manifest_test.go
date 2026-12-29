package modmanifest

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/otomo-live/otomo/services/gatepolicy"
)

func readFull(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/full/module.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFullExampleIsValid(t *testing.T) {
	m, err := Parse(readFull(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(Options{RateLimits: []string{"general"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.CheckMigrations(os.DirFS("testdata/full")); err != nil {
		t.Fatal(err)
	}
	if len(m.Routes) != 4 || len(m.MCPTools) != 2 || len(m.ConfigSchemas) != 2 || m.Migrations == nil {
		t.Fatalf("parsed %+v", m)
	}
}

// edit parses the full example into a generic map, applies fn, and returns the JSON, so each
// refusal below is the valid example with one thing wrong.
func edit(t *testing.T, fn func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(readFull(t), &m); err != nil {
		t.Fatal(err)
	}
	fn(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func route(m map[string]any, i int) map[string]any {
	return m["routes"].([]any)[i].(map[string]any)
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name string
		doc  []byte
		want string // a substring of the error
	}{
		{"route with no issuer", edit(t, func(m map[string]any) { delete(route(m, 0), "issuer") }),
			"exactly one token issuer"},
		{"route with two issuers", edit(t, func(m map[string]any) { route(m, 0)["issuer"] = []string{"player", "staff"} }),
			"exactly one token issuer"},
		{"route with an empty issuer list", edit(t, func(m map[string]any) { route(m, 0)["issuer"] = []string{} }),
			"exactly one token issuer"},
		{"route with an unknown issuer", edit(t, func(m map[string]any) { route(m, 0)["issuer"] = "admin" }),
			`issuer "admin"`},
		{"route with a class not in the registry", edit(t, func(m map[string]any) { route(m, 1)["class"] = "tournament.write" }),
			"not in the registry"},
		{"route with no class", edit(t, func(m map[string]any) { delete(route(m, 1), "class") }),
			"has no class"},
		{"duplicate method and path", edit(t, func(m map[string]any) {
			m["routes"] = append(m["routes"].([]any), route(m, 0))
		}), "declared twice"},
		{"path outside the module's prefix", edit(t, func(m map[string]any) { route(m, 0)["path"] = "/api/player/session/me" }),
			"outside this module's prefix"},
		{"path that only shares a prefix string", edit(t, func(m map[string]any) { route(m, 0)["path"] = "/api/player/tournamentsx" }),
			"outside this module's prefix"},
		{"path with dot segments", edit(t, func(m map[string]any) { route(m, 0)["path"] = "/api/player/tournaments/../session/" }),
			"clean path"},
		{"conflicting wildcard patterns", edit(t, func(m map[string]any) {
			r := map[string]any{"method": "POST", "path": "/api/player/tournaments/{other}/signup", "upstream": "tournaments", "class": "session.write", "issuer": "player"}
			m["routes"] = append(m["routes"].([]any), r)
		}), "conflicts"},
		{"unknown rate limit", edit(t, func(m map[string]any) { route(m, 3)["rate_limit"] = "tournaments" }),
			"not a bucket this gateway has"},
		{"unknown method", edit(t, func(m map[string]any) { route(m, 0)["method"] = "get" }),
			`method "get"`},
		{"MCP tool without a class", edit(t, func(m map[string]any) {
			delete(m["mcp_tools"].([]any)[0].(map[string]any), "class")
		}), "has no class; every tool is one of"},
		{"MCP tool with an unknown class", edit(t, func(m map[string]any) {
			m["mcp_tools"].([]any)[0].(map[string]any)["class"] = "write"
		}), `class "write"`},
		{"MCP tool outside the module's name", edit(t, func(m map[string]any) {
			m["mcp_tools"].([]any)[0].(map[string]any)["name"] = "config.releases.publish"
		}), "must be tournaments.<tool>"},
		{"unknown top-level field", edit(t, func(m map[string]any) { m["hooks"] = []any{} }),
			`unknown field "hooks"`},
		{"unknown route field", edit(t, func(m map[string]any) { route(m, 0)["min_role"] = "viewer" }),
			`unknown field "min_role"`},
		{"secret with a value", edit(t, func(m map[string]any) {
			m["secrets"].([]any)[0].(map[string]any)["value"] = "postgres://"
		}), `unknown field "value"`},
		{"key in another case", edit(t, func(m map[string]any) { route(m, 0)["Issuer"] = "staff" }),
			`unknown field "Issuer"`},
		{"bad version", edit(t, func(m map[string]any) { m["version"] = "v1.2" }),
			"version"},
		{"bad otomo range", edit(t, func(m map[string]any) { m["otomo"] = ">=1.x" }),
			"otomo"},
		{"depends on itself", edit(t, func(m map[string]any) {
			m["depends"] = []any{map[string]any{"name": "tournaments", "version": "^1.0.0"}}
		}), "depend on itself"},
		{"breaking migrations", edit(t, func(m map[string]any) {
			m["migrations"].(map[string]any)["compat"] = "breaking"
		}), "expand-only"},
		{"admin panel outside /modules/<name>", edit(t, func(m map[string]any) {
			m["admin_panels"].([]any)[0].(map[string]any)["route"] = "/settings"
		}), "must be /modules/tournaments"},
		{"admin panel bundle escaping the module", edit(t, func(m map[string]any) {
			m["admin_panels"].([]any)[0].(map[string]any)["bundle"] = "../other/panel.js"
		}), "inside the module"},
		{"config namespace of another module", edit(t, func(m map[string]any) {
			m["config_schemas"].([]any)[0].(map[string]any)["namespace"] = "economy"
		}), `namespace "economy"`},
		{"unknown audience", edit(t, func(m map[string]any) {
			m["config_schemas"].([]any)[0].(map[string]any)["audience"] = "staff"
		}), `audience "staff"`},
		{"newer format", edit(t, func(m map[string]any) { m["manifest_version"] = 2 }),
			"manifest_version"},
		{"key given twice", []byte(strings.Replace(string(readFull(t)), `"issuer": "player"}`, `"issuer": "player", "issuer": "staff"}`, 1)),
			`field "issuer" given twice`},
		{"data after the document", append(readFull(t), []byte(`{}`)...),
			"after the document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m, err := Parse(c.doc)
			if err == nil {
				err = m.Validate(Options{RateLimits: []string{"general"}})
			}
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestPrefixOption(t *testing.T) {
	m, err := Parse(readFull(t))
	if err != nil {
		t.Fatal(err)
	}
	err = m.Validate(Options{Prefixes: func(string) []string { return []string{"/api/player/brackets"} }})
	if err == nil || !strings.Contains(err.Error(), "outside this module's prefix") {
		t.Fatalf("got %v", err)
	}
}

func TestCheckMigrations(t *testing.T) {
	m := &Manifest{Migrations: &Migrations{Dir: "migrations", Compat: MigrationsCompatExpandOnly}}
	ok := fstest.MapFS{"migrations/00001_a.sql": {Data: []byte("-- otomo:compat backward\r\nCREATE TABLE a ();\n")}}
	if err := m.CheckMigrations(ok); err != nil {
		t.Fatal(err)
	}
	breaking := fstest.MapFS{
		"migrations/00001_a.sql": {Data: []byte("-- otomo:compat backward\n")},
		"migrations/00002_b.sql": {Data: []byte("-- otomo:compat breaking\n-- otomo:compat-note drops b\n")},
	}
	if err := m.CheckMigrations(breaking); err == nil || !strings.Contains(err.Error(), "00002_b.sql") {
		t.Fatalf("got %v", err)
	}
	if err := m.CheckMigrations(fstest.MapFS{}); err == nil {
		t.Fatal("an empty migrations folder was accepted")
	}
}

// TestSchemaMatchesTheGoType keeps module.schema.json and the Go type in step: the same
// fields on every object, additionalProperties false everywhere, and the same closed
// vocabularies (the route classes are the gates' registry).
func TestSchemaMatchesTheGoType(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal(SchemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	compareObject(t, "manifest", schema, reflect.TypeOf(Manifest{}))

	props := schema["properties"].(map[string]any)
	routeProps := props["routes"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	var classes []string
	for _, c := range gatepolicy.Classes {
		classes = append(classes, c.Name)
	}
	checkEnum(t, "routes.class", routeProps["class"], classes)
	checkEnum(t, "routes.method", routeProps["method"], Methods)
	var issuers []string
	for _, i := range Issuers {
		issuers = append(issuers, string(i))
	}
	checkEnum(t, "routes.issuer", routeProps["issuer"], issuers)
	item := func(name string) map[string]any {
		return props[name].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	}
	checkEnum(t, "mcp_tools.class", item("mcp_tools")["class"], ToolClasses)
	checkEnum(t, "admin_panels.min_role", item("admin_panels")["min_role"], StaffRoles)
	checkEnum(t, "config_schemas.audience", item("config_schemas")["audience"], Audiences)
}

func compareObject(t *testing.T, where string, s map[string]any, typ reflect.Type) {
	t.Helper()
	if s["additionalProperties"] != false {
		t.Errorf("%s: additionalProperties is not false", where)
	}
	props := s["properties"].(map[string]any)
	var fromSchema, fromGo []string
	for k := range props {
		fromSchema = append(fromSchema, k)
	}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		fromGo = append(fromGo, name)
		sub := props[name]
		if sub == nil {
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		subMap := sub.(map[string]any)
		switch {
		case ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Struct:
			compareObject(t, where+"."+name, subMap["items"].(map[string]any), ft.Elem())
		case ft.Kind() == reflect.Struct:
			compareObject(t, where+"."+name, subMap, ft)
		}
	}
	sort.Strings(fromSchema)
	sort.Strings(fromGo)
	if !slices.Equal(fromSchema, fromGo) {
		t.Errorf("%s: schema has %v, Go has %v", where, fromSchema, fromGo)
	}
}

func checkEnum(t *testing.T, where string, s any, want []string) {
	t.Helper()
	var got []string
	for _, v := range s.(map[string]any)["enum"].([]any) {
		got = append(got, v.(string))
	}
	got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		t.Errorf("%s: schema enum %v, Go %v", where, got, want)
	}
}

func TestVersions(t *testing.T) {
	for _, bad := range []string{"", "1", "1.2", "v1.2.3", "01.2.3", "1.2.3-", "1.2.3-01", "1.2.3+", "1.2.3-a..b", "1.2.x"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	order := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "2.0.0"}
	for i := 1; i < len(order); i++ {
		a, _ := ParseVersion(order[i-1])
		b, _ := ParseVersion(order[i])
		if a.Compare(b) != -1 || b.Compare(a) != 1 {
			t.Errorf("%s should sort before %s", a, b)
		}
	}
	if v, _ := ParseVersion("1.2.3+build.5"); v.String() != "1.2.3+build.5" {
		t.Errorf("round trip: %s", v)
	}
}

func TestRanges(t *testing.T) {
	cases := []struct {
		r   string
		in  []string
		out []string
	}{
		{">=1.0.0 <2.0.0", []string{"1.0.0", "1.9.9"}, []string{"0.9.0", "2.0.0", "1.0.0-rc.1"}},
		{"^1.2.3", []string{"1.2.3", "1.9.0"}, []string{"1.2.2", "2.0.0"}},
		{"^0.2.3", []string{"0.2.3", "0.2.9"}, []string{"0.3.0"}},
		{"^0.0.3", []string{"0.0.3"}, []string{"0.0.4"}},
		{"~1.2.3", []string{"1.2.3", "1.2.9"}, []string{"1.3.0"}},
		{"1.2.3", []string{"1.2.3"}, []string{"1.2.4"}},
		{"<1.0.0 || >=2.0.0", []string{"0.5.0", "2.1.0"}, []string{"1.5.0"}},
	}
	for _, c := range cases {
		r, err := ParseRange(c.r)
		if err != nil {
			t.Fatalf("%q: %v", c.r, err)
		}
		for _, s := range c.in {
			if v, _ := ParseVersion(s); !r.Contains(v) {
				t.Errorf("%q should contain %s", c.r, s)
			}
		}
		for _, s := range c.out {
			if v, _ := ParseVersion(s); r.Contains(v) {
				t.Errorf("%q should not contain %s", c.r, s)
			}
		}
	}
	for _, bad := range []string{"", "||", ">=1.0", "1.x", ">= 1.0.0", "^v1.0.0"} {
		if _, err := ParseRange(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
