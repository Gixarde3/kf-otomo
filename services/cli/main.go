// Command otomo is the otomo admin-plane CLI and MCP server. See docs/guide/cli.md and
// docs/guide/agents.md.
package main

import (
	"os"

	"github.com/otomo-live/otomo/services/cli/internal/mcp"
	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

func main() {
	args := os.Args[1:]
	stdio := otomo.IO{In: os.Stdin, Out: os.Stdout, Err: os.Stderr, TTY: otomo.IsTerminal(os.Stdin) && otomo.IsTerminal(os.Stderr)}
	if len(args) > 0 && args[0] == "mcp" {
		os.Exit(mcp.Main(args[1:], stdio))
	}
	os.Exit(otomo.Main(args, stdio))
}
