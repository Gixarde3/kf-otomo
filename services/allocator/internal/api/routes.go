// Package-level route table: every internal route the Allocator serves, with the service
// key role it admits.
//
// Routing is data rather than a series of Handle calls because the role split is a
// security property (design/14 §4.1: each route accepts one caller's key), and a
// property worth testing is one worth enumerating. Routes is the single source the mount
// helpers and the role matrix test both read, so a route added without a role — or a role
// widened by accident — fails a test rather than shipping.
package api

import (
	"log/slog"
	"net/http"
	"slices"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// Route is one internal route: the method-and-path pattern the ServerMux matches, the
// one role whose key it admits, and the handler behind it.
type Route struct {
	Pattern string
	Role    servicekey.Role
	Handler http.Handler
}

// RouteDeps is everything the full route table needs. The three groups are separate
// registries — the game-server store, the allocation store and the transport set — and
// the groups stay separately mountable, so the handler tests can mount one without
// standing up the others.
type RouteDeps struct {
	Servers     ServerStore
	Allocations AllocationStore
	Matches     MatchStore
	Issuer      TicketIssuer
	Transports  *transport.Registry
	Metrics     *metrics.Metrics
	Log         *slog.Logger
	// Rooms is the peer-hosted room store; nil when ALLOCATOR_P2P_ENABLED is off, which
	// leaves the room routes unmounted and every ticket a client claim.
	Rooms RoomStore
	// Subjects serves a player's export and erasure to Session (design/41). Nil leaves the
	// two subject routes unmounted.
	Subjects SubjectStore

	// Proxies is the gameplay proxy registry (design/39 §3); nil leaves its routes
	// unmounted.
	Proxies ProxyStore
}

// InternalRoutes returns every internal route this build serves.
//
// It exists for main, which mounts them in one call, and for the role matrix test, which
// needs the whole table rather than one group at a time.
func InternalRoutes(d RouteDeps) []Route {
	return slices.Concat(
		serverRoutes(d.Servers),
		allocationRoutes(d.Allocations, d.Rooms, d.Issuer, d.Transports, d.Metrics, d.Log),
		matchRoutes(d.Matches, d.Rooms, d.Issuer, d.Transports, d.Metrics, d.Log),
		roomRoutes(d.Rooms, d.Metrics, d.Log),
		rosterRoute(d.Matches, d.Rooms, rosterSigner(d.Issuer), nil, d.Log),
		matchHostRoute(d.Matches, d.Rooms, d.Log),
		subjectRoutes(d.Subjects, d.Log),
		proxyRoutes(d.Proxies, d.Log),
	)
}

// RegisterInternalRoutes mounts the whole table on mux, each route behind its role's
// key. Nothing else on the API listener authenticates: the catch-all 404 is added by the
// server after this runs.
func RegisterInternalRoutes(mux *http.ServeMux, keys *servicekey.Keys, d RouteDeps) {
	mount(mux, keys, InternalRoutes(d))
}

// mount registers routes behind the key check their role names. A nil handler would
// panic at the first request rather than here, so the table is expected to name one for
// every row; the tests exercise each route to prove it.
func mount(mux *http.ServeMux, keys *servicekey.Keys, routes []Route) {
	for _, route := range routes {
		mux.Handle(route.Pattern, keys.Require(route.Role, route.Handler))
	}
}
