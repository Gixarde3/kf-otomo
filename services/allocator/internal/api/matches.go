// Match allocation routes: what the Matchmaker calls to hold one server for a whole
// match, and to hand that hold back when the match cannot start.
//
// They are a sibling of the party allocation routes in allocations.go rather than a
// variant of them, because the two reserve different things. A party allocation is one
// party's players on a server and exists to mint per-player tickets; a match allocation
// is several parties on ONE server, which per-party calls cannot express — two calls can
// land on two servers and split one match between them (design/19 §7 D-M4, MA-2).
//
// The route name and the match-level reservation are design/19's: D-M4 settles
// POST /internal/matches and MA-2 gives it the shape, idempotency and a role of its own.
// This ticket serves the descriptor only; the per-player tickets MA-2 also asks for are
// deferred (see the README).
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/hostselect"
	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// MatchStore is the slice of the registry the match routes need. Like the other two
// store interfaces it is here so the wire mapping can be tested with a fake and the
// registry without a listener; pool.Pool satisfies it.
type MatchStore interface {
	ReserveMatch(ctx context.Context, req pool.MatchReservation) (pool.Allocation, bool, error)
	Release(ctx context.Context, allocationID string) error
	MatchTicketTarget(ctx context.Context, matchID string) (pool.TicketBinding, error)
	MatchAllocation(ctx context.Context, matchID string) (pool.AllocationInfo, error)
}

// pool.Pool is the production implementation.
var _ MatchStore = (*pool.Pool)(nil)

// matchRoutes are the routes the Matchmaker's key admits: reserve a server for a match,
// read what a match holds, release a reservation that will not be used, and mint one
// player's join ticket for a match that is live.
//
// Release is DELETE on the allocation rather than on the match because the id the
// reservation returned is the handle the caller holds; a match id would have to be
// resolved through a row the caller may already have lost track of, and a retried DELETE
// is a no-op by design. A ticket is asked for by match, because the match is what a
// reconnecting player is in, and the allocation behind it is this service's business.
func matchRoutes(store MatchStore, rooms RoomStore, issuer TicketIssuer, transports *transport.Registry, m *metrics.Metrics, log *slog.Logger) []Route {
	if log == nil {
		log = slog.Default()
	}
	return []Route{
		{
			Pattern: "POST /internal/matches",
			Role:    servicekey.RoleMatchmaker,
			Handler: handleReserveMatch(store, rooms, transports, m, log),
		},
		{
			Pattern: "GET /internal/matches/{match_id}",
			Role:    servicekey.RoleMatchmaker,
			Handler: handleGetMatch(store, log),
		},
		{
			Pattern: "DELETE /internal/allocations/{allocation_id}",
			Role:    servicekey.RoleMatchmaker,
			Handler: handleReleaseAllocation(store, log),
		},
		{
			Pattern: "POST /internal/matches/{match_id}/tickets",
			Role:    servicekey.RoleMatchmaker,
			Handler: handleMatchTicket(store, rooms, issuer, m, log),
		},
	}
}

// matchTicketResponse is one player's ticket for a match: the allocation it was signed for,
// so the caller can tell a ticket for a new allocation from one for the old, and when it
// expires.
type matchTicketResponse struct {
	AllocationID string    `json:"allocation_id"`
	Ticket       string    `json:"ticket"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// handleMatchTicket mints one player's join ticket for a live match (03-matchmaker R21):
// what a player who reconnects, or who missed match.found, joins with.
//
// The body is {player_id}, the same as the party route's. The ticket is signed for the
// match's live allocation and its server with the player as the subject, so the Gameplay
// Proxy and the game server check it exactly as they check a party's. 404 not_found is a
// match the Allocator never held, 409 allocation_ended one whose allocation is over.
func handleMatchTicket(store MatchStore, rooms RoomStore, issuer TicketIssuer, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req ticketRequest
		if !decodeBody(w, r, &req) {
			return
		}
		matchID := r.PathValue("match_id")
		if err := pool.ValidateMatchID(matchID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := pool.ValidatePlayerID(req.PlayerID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		binding, err := store.MatchTicketTarget(r.Context(), matchID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		ticket, expiresAt, ok := mintFor(w, r, rooms, issuer, m, log, req.PlayerID, binding, req.HostKey)
		if !ok {
			return
		}
		WriteJSON(w, http.StatusOK, matchTicketResponse{AllocationID: binding.AllocationID, Ticket: ticket, ExpiresAt: expiresAt})
	}
}

// matchRequest is the reserve body.
//
// match_id is the Matchmaker's, and opaque to the Allocator. player_count is the size the
// match is reserving for: the Matchmaker knows its parties and their sizes before it can
// name the players, and design/19 MA-1 makes a server's capacity its match size, so the
// count is what capacity is checked against. transport selects the kind of server the
// match is played on — a pool can hold proxied servers and room servers side by side —
// and an empty one means otomo-udp, the same default a registration uses.
type matchRequest struct {
	MatchID     string `json:"match_id"`
	PlayerCount int    `json:"player_count"`
	Transport   string `json:"transport"`
	// The design 31 fields (docs/p2p-wire-contract.md §7.1), all optional and meaningful for
	// transport p2p_host only: who may host, the policy override, the tie-breaking leader and
	// the transport to fall back to when nobody may host or the relay is full.
	FallbackTransport string                 `json:"fallback_transport,omitempty"`
	LeaderID          string                 `json:"leader_id,omitempty"`
	HostCandidates    []hostselect.Candidate `json:"host_candidates,omitempty"`
	HostPolicy        *hostselect.Override   `json:"host_policy,omitempty"`
	// Region is where the Matchmaker chose to play the match (design/43). Empty is this
	// Allocator's own region, which is also the only one it serves: one Allocator runs per
	// region, so a request for another is a routing mistake upstream and is refused with
	// 400 region_not_served rather than placed somewhere its players did not choose.
	Region string `json:"region,omitempty"`
}

// matchResponse is the reserve answer: the allocation's identity plus the descriptor the
// caller hands to a client.
//
// Descriptor is the whole of "where to connect" and is built by internal/transport, so a
// photon match and an otomo-udp one differ in what the module renders and not in what
// this handler does. There are no tickets: a match allocation is made before the
// Matchmaker has a roster, and the per-player claim MA-2 adds belongs with that roster.
type matchResponse struct {
	AllocationID string               `json:"allocation_id"`
	MatchID      string               `json:"match_id"`
	ServerID     string               `json:"server_id"`
	Status       string               `json:"status"`
	PlayerCount  int                  `json:"player_count"`
	Descriptor   transport.Descriptor `json:"descriptor"`
	ExpiresAt    time.Time            `json:"expires_at"`
	// HostPlayerID is the chosen host of a p2p_host room, also in the descriptor.
	HostPlayerID string `json:"host_player_id,omitempty"`
}

// handleReserveMatch reserves a server for a match and answers with its descriptor.
//
// The refusals are deliberately distinguishable, because a matcher retries some of them
// and not others: an unknown transport name is a 400 with its own code — no pool change
// will ever make it work — while a known transport with no free server is a 503
// no_capacity that a retry can fix. A match id that is not a UUID is a 400 naming the
// field.
func handleReserveMatch(store MatchStore, rooms RoomStore, transports *transport.Registry, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		result := metrics.ResultError
		defer func() { m.RecordAllocation(result, time.Since(start)) }()

		var req matchRequest
		if !decodeBody(w, r, &req) {
			result = metrics.ResultInvalid
			return
		}
		if err := pool.ValidateMatchRequest(req.MatchID, req.PlayerCount); err != nil {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		// The transport is checked against this deployment's modules, not against a list
		// in the pool: a name this build does not serve can never be satisfied, so it is
		// refused before a reservation is attempted.
		module, ok := transports.Lookup(req.Transport)
		if !ok {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "unknown_transport",
				"transport "+req.Transport+" is not one this allocator serves (serves: "+transports.NameList()+")")
			return
		}

		if req.Region != "" && !pool.ValidRegion(req.Region) {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "region must be 1-63 lowercase letters, digits and dashes")
			return
		}
		if req.Region != "" && req.Region != transports.Region() {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "region_not_served",
				"this allocator serves region "+transports.Region()+", not "+req.Region)
			return
		}

		res := pool.MatchReservation{
			MatchID:     req.MatchID,
			PlayerCount: req.PlayerCount,
			Transport:   module.Name(),
			Region:      req.Region,
		}
		if module.Name() == transport.P2PHost {
			res.Host = pool.HostRequest{
				Candidates: req.HostCandidates, Policy: req.HostPolicy,
				LeaderID: strings.ToLower(req.LeaderID), Fallback: req.FallbackTransport,
			}
			if !validFallback(w, r, transports, req.FallbackTransport) {
				result = metrics.ResultInvalid
				return
			}
			if err := pool.ValidateHostRequest(res.Host, nil, req.PlayerCount); err != nil {
				result = metrics.ResultInvalid
				WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
				return
			}
		} else if len(req.HostCandidates) > 0 || req.HostPolicy != nil || req.FallbackTransport != "" || req.LeaderID != "" {
			result = metrics.ResultInvalid
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "host_candidates, host_policy, leader_id and fallback_transport are for transport p2p_host only")
			return
		}

		alloc, created, err := store.ReserveMatch(r.Context(), res)
		if module.Name() == transport.P2PHost {
			recordRoomOutcome(m, err, alloc)
		}
		if err != nil {
			result = matchResult(err)
			logNoHost(r, log, err)
			writeMatchError(w, r, err, log)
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
		WriteJSON(w, status, matchResponse{
			AllocationID: alloc.AllocationID,
			MatchID:      req.MatchID,
			ServerID:     alloc.ServerID,
			Status:       alloc.Status,
			PlayerCount:  req.PlayerCount,
			Descriptor:   descriptor,
			ExpiresAt:    alloc.ExpiresAt,
			HostPlayerID: alloc.HostPlayerID,
		})
	}
}

// handleGetMatch answers the allocation a match holds, live or ended, in the shape GET
// /internal/allocations/{allocation_id} answers one. It is the Matchmaker's repair read
// (03-matchmaker §7.4, R20): 404 not_found is a match this Allocator never held, which is a
// different fact from one whose allocation has ended.
func handleGetMatch(store MatchStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		matchID := r.PathValue("match_id")
		if err := pool.ValidateMatchID(matchID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		info, err := store.MatchAllocation(r.Context(), matchID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		WriteJSON(w, http.StatusOK, info)
	}
}

// handleReleaseAllocation ends a reservation early and frees its server. The id comes
// from the path and is validated here so a non-UUID is a 400 rather than a Postgres cast
// error logged as a 500. A retried release of an allocation that already ended is 204,
// not 404: the caller's intent still holds, and a lost response must not turn a retry
// into an error.
func handleReleaseAllocation(store MatchStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allocationID := r.PathValue("allocation_id")
		if err := pool.ValidateAllocationID(allocationID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := store.Release(r.Context(), allocationID); err != nil {
			writeMatchError(w, r, err, log)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// matchResult maps the store's sentinels onto the allocation result label. Anything else
// — including the errors writeMatchError renders as a generic 500 — is "error".
func matchResult(err error) string {
	switch {
	case errors.Is(err, pool.ErrNoCapacity):
		return metrics.ResultNoCapacity
	case errors.Is(err, pool.ErrMatchConflict):
		return metrics.ResultConflict
	case errors.Is(err, pool.ErrNoHost):
		return metrics.ResultNoHost
	default:
		return metrics.ResultError
	}
}

// writeMatchError maps a match store error onto the COM-5 envelope. The codes are the
// caller's decision points: no_capacity is worth retrying, match_conflict is a client
// bug, unknown_transport was refused before this point, and anything else is logged in
// full and answered with a generic 500 so a database error cannot leak through.
func writeMatchError(w http.ResponseWriter, r *http.Request, err error, log *slog.Logger) {
	switch {
	case errors.Is(err, pool.ErrNoCapacity):
		WriteError(w, r, http.StatusServiceUnavailable, "no_capacity", "no free game server of that transport has enough capacity")
	case errors.Is(err, pool.ErrMatchConflict):
		WriteError(w, r, http.StatusConflict, "match_conflict", "match already holds a server for a different size or transport")
	case errors.Is(err, pool.ErrNoHost):
		WriteError(w, r, http.StatusConflict, "no_host", "no candidate may host this match and no fallback transport was named")
	case errors.Is(err, pool.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "allocation not found")
	default:
		log.ErrorContext(r.Context(), "match allocation request failed",
			slog.Any("error", err),
			slog.String("request_id", RequestID(r.Context())),
		)
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
	}
}
