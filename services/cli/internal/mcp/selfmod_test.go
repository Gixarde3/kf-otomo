package mcp

import (
	"testing"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// TestNoToolChangesCode: no command the MCP server offers falls under the no-self-modification
// rule. A command that would (uploading a pack, minting a token, changing a scope) fails here
// rather than reaching an agent.
func TestNoToolChangesCode(t *testing.T) {
	for _, c := range mcpTools() {
		if changesCode(c) {
			t.Errorf("command %s falls under the no-self-modification rule and must not be an MCP tool", c.Name)
		}
	}
}

// TestCodeChangingToolsAreRefusedForEveryCredential: such a command is never listed and never
// authorized, for a service account and for a person's token (nil scope) alike, whatever its
// class.
func TestCodeChangingToolsAreRefusedForEveryCredential(t *testing.T) {
	scopes := map[string]*Scope{"a person's token": nil, "a wide service account": {Channels: []string{"dev", "staging", "live"}}}
	for _, name := range []string{"config.packs.upload", "patch.assets.upload", "config.assets.upload", "auth.service-accounts.create",
		"auth.tokens.create", "mcp.tools.add", "gameservers.deploy", "builds.publish"} {
		c := &otomo.Command{Name: name, MinRole: "viewer", Write: true}
		for label, sc := range scopes {
			if sc.visible(c) {
				t.Errorf("%s: %s is listed", label, name)
			}
			d := sc.authorize(c, otomo.Args{})
			if d == nil || d.Code != "refused_by_policy" {
				t.Errorf("%s: %s authorized (%+v)", label, name, d)
			}
		}
	}
	// The rule is about code, not configuration: the config workflow stays open.
	for _, name := range []string{"config.draft.set", "config.proposals.create", "config.releases.publish", "ai.localization.draft", "config.assets.list"} {
		c, ok := otomo.Commands().Get(name)
		if !ok {
			t.Fatalf("no command %s", name)
		}
		if changesCode(c) {
			t.Errorf("%s is configuration, not code, and must stay available", name)
		}
	}
}
