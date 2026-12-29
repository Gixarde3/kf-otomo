package envrelay

import (
	"os"
	"strings"
	"testing"
	"time"
)

const goodYAML = `
local:
  name: production
  label: Live game
environments:
  - name: staging
    label: Test copy of the game
    kind: staging
    upstream: http://host.docker.internal:18091
    timeout: 20s
    max_response_bytes: 2097152
`

func TestParseYAML(t *testing.T) {
	reg, err := Parse([]byte(goodYAML), Options{LocalKind: "production", ListenAddr: ":8080"})
	if err != nil {
		t.Fatal(err)
	}
	if reg.Self != (Self{Name: "production", Kind: "production", Label: "Live game"}) {
		t.Errorf("self = %+v", reg.Self)
	}
	env, ok := reg.Lookup("staging")
	if !ok || len(reg.Remotes) != 1 {
		t.Fatalf("remotes = %v", reg.Remotes)
	}
	if env.Kind != "staging" || env.Label != "Test copy of the game" || env.Timeout != 20*time.Second ||
		env.MaxResponseBytes != 2<<20 || env.Upstream.String() != "http://host.docker.internal:18091" {
		t.Errorf("env = %+v", env)
	}
}

func TestParseJSONAndDefaults(t *testing.T) {
	reg, err := Parse([]byte(`{"environments":[{"name":"staging","kind":"staging","upstream":"http://127.0.0.1:18091/"}]}`),
		Options{LocalKind: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if reg.Self.Name != "production" || reg.Self.Label != "Live game" {
		t.Errorf("self defaults = %+v", reg.Self)
	}
	env := reg.Remotes[0]
	if env.Label != "Test copy of the game" || env.Timeout != DefaultTimeout || env.MaxResponseBytes != DefaultMaxResponseBytes {
		t.Errorf("env defaults = %+v", env)
	}
	if env.Upstream.Path != "" {
		t.Errorf("trailing slash kept: %q", env.Upstream.Path)
	}
}

func TestParseEmptyFileHasNoRemotes(t *testing.T) {
	reg, err := Parse([]byte("# nothing yet\n"), Options{LocalKind: "staging"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Remotes) != 0 || reg.Self.Kind != "staging" {
		t.Errorf("reg = %+v", reg)
	}
}

func TestParseRejects(t *testing.T) {
	entry := func(extra string) string {
		return "environments:\n  - name: staging\n    kind: staging\n" + extra
	}
	cases := []struct {
		name string
		doc  string
		opts Options
		want string
	}{
		{"not yaml", "environments: [", Options{LocalKind: "production"}, "not valid"},
		{"unknown key", entry("    upstream: http://127.0.0.1:1\n    colour: red\n"), Options{LocalKind: "production"}, "colour"},
		{"local kind unknown", entry("    upstream: http://127.0.0.1:1\n"), Options{}, "GATEWAY_DEV_ENVIRONMENT"},
		{"missing upstream", entry(""), Options{LocalKind: "production"}, "upstream: is required"},
		{"bad kind", "environments:\n  - name: staging\n    kind: live\n    upstream: http://127.0.0.1:1\n", Options{LocalKind: "production"}, `kind "live"`},
		{"bad name", "environments:\n  - name: Staging!\n    kind: staging\n    upstream: http://127.0.0.1:1\n", Options{LocalKind: "production"}, "name"},
		{"own name", "environments:\n  - name: production\n    kind: staging\n    upstream: http://127.0.0.1:1\n", Options{LocalKind: "production"}, "own environment"},
		{"duplicate", entry("    upstream: http://127.0.0.1:1\n") + "  - name: staging\n    kind: staging\n    upstream: http://127.0.0.1:2\n", Options{LocalKind: "production"}, "used twice"},
		{"remote host", entry("    upstream: http://school.example.com:8090\n"), Options{LocalKind: "production"}, "allow_non_loopback"},
		{"https default", entry("    upstream: https://127.0.0.1:8090\n"), Options{LocalKind: "production"}, "https needs allow_non_loopback"},
		{"ftp", entry("    upstream: ftp://127.0.0.1:8090\n"), Options{LocalKind: "production"}, "http or https"},
		{"credentials", entry("    upstream: http://u:p@127.0.0.1:8090\n"), Options{LocalKind: "production"}, "user name"},
		{"path", entry("    upstream: http://127.0.0.1:8090/api\n"), Options{LocalKind: "production"}, "base URL only"},
		{"query", entry("    upstream: http://127.0.0.1:8090?x=1\n"), Options{LocalKind: "production"}, "base URL only"},
		{"self", entry("    upstream: http://127.0.0.1:8080\n"), Options{LocalKind: "production", ListenAddr: ":8080"}, "itself"},
		{"self localhost", entry("    upstream: http://localhost:8080\n"), Options{LocalKind: "production", ListenAddr: "0.0.0.0:8080"}, "itself"},
		{"timeout syntax", entry("    upstream: http://127.0.0.1:1\n    timeout: soon\n"), Options{LocalKind: "production"}, "timeout"},
		{"timeout range", entry("    upstream: http://127.0.0.1:1\n    timeout: 1h\n"), Options{LocalKind: "production"}, "between"},
		{"response cap", entry("    upstream: http://127.0.0.1:1\n    max_response_bytes: 5\n"), Options{LocalKind: "production"}, "max_response_bytes"},
		{"long label", entry("    upstream: http://127.0.0.1:1\n    label: " + strings.Repeat("x", 81) + "\n"), Options{LocalKind: "production"}, "label"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), tc.opts)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseAllowNonLoopback(t *testing.T) {
	doc := entry2("    upstream: https://staging.example.com\n    allow_non_loopback: true\n")
	reg, err := Parse([]byte(doc), Options{LocalKind: "production"})
	if err != nil {
		t.Fatal(err)
	}
	if reg.Remotes[0].Upstream.Host != "staging.example.com" {
		t.Errorf("upstream = %v", reg.Remotes[0].Upstream)
	}
	// Opting in does not switch the self-reference check off.
	_, err = Parse([]byte(entry2("    upstream: http://127.0.0.1:8080\n    allow_non_loopback: true\n")),
		Options{LocalKind: "production", ListenAddr: ":8080"})
	if err == nil {
		t.Error("self-pointing upstream accepted with allow_non_loopback")
	}
}

func entry2(extra string) string {
	return "environments:\n  - name: staging\n    kind: staging\n" + extra
}

func TestParseReportsEveryProblemAtOnce(t *testing.T) {
	_, err := Parse([]byte("environments:\n  - name: a\n    kind: nope\n  - name: b\n    kind: staging\n"), Options{LocalKind: "production"})
	if err == nil || !strings.Contains(err.Error(), `environment "a"`) || !strings.Contains(err.Error(), `environment "b"`) {
		t.Errorf("err = %v", err)
	}
}

func TestSelfForUnknown(t *testing.T) {
	if s := SelfFor(""); s.Kind != KindUnknown {
		t.Errorf("unset environment reports %q, want unknown", s.Kind)
	}
	if s := Single("production"); s.Self.Kind != KindProduction || len(s.Remotes) != 0 {
		t.Errorf("single = %+v", s)
	}
}

// The documented example must stay loadable: it is what an operator copies.
func TestExampleFileIsValid(t *testing.T) {
	raw, err := os.ReadFile("../../../../deploy/environments.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := Parse(raw, Options{LocalKind: "production", ListenAddr: ":8080"})
	if err != nil {
		t.Fatalf("deploy/environments.example.yaml: %v", err)
	}
	if reg.Self.Name != "production" || len(reg.Remotes) != 1 || reg.Remotes[0].Name != "staging" {
		t.Errorf("registry = %+v", reg)
	}
}
