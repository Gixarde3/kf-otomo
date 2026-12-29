package otomo

import (
	"context"
	"strings"
)

// Headers the MCP server sets on the calls it makes for an agent so the services' audit
// rows can say which tool call a change came from. They are annotations: a service
// records them only for an agent token, never trusts them for a decision, and truncates
// them. Keep the names in step with config/internal/api/conflicts.go.
const (
	HeaderTool         = "X-Otomo-Tool"
	HeaderMCPRequestID = "X-Otomo-Mcp-Request-Id"
	HeaderDryRun       = "X-Otomo-Dry-Run"
)

// CallMeta describes one MCP tool call for the audit trail.
type CallMeta struct {
	Tool      string
	RequestID string // the JSON-RPC request id, as text
	DryRun    bool
}

type callMetaKey struct{}

// WithCallMeta attaches m to ctx; every request the client makes under it carries the
// annotation headers.
func WithCallMeta(ctx context.Context, m CallMeta) context.Context {
	m.Tool = cleanHeader(m.Tool)
	m.RequestID = cleanHeader(m.RequestID)
	return context.WithValue(ctx, callMetaKey{}, m)
}

func callMetaFrom(ctx context.Context) (CallMeta, bool) {
	m, ok := ctx.Value(callMetaKey{}).(CallMeta)
	return m, ok
}

// cleanHeader keeps a value safe for a header: printable ASCII only, at most 100 bytes.
func cleanHeader(s string) string {
	s = strings.Trim(s, `"`)
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
		if b.Len() >= 100 {
			break
		}
	}
	return b.String()
}
