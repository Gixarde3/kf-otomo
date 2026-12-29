// Allocation routes: the endpoints Session calls to place a party on a game server,
// look an allocation up, and re-mint a player's join ticket. They are the Session-side
// counterpart to the game-server registry in servers.go, and every one of them is
// behind the session service key.
//
// The HTTP layer owns two things the registry deliberately does not: the Gameplay
// Proxy's public address (a deployment fact) and ticket issuance (a signing key). It
// therefore assembles the create response itself, minting tickets only after the
// reservation has committed.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/hostselect"
	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/token"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// AllocationStore is the slice of the registry the allocation routes need. It is an
// interface so the request/response mapping can be tested with a fake and the registry
// can be tested without a listener; pool.Pool satisfies it.
type AllocationStore interface {
	Allocate(ctx context.Context, partyID, leaderID string, playerIDs []string) (pool.Allocation, bool, error)
	Get(ctx context.Context, id string) (pool.AllocationInfo, error)
	Latest(ctx context.Context, partyID string) (pool.AllocationInfo, error)
	TicketTarget(ctx context.Context, allocationID, playerID string) (pool.TicketBinding, error)
}

// TicketIssuer mints one player's join ticket for an allocation on a server, presentable
// at bind's proxy only (none for an allocation made without the proxy registry) and
// naming that proxy's region.
// token.Issuer is the production implementation; the interface exists so the handlers
// can be exercised without signing keys.
type TicketIssuer interface {
	Issue(playerID, allocationID, serverID string, bind token.Bind) (string, time.Time, error)
}

// The production implementations. The assertions keep the interfaces and what main
// passes to them from drifting apart without waiting for the wiring to fail to build.
var (
	_ AllocationStore = (*pool.Pool)(nil)
	_ TicketIssuer    = (*token.Issuer)(nil)
)

// allocationResponse is the create-allocation body.
//
// Descriptor is what a client connects with (design/22 §2.2): the transport, the region,
// and that transport's target. Address and Port are its otomo-udp projection, kept because
// a client written before the descriptor reads nothing else — and omitted for a transport
// where the Gameplay Proxy is not in the path, because there is no proxy address to give
// and a stale one would be worse than none. Tickets maps each normalised player id to a
// freshly signed claim; the claim is the per-player credential, which is why the descriptor
// carries none.
type allocationResponse struct {
	AllocationID string               `json:"allocation_id"`
	ServerID     string               `json:"server_id"`
	Status       string               `json:"status"`
	Address      string               `json:"address,omitempty"`
	Port         int                  `json:"port,omitempty"`
	Descriptor   transport.Descriptor `json:"descriptor"`
	ExpiresAt    time.Time            `json:"expires_at"`
	Tickets      map[string]string    `json:"tickets"`
	// HostPlayerID is the chosen host of a p2p_host room; its ticket is not in Tickets.
	HostPlayerID string `json:"host_player_id,omitempty"`
}

// ticketResponse is the re-issued-ticket body for one player.
type ticketResponse struct {
	Ticket    string    `json:"ticket"`
	ExpiresAt time.Time `json:"expires_at"`
}

// RegisterAllocationRoutes mounts the four Session-facing allocation routes on mux, each
// behind the session key. The table is allocationRoutes, which InternalRoutes reuses so
// the role split is testable as data.
func RegisterAllocationRoutes(mux *http.ServeMux, keys *servicekey.Keys, store AllocationStore, issuer TicketIssuer, transports *transport.Registry, m *metrics.Metrics, log *slog.Logger) {
	mount(mux, keys, allocationRoutes(store, nil, issuer, transports, m, log))
}

// allocationRoutes is the party allocation group: reserve a server for one party, read an
// allocation back by id, read a party's latest, and re-mint one player's ticket.
//
// transports is the set of modules this Allocator serves, holding the Gameplay Proxy's
// public address as part of the otomo-udp module, and the region every descriptor is
// stamped with. It is the only thing the handlers need to answer "where does this client
// connect": a transport added to that registry needs no change here. issuer mints the
// per-player tickets. log is used only for unexpected store, issuer or module failures,
// which are answered with a generic 500. A nil log falls back to slog.Default, matching
// the server's own defaulting. m records the create route's outcome and handling time and
// may be nil.
func allocationRoutes(store AllocationStore, rooms RoomStore, issuer TicketIssuer, transports *transport.Registry, m *metrics.Metrics, log *slog.Logger) []Route {
	if log == nil {
		log = slog.Default()
	}

	return []Route{
		{
			Pattern: "POST /internal/allocations",
			Role:    servicekey.RoleSession,
			Handler: handleAllocate(store, rooms, issuer, transports, m, log),
		},
		{
			Pattern: "GET /internal/allocations/{allocation_id}",
			Role:    servicekey.RoleSession,
			Handler: handleGetAllocation(store, log),
		},
		{
			Pattern: "GET /internal/allocations",
			Role:    servicekey.RoleSession,
			Handler: handleLatestAllocation(store, log),
		},
		{
			Pattern: "POST /internal/allocations/{allocation_id}/tickets",
			Role:    servicekey.RoleSession,
			Handler: handleAllocationTicket(store, rooms, issuer, m, log),
		},
	}
}

// allocateRequest is the create-allocation body. Its json tags are the wire field
// names, which is what lets decodeBody report a misspelling by name.
type allocateRequest struct {
	PartyID   string   `json:"party_id"`
	PlayerIDs []string `json:"player_ids"`
	// LeaderID is optional: the party leader, one of PlayerIDs. The game server makes
	// that player its lobby host.
	LeaderID string `json:"leader_id"`
	// The design 31 fields, all optional (docs/p2p-wire-contract.md §7.1). Transport
	// restricts the pick to one transport; absent keeps the old "any free server".
	Transport         string                 `json:"transport,omitempty"`
	FallbackTransport string                 `json:"fallback_transport,omitempty"`
	HostCandidates    []hostselect.Candidate `json:"host_candidates,omitempty"`
	HostPolicy        *hostselect.Override   `json:"host_policy,omitempty"`
}

// handleAllocate reserves a server for a party and returns the connection descriptor plus
// one ticket per player.
//
// The body is validated here as well as in the store, so a bad request is a 400 naming
// the field rather than a 500 from Postgres; the store re-checks for direct callers.
// A 201 means a fresh reservation, a 200 an idempotent retry, and both carry new
// tickets because a stateless ticket is cheaper to mint than to look up.
//
// The descriptor comes from the module the reserved server's record names, so this is one
// code path for every transport: a proxied placement and a room server differ in what the
// module answers, not in what the handler does. A room's host gets no ticket here: the
// host must present its key on the tickets route and gets a host claim.
//
// The outcome and the handler's wall time are recorded on the deferred return, so a
// body that never parses is still counted as invalid rather than vanishing.
func handleAllocate(store AllocationStore, rooms RoomStore, issuer TicketIssuer, transports *transport.Registry, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// result defaults to error so an unclassified path is still counted.
		result := metrics.ResultError
		defer func() { m.RecordAllocation(result, time.Since(start)) }()

		var req allocateRequest
		if !decodeBody(w, r, &req) {
			result = metrics.ResultInvalid
			return
		}
		players, err := pool.ValidateAllocationRequest(req.PartyID, req.PlayerIDs)
		if err != nil {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		leader, err := pool.ValidateLeader(req.LeaderID, players)
		if err != nil {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		extended := req.Transport != "" || req.FallbackTransport != "" || len(req.HostCandidates) > 0 || req.HostPolicy != nil
		var alloc pool.Allocation
		var created bool
		if !extended {
			alloc, created, err = store.Allocate(r.Context(), req.PartyID, leader, players)
		} else {
			preq, ok := partyRequest(w, r, rooms, transports, req, leader, players)
			if !ok {
				result = metrics.ResultInvalid
				return
			}
			alloc, created, err = rooms.AllocateParty(r.Context(), preq)
			if preq.Transport == transport.P2PHost {
				recordRoomOutcome(m, err, alloc)
			}
		}
		if err != nil {
			result = allocationResult(err)
			logNoHost(r, log, err)
			writeAllocationError(w, r, err, log)
			return
		}

		ticketed := players
		if alloc.HostPlayerID != "" {
			ticketed = slices.DeleteFunc(slices.Clone(players), func(id string) bool { return id == alloc.HostPlayerID })
		}
		tickets, err := issueTickets(issuer, ticketed, alloc)
		if err != nil {
			// The reservation is already committed and cannot be undone by a failed
			// signing operation, so this is an error to report, not to roll back.
			log.ErrorContext(r.Context(), "issuing join tickets failed",
				slog.Any("error", err),
				slog.String("allocation_id", alloc.AllocationID),
				slog.String("request_id", RequestID(r.Context())),
			)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}

		descriptor, ok := describePlacement(w, r, transports, alloc, log)
		if !ok {
			return
		}

		if created {
			result = metrics.ResultCreated
		} else {
			result = metrics.ResultExisting
		}
		status := http.StatusCreated
		if !created {
			status = http.StatusOK
		}
		resp := allocationResponse{
			AllocationID: alloc.AllocationID,
			ServerID:     alloc.ServerID,
			Status:       alloc.Status,
			Descriptor:   descriptor,
			ExpiresAt:    alloc.ExpiresAt,
			Tickets:      tickets,
			HostPlayerID: alloc.HostPlayerID,
		}
		// The pre-descriptor pair, for a client that reads nothing else. It is the
		// otomo-udp module's endpoint and nothing more: a transport the proxy is not
		// in has no proxy address to offer, and inventing one would send an old client
		// to a port that forwards nowhere.
		if descriptor.Endpoint != nil {
			resp.Address = descriptor.Endpoint.Address
			resp.Port = descriptor.Endpoint.Port
		}
		WriteJSON(w, status, resp)
	}
}

// partyRequest validates the design 31 fields of a party allocation and builds the store
// request, answering the request itself when they are refused. A transport this deployment
// does not serve (p2p_host with the flag off included) is 400 unknown_transport, the same
// refusal the match route gives.
func partyRequest(w http.ResponseWriter, r *http.Request, rooms RoomStore, transports *transport.Registry,
	req allocateRequest, leader string, players []string) (pool.PartyRequest, bool) {
	name := req.Transport
	if name != "" {
		module, ok := transports.Lookup(name)
		if !ok {
			WriteError(w, r, http.StatusBadRequest, "unknown_transport",
				"transport "+name+" is not one this allocator serves (serves: "+transports.NameList()+")")
			return pool.PartyRequest{}, false
		}
		name = module.Name()
	}
	if rooms == nil {
		WriteError(w, r, http.StatusBadRequest, "unknown_transport",
			"transport selection on party allocations needs ALLOCATOR_P2P_ENABLED (serves: "+transports.NameList()+")")
		return pool.PartyRequest{}, false
	}
	host := pool.HostRequest{Candidates: req.HostCandidates, Policy: req.HostPolicy, LeaderID: leader, Fallback: req.FallbackTransport}
	if name != transport.P2PHost {
		if len(req.HostCandidates) > 0 || req.HostPolicy != nil || req.FallbackTransport != "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "host_candidates, host_policy and fallback_transport are for transport p2p_host only")
			return pool.PartyRequest{}, false
		}
		return pool.PartyRequest{PartyID: req.PartyID, LeaderID: leader, PlayerIDs: players, Transport: name}, true
	}
	if !validFallback(w, r, transports, req.FallbackTransport) {
		return pool.PartyRequest{}, false
	}
	if err := pool.ValidateHostRequest(host, players, len(players)); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
		return pool.PartyRequest{}, false
	}
	return pool.PartyRequest{PartyID: req.PartyID, LeaderID: leader, PlayerIDs: players, Transport: name, Host: host}, true
}

// validFallback refuses a fallback transport this deployment does not serve.
func validFallback(w http.ResponseWriter, r *http.Request, transports *transport.Registry, name string) bool {
	if name == "" {
		return true
	}
	if _, ok := transports.Lookup(name); !ok || name == transport.P2PHost {
		WriteError(w, r, http.StatusBadRequest, "unknown_transport",
			"fallback_transport "+name+" is not a transport this allocator can fall back to (serves: "+transports.NameList()+")")
		return false
	}
	return true
}

// recordRoomOutcome counts one p2p_host reservation by what it became.
func recordRoomOutcome(m *metrics.Metrics, err error, alloc pool.Allocation) {
	switch {
	case err == nil && alloc.Transport == transport.P2PHost:
		m.RecordP2PRoom(metrics.P2PCreated)
	case err == nil:
		m.RecordP2PRoom(metrics.P2PFallback)
	case errors.Is(err, pool.ErrNoHost):
		m.RecordP2PRoom(metrics.P2PNoHost)
	case errors.Is(err, pool.ErrNoCapacity):
		m.RecordP2PRoom(metrics.P2PNoCapacity)
	}
}

// logNoHost logs why every candidate was refused; the answer itself names nobody.
func logNoHost(r *http.Request, log *slog.Logger, err error) {
	var nh *pool.NoHostError
	if errors.As(err, &nh) {
		log.InfoContext(r.Context(), "no eligible host", slog.Any("refused", nh.Refused),
			slog.String("request_id", RequestID(r.Context())))
	}
}

// describePlacement asks the module that serves the placement for its connection
// descriptor and answers the request itself when it cannot.
//
// A registered server always names a transport this Allocator serves, so a refusal here
// means the deployment dropped a module while records of that transport were still in the
// pool. That is a wiring fault: it is logged in full and answered with a generic 500 rather
// than with a descriptor that would send the client somewhere that cannot admit it.
func describePlacement(w http.ResponseWriter, r *http.Request, transports *transport.Registry, alloc pool.Allocation, log *slog.Logger) (transport.Descriptor, bool) {
	descriptor, err := transports.Descriptor(transport.Placement{
		ServerID:     alloc.ServerID,
		Transport:    alloc.Transport,
		Target:       alloc.Endpoint,
		HostPlayerID: alloc.HostPlayerID,
		Proxy:        alloc.Proxy,
	})
	if err != nil {
		log.ErrorContext(r.Context(), "building the connection descriptor failed",
			slog.Any("error", err),
			slog.String("allocation_id", alloc.AllocationID),
			slog.String("server_id", alloc.ServerID),
			slog.String("transport", alloc.Transport),
			slog.String("request_id", RequestID(r.Context())),
		)
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
		return transport.Descriptor{}, false
	}
	return descriptor, true
}

// allocationResult maps the store's create sentinels onto the result label. Anything
// else — including the errors writeAllocationError renders as a generic 500 — is
// "error".
func allocationResult(err error) string {
	switch {
	case errors.Is(err, pool.ErrNoCapacity):
		return metrics.ResultNoCapacity
	case errors.Is(err, pool.ErrAllocationConflict):
		return metrics.ResultConflict
	case errors.Is(err, pool.ErrNoHost):
		return metrics.ResultNoHost
	default:
		return metrics.ResultError
	}
}

// issueTickets mints one ticket per normalised player id. A partial failure abandons
// the whole map rather than returning the tickets already signed: a response missing
// one player's ticket would silently leave that player unable to join.
func issueTickets(issuer TicketIssuer, players []string, alloc pool.Allocation) (map[string]string, error) {
	tickets := make(map[string]string, len(players))
	var bind token.Bind
	if alloc.Proxy != nil {
		bind = token.Bind{ProxyID: alloc.Proxy.ID, Region: alloc.Proxy.Region}
	}
	for _, playerID := range players {
		ticket, _, err := issuer.Issue(playerID, alloc.AllocationID, alloc.ServerID, bind)
		if err != nil {
			return nil, err
		}
		tickets[playerID] = ticket
	}
	return tickets, nil
}

// handleGetAllocation returns one allocation, live or ended. The id is validated here
// so a non-UUID is a 400 rather than a Postgres cast error logged as a 500.
func handleGetAllocation(store AllocationStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("allocation_id")
		if err := pool.ValidateAllocationID(id); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		info, err := store.Get(r.Context(), id)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		WriteJSON(w, http.StatusOK, info)
	}
}

// handleLatestAllocation returns a party's latest allocation, which is Session's
// repair path when it missed an end callback. party_id is required and validated here
// so a missing or malformed one is a clean 400.
func handleLatestAllocation(store AllocationStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		partyID := r.URL.Query().Get("party_id")
		if partyID == "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "party_id is required")
			return
		}
		if err := pool.ValidatePartyID(partyID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		info, err := store.Latest(r.Context(), partyID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		WriteJSON(w, http.StatusOK, info)
	}
}

// ticketRequest is the re-issue body. The allocation id comes from the path, so the
// body names only the player.
type ticketRequest struct {
	PlayerID string `json:"player_id"`
	// HostKey is the host's Ed25519 public key (base64url, unpadded), sent only by the
	// host of a p2p_host room, who gets a host claim bound to it.
	HostKey string `json:"host_key,omitempty"`
}

// handleAllocationTicket re-mints one player's ticket for a live allocation. The store
// decides membership and liveness, so an unknown allocation or a player who was never
// in it is a 404 and a spent allocation is a 409.
func handleAllocationTicket(store AllocationStore, rooms RoomStore, issuer TicketIssuer, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req ticketRequest
		if !decodeBody(w, r, &req) {
			return
		}
		allocationID := r.PathValue("allocation_id")
		if err := pool.ValidateAllocationID(allocationID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := pool.ValidatePlayerID(req.PlayerID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		binding, err := store.TicketTarget(r.Context(), allocationID, req.PlayerID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}

		// Normalise the subject so the ticket matches the canonical player id the
		// allocation stored, whatever case the caller sent.
		ticket, expiresAt, ok := mintFor(w, r, rooms, issuer, m, log, req.PlayerID, binding, req.HostKey)
		if !ok {
			return
		}
		WriteJSON(w, http.StatusOK, ticketResponse{Ticket: ticket, ExpiresAt: expiresAt})
	}
}

// writeAllocationError maps an allocation store error onto the COM-5 envelope. Only
// the four exported sentinels have a client-facing meaning; anything else is logged in
// full and answered with a generic 500 so a database error cannot leak through the
// response.
func writeAllocationError(w http.ResponseWriter, r *http.Request, err error, log *slog.Logger) {
	switch {
	case errors.Is(err, pool.ErrNoCapacity):
		WriteError(w, r, http.StatusServiceUnavailable, "no_capacity", "no game server with enough capacity is available")
	case errors.Is(err, pool.ErrAllocationConflict):
		WriteError(w, r, http.StatusConflict, "allocation_conflict", "party already has a live allocation with a different player set")
	case errors.Is(err, pool.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "allocation not found")
	case errors.Is(err, pool.ErrAllocationEnded):
		WriteError(w, r, http.StatusConflict, "allocation_ended", "allocation is not live")
	case errors.Is(err, pool.ErrNoHost):
		WriteError(w, r, http.StatusConflict, "no_host", "no player in the party may host this match")
	default:
		log.ErrorContext(r.Context(), "allocation request failed",
			slog.Any("error", err),
			slog.String("request_id", RequestID(r.Context())),
		)
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
	}
}
