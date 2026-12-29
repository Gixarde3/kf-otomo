package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProtocolPlayerRoutes writes this service's player route table for
// ci/scripts/protocol-contract.sh, which holds docs/reference/protocol/openapi.yaml to it
// (services/gateway/protocol_contract_test.go). Unset, it only checks the table is not empty.
func TestProtocolPlayerRoutes(t *testing.T) {
	var b strings.Builder
	n := 0
	for _, r := range Routes() {
		// The webhooks are served through the gateway's public rows, so the spec describes them too.
		if r.Group == GroupPlayer || r.Group == GroupWebhook {
			b.WriteString(r.Method + " " + r.Path + "\n")
			n++
		}
	}
	if n == 0 {
		t.Fatal("no player routes")
	}
	dir := os.Getenv("PROTOCOL_ROUTES_DIR")
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "economy.player.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
