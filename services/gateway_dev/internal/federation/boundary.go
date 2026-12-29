// Package federation is console federation's staff-plane half (design/48-console-federation-and-multi-host.md):
// one console showing the operational views of other control planes, each a whole stack in its own
// jurisdiction, without any of their players' data crossing to it.
//
// Two roles, one package:
//
//   - On the console, the relay (console.go) serves /fed/<member>/api/admin/... to signed-in staff. It
//     checks the staff member's role for that member's jurisdiction (the jr claim admin-auth issues),
//     holds the request to the data boundary below, and carries it over mutual TLS to the member's
//     federation listener with the console's client certificate. The staff token never leaves.
//   - On a member, the federation listener (member.go) accepts only the console certificate it
//     enrolled with, holds the request to the same boundary again (the member owns its data; the
//     console's check is a courtesy), caps the role, has its own admin-auth mint a five-minute token
//     for the request, and hands it to its ordinary route table.
//
// # The data boundary
//
// A console outside a jurisdiction sees operational data of it: health, versions, capacity, releases,
// alerts and aggregate metrics. It never sees that jurisdiction's players: no player id, profile, chat,
// ledger, inventory, crash report, recording, log line or staff audit trail. The rule is an allow-list
// of exact staff routes, each with a data class, and everything else is refused, so a route added
// next year stays inside its jurisdiction until someone classifies it here.
package federation

import (
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// Class is the kind of operational data a route carries across a jurisdiction boundary.
type Class string

// The classes that may cross. There is deliberately no class for player data: what is not here
// does not cross.
const (
	ClassHealth     Class = "health"     // readiness and liveness of services
	ClassVersions   Class = "versions"   // which build each service runs
	ClassCapacity   Class = "capacity"   // regions, nodes, server pool counts
	ClassReleases   Class = "releases"   // config releases, client update channels
	ClassAlerts     Class = "alerts"     // firing alerts and the operational overview
	ClassMetrics    Class = "metrics"    // aggregate time series of one service
	ClassOperations Class = "operations" // operational switches: maintenance, the update gate
)

// Rule is one staff route that may be relayed across the boundary.
type Rule struct {
	Method  string
	Pattern string
	Class   Class
	// MinRole is the least jurisdiction role the route takes. The member's own route table applies
	// its own bar again to the minted token.
	MinRole router.Role
}

// Rules is the allow-list. Exact routes, each named once; a pattern's {name} matches one segment.
//
// Reads are viewer. The two writes are the operational switches (maintenance and the update gate),
// live_ops as in the member's own table; no other write crosses, and no route that returns a player,
// a staff account, a log line or an audit trail does.
func Rules() []Rule {
	return []Rule{
		{http.MethodGet, "/api/admin/env", ClassHealth, router.RoleViewer},
		{http.MethodGet, "/api/admin/dashboard/services", ClassVersions, router.RoleViewer},
		{http.MethodGet, "/api/admin/dashboard/overview", ClassAlerts, router.RoleViewer},
		{http.MethodGet, "/api/admin/dashboard/services/{name}/series", ClassMetrics, router.RoleViewer},
		{http.MethodGet, "/api/admin/dashboard/gameservers", ClassCapacity, router.RoleViewer},
		{http.MethodGet, "/api/admin/fleet", ClassCapacity, router.RoleViewer},
		{http.MethodGet, "/api/admin/ops/status", ClassHealth, router.RoleViewer},
		{http.MethodGet, "/api/admin/ops/maintenance", ClassOperations, router.RoleViewer},
		{http.MethodGet, "/api/admin/ops/update", ClassReleases, router.RoleViewer},
		{http.MethodGet, "/api/admin/ops/update/{channel}", ClassReleases, router.RoleViewer},
		{http.MethodGet, "/api/admin/ops/update-gate", ClassReleases, router.RoleViewer},
		{http.MethodGet, "/api/admin/config/channels/{ch}/releases", ClassReleases, router.RoleViewer},
		{http.MethodPut, "/api/admin/ops/maintenance", ClassOperations, router.RoleLiveOps},
		{http.MethodPut, "/api/admin/ops/update-gate", ClassOperations, router.RoleLiveOps},
	}
}

// Boundary answers "may this request cross", with the real ServeMux so a pattern means here what it
// means in the route table.
type Boundary struct {
	mux   *http.ServeMux
	rules map[string]Rule
}

// NewBoundary builds the boundary from Rules.
func NewBoundary() *Boundary {
	b := &Boundary{mux: http.NewServeMux(), rules: map[string]Rule{}}
	for _, r := range Rules() {
		p := r.Method + " " + r.Pattern
		b.rules[p] = r
		b.mux.Handle(p, http.NotFoundHandler())
	}
	return b
}

// Refusal reasons, the error codes both sides answer with.
const (
	CodeOutsideBoundary = "outside_data_boundary"
	CodeBadPath         = "bad_path"
)

// Classify returns the rule a request matches, or the refusal code. escapedPath is the request's
// path as sent (URL.EscapedPath): an encoded character could name one segment here and another
// upstream, so any is refused, as is a path that is not in its simplest form.
func (b *Boundary) Classify(method, escapedPath string) (Rule, string) {
	if strings.ContainsRune(escapedPath, '%') || escapedPath == "" || path.Clean(escapedPath) != escapedPath {
		return Rule{}, CodeBadPath
	}
	req := &http.Request{Method: method, URL: &url.URL{Path: escapedPath}, Host: "boundary.invalid", Header: http.Header{}}
	_, pattern := b.mux.Handler(req)
	r, ok := b.rules[pattern]
	if !ok {
		return Rule{}, CodeOutsideBoundary
	}
	return r, ""
}

// RoleCap is the lower of two roles; 0 when either is 0.
func RoleCap(a, b router.Role) router.Role {
	if a < b {
		return a
	}
	return b
}

// ParseRole reads a jurisdiction role: viewer or live_ops. Anything else, admin included, is 0: no
// role crosses a boundary as admin.
func ParseRole(s string) router.Role {
	switch s {
	case "viewer":
		return router.RoleViewer
	case "live_ops":
		return router.RoleLiveOps
	}
	return 0
}
