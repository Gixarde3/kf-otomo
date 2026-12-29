package router

// AgentRoutes returns the routes of the optional MCP service (compose profile `agent`):
// /mcp, the Streamable HTTP endpoint an agent connects to with a service-account secret
// as its bearer. They are kept out of BuildRoutes because they exist only when
// GATEWAY_DEV_UPSTREAM_MCP_URL is set, so an edge without the profile serves nothing
// there and answers 404 like any unknown path.
//
// The group is public because the edge verifies no JWT here: the credential is a
// service-account secret (otsa_...), which the MCP service exchanges with admin-auth,
// and every call it then makes back through this edge carries a real, verified staff
// token that passes the scope gate. The route is held to the login rate limit (see
// loginPatterns) because it is an unauthenticated entry that triggers a call to
// admin-auth. Stream is set because the GET form is a Server-Sent Events stream.
func AgentRoutes(enabled bool) []Route {
	if !enabled {
		return nil
	}
	return []Route{
		{Method: "*", Pattern: "/mcp", Upstream: "mcp", Group: GroupPublic, Stream: true, SetForwarded: true, Class: classAdminWrite},
	}
}
