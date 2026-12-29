package router

// Console federation (design/48-console-federation-and-multi-host.md, internal/federation). Registered
// only when GATEWAY_DEV_FEDERATION_CONSOLE_DIR is set; without it /api/admin/federation answers 404
// not_available and /fed/... is the plain catch-all 404.
const (
	// SelfFederationPattern lists the control planes this console federates and the caller's role in
	// each jurisdiction.
	SelfFederationPattern = "/api/admin/federation"
	// FederationRelayPattern carries a staff request, prefix removed, to the member control plane
	// {member} over mutual TLS. Unlike the environment relay it verifies the token here: the role that
	// counts is the caller's role in the member's jurisdiction (the jr claim), and the path must be on
	// the data boundary's allow-list (federation.Rules), which the member checks again.
	FederationRelayPattern = "/fed/{member}/api/admin/"
)

// FederationRoutes returns the federation routes. Both are staff routes at viewer: any signed-in
// staff member may list the members, and the relay then requires a role in the member's jurisdiction.
func FederationRoutes() []Route {
	return []Route{
		{Method: "GET", Pattern: SelfFederationPattern, Upstream: UpstreamSelf, Group: GroupStaff, MinRole: RoleViewer, Class: classAdminRead},
		{Method: "*", Pattern: FederationRelayPattern, Upstream: "federation:{member}", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
	}
}
