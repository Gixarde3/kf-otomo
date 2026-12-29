package otomo

import (
	_ "embed"
)

// The task guides, embedded so `otomo mcp` can serve them as resources and `otomo
// agents-md` can print the snippet. They are copies of docs/guide/agents.md,
// docs/guide/cli.md and the snippet section of agents.md; docs_test.go keeps them equal.

//go:embed docs/agents.md
var AgentsGuide string

//go:embed docs/cli.md
var CLIGuide string

//go:embed docs/agents-snippet.md
var AgentsSnippet string
