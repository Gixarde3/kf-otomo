package mcp

import (
	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// The no-self-modification rule (design/45-ai-features.md §9).
//
// An agent may change configuration, through the same drafts, versions, proposals and releases a
// person uses, and with a person's approval where the scope says so. It may never change code: the
// game's builds and content packs, the services' images, the deploy files, its own tools, or the
// credentials and scopes that bound it. A change of that kind would let an agent widen what it may
// do next, which no review of a single change can see.
//
// The rule holds for every credential this server serves, a person's token included, because the
// server is an agent's surface: a person changes code through the repository, the release
// pipeline and the admin website, never through a tool an agent can call. It is enforced three
// times:
//
//   - here: a command whose name falls in codeChanging is never listed and never run, whatever the
//     scope or role, and TestNoToolChangesCode fails when such a command is added;
//   - at the admin edge (gateway_dev authn/scope.go): a service-account token may not upload packs
//     or assets, touch users, tokens or service accounts, or reach anything not on its allow-list;
//   - in the services: content packs, images and deploy files are not reachable by any admin route
//     a service account may call at all.

// codeChanging are the name patterns of commands that would change code or the agent's own bounds.
// The patterns use the scope glob (`*` is any run of characters).
var codeChanging = []string{
	"*.upload", "*.upload.*", // content packs, assets, builds
	// Anything that writes packs or assets. Reading the list of what was uploaded changes nothing
	// and stays a read (config.assets.list).
	"config.packs.*", "patch.packs.*", "patch.assets.*",
	"config.assets.upload*", "config.assets.delete*", "config.assets.remove*", "config.assets.publish*",
	"*.images.*", "*.deploy", "*.deploy.*", "builds.*", "gameservers.publish*", "gameservers.deploy*",
	"auth.service-accounts.*", "auth.tokens.create", "auth.tokens.mint", "auth.scopes.*",
	"mcp.*", "agents.*", "tools.*",
}

// changesCode reports whether a command falls under the rule.
func changesCode(c *otomo.Command) bool {
	return matchAny(codeChanging, c.Name)
}

// selfModificationDenial is the refusal for such a command, or nil.
func selfModificationDenial(c *otomo.Command) *Denial {
	if !changesCode(c) {
		return nil
	}
	return &Denial{Code: "refused_by_policy",
		Message: "tool " + c.ToolName() + " would change code or an agent's own bounds, which no agent may do",
		Hint:    "A person makes this change through the repository and the release pipeline."}
}
