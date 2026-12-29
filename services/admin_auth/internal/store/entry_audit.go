package store

import "strings"

// audit returns the audit_log columns an actor fills beyond id and name: the kind
// ("staff" unless an agent acted), the accountable owner, and the annotations the MCP
// server sent. Annotations are client-asserted — they say how the caller described the
// call, not what the system verified — so they are truncated and scrubbed of invalid
// UTF-8 before they reach a text column.
func (e Entry) audit() (kind string, onBehalf, tool, req *string, dry bool) {
	kind = e.Kind
	if kind == "" {
		kind = "staff"
	}
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		if len(s) > 128 {
			s = s[:128]
		}
		s = strings.ToValidUTF8(s, "")
		return &s
	}
	return kind, opt(e.OnBehalfOf), opt(e.Tool), opt(e.MCPRequestID), e.DryRun
}
