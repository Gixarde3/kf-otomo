package otomo_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// The embedded guides are copies of docs/guide/*.md (the MCP server serves them as
// resources). Keep them equal: copy the files into internal/otomo/docs/ after editing.
func TestEmbeddedGuidesMatchTheSite(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "docs", "guide")
	agents, err := os.ReadFile(filepath.Join(root, "agents.md"))
	if err != nil {
		t.Skip("docs/guide is not checked out next to this module")
	}
	cli, err := os.ReadFile(filepath.Join(root, "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	norm := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	if norm(string(agents)) != norm(otomo.AgentsGuide) {
		t.Error("internal/otomo/docs/agents.md differs from docs/guide/agents.md")
	}
	if norm(string(cli)) != norm(otomo.CLIGuide) {
		t.Error("internal/otomo/docs/cli.md differs from docs/guide/cli.md")
	}
	a := norm(string(agents))
	start := strings.Index(a, "<!-- otomo-agents-snippet:start -->\n")
	end := strings.Index(a, "<!-- otomo-agents-snippet:end -->")
	if start < 0 || end < start {
		t.Fatal("agents.md lost its snippet markers")
	}
	if a[start+len("<!-- otomo-agents-snippet:start -->\n"):end] != norm(otomo.AgentsSnippet) {
		t.Error("internal/otomo/docs/agents-snippet.md differs from the snippet in docs/guide/agents.md")
	}
}
