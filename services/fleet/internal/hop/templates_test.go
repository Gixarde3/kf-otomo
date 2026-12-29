package hop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The hop configurations deploy/multihost ships (hop/<role>.json.in) parse, once the hosts' WireGuard
// addresses are put in, and serve and forward the same routes on the two sides.
func TestTheShippedHopTemplatesParse(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "..", "deploy", "multihost", "hop")
	cfgs := map[string]*Config{}
	for _, role := range []string{"core", "edge"} {
		raw, err := os.ReadFile(filepath.Join(dir, role+".json.in"))
		if err != nil {
			t.Skipf("no deploy/multihost in this tree: %v", err)
		}
		s := strings.NewReplacer("@CORE_WG@", "10.20.0.1", "@EDGE_WG@", "10.20.0.2").Replace(string(raw))
		cfg, err := ParseConfig([]byte(s))
		if err != nil {
			t.Fatalf("%s.json.in: %v", role, err)
		}
		cfgs[role] = cfg
	}
	for caller, server := range map[string]string{"core": "edge", "edge": "core"} {
		served := map[string]bool{}
		for _, s := range cfgs[server].Serve {
			served[s.Route] = true
		}
		_, forwarded := cfgs[caller].Routes()
		for _, r := range forwarded {
			if !served[r] {
				t.Errorf("the %s hop forwards %s, which the %s hop does not serve", caller, r, server)
			}
		}
	}
}
