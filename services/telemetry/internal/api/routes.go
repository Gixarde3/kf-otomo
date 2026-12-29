package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
)

// Group names who may call a route: a player route takes an Auth-issued player token, a staff route
// takes admin-auth's staff token at a minimum role: a player's client through the gateway and staff
// through gateway_dev. The optional internal listener's routes (subject.go, InternalRoutes) take a
// service key instead and are not in this table.
type Group int

const (
	GroupPlayer Group = iota + 1
	GroupStaff
)

// String returns the group's name for logs.
func (g Group) String() string {
	switch g {
	case GroupPlayer:
		return "player"
	case GroupStaff:
		return "staff"
	default:
		return "unknown"
	}
}

// Route is one endpoint, with the identity domain that may call it. The path is the external path,
// prefix and all: both gateways forward their prefix unchanged.
type Route struct {
	Method string
	Path   string
	Group  Group
	// MinRole is the least staff role a staff route admits.
	MinRole auth.Role
	// Class is the route class the gateway gives this route (02-ops-gates §9), recorded here so the
	// table states it; the gateway's own table is what enforces it.
	Class string
}

// Pattern returns the string to register with net/http.ServeMux.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// The external prefixes.
const (
	PlayerPrefix = "/api/player/telemetry"
	AdminPrefix  = "/api/admin/telemetry"
)

// Routes is the service's route table: the single place a path and its identity domain are stated.
func Routes() []Route {
	return []Route{
		// --- the player's client ---
		{Method: http.MethodPost, Path: PlayerPrefix + "/batch", Group: GroupPlayer, Class: "telemetry.write"},
		{Method: http.MethodPost, Path: PlayerPrefix + "/crash", Group: GroupPlayer, Class: "diagnostics.upload"},

		// --- staff: read ---
		{Method: http.MethodGet, Path: AdminPrefix + "/crashes", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodGet, Path: AdminPrefix + "/crashes/{id}", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodGet, Path: AdminPrefix + "/crashes/{id}/events/{event_id}/log", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodGet, Path: AdminPrefix + "/overview", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodGet, Path: AdminPrefix + "/events", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},

		// --- staff: triage. live_ops, because it changes what the rest of the team sees as open.
		{Method: http.MethodPost, Path: AdminPrefix + "/crashes/{id}/resolve", Group: GroupStaff, MinRole: auth.RoleLiveOps, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/crashes/{id}/ignore", Group: GroupStaff, MinRole: auth.RoleLiveOps, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/crashes/{id}/reopen", Group: GroupStaff, MinRole: auth.RoleLiveOps, Class: "admin.write"},
	}
}
