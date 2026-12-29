// Peer-hosted room routes (design 31; docs/p2p-wire-contract.md §7).
//
// Two halves. The relay's routes, behind the Gameplay Proxy's key: a batched heartbeat that
// keeps rooms alive and activates them, the room's end, and the presence events design 32
// will read. And the host-claim decision the two tickets routes share: a room's host gets a
// host claim bound to the key it presents, never a client claim, and nobody else gets one.
//
// Every room route is mounted only when the Allocator runs with ALLOCATOR_P2P_ENABLED, which
// is what RouteDeps.Rooms being non-nil means.
package api

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/token"
	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// RoomStore is the slice of the registry peer-hosted rooms need. pool.Pool satisfies it.
type RoomStore interface {
	AllocateParty(ctx context.Context, req pool.PartyRequest) (pool.Allocation, bool, error)
	HostOf(ctx context.Context, allocationID string) (transportName, hostPlayerID string, err error)
	RoomHeartbeat(ctx context.Context, r pool.RelayReport) ([]string, error)
	RoomEnded(ctx context.Context, roomID, reason string) error
	RecordRoomEvents(ctx context.Context, events []pool.RoomEvent) error
}

var _ RoomStore = (*pool.Pool)(nil)

// HostIssuer mints a host claim. token.Issuer implements it; a TicketIssuer that does not
// cannot serve a room's host, which the tickets routes answer as a 500 wiring fault.
type HostIssuer interface {
	IssueHost(playerID, allocationID, serverID string, bind token.Bind, jkt string) (string, time.Time, error)
}

var _ HostIssuer = (*token.Issuer)(nil)

// maxRoomBodyBytes bounds a relay body: a heartbeat lists at most a few dozen rooms and an
// event batch at most 256 events.
const maxRoomBodyBytes = 256 << 10

// roomRoutes are the relay's routes, behind the proxy key.
func roomRoutes(rooms RoomStore, m *metrics.Metrics, log *slog.Logger) []Route {
	if rooms == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return []Route{
		{Pattern: "POST /internal/rooms/heartbeat", Role: servicekey.RoleProxy, Handler: handleRoomHeartbeat(rooms, m, log)},
		{Pattern: "POST /internal/rooms/events", Role: servicekey.RoleProxy, Handler: handleRoomEvents(rooms, m, log)},
		{Pattern: "POST /internal/rooms/{room_id}/ended", Role: servicekey.RoleProxy, Handler: handleRoomEnded(rooms, m, log)},
	}
}

// heartbeatAnswer lists the reported rooms the Allocator no longer holds. Ended is never
// null, so the relay iterates it without a nil check.
type heartbeatAnswer struct {
	Ended []string `json:"ended"`
}

func handleRoomHeartbeat(rooms RoomStore, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req pool.RelayReport
		if !decodeBodyLimit(w, r, &req, maxRoomBodyBytes) {
			m.RecordP2PHeartbeat(metrics.HeartbeatInvalid)
			return
		}
		if err := pool.ValidateRelayReport(req); err != nil {
			m.RecordP2PHeartbeat(metrics.HeartbeatInvalid)
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		ended, err := rooms.RoomHeartbeat(r.Context(), req)
		if err != nil {
			m.RecordP2PHeartbeat(metrics.HeartbeatError)
			log.ErrorContext(r.Context(), "relay heartbeat failed", slog.Any("error", err),
				slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		m.RecordP2PHeartbeat(metrics.HeartbeatOK)
		if ended == nil {
			ended = []string{}
		}
		WriteJSON(w, http.StatusOK, heartbeatAnswer{Ended: ended})
	}
}

type roomEndedRequest struct {
	Reason string `json:"reason"`
}

func handleRoomEnded(rooms RoomStore, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req roomEndedRequest
		if !decodeBody(w, r, &req) {
			return
		}
		roomID := r.PathValue("room_id")
		if !transport.IsRoomID(roomID) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "room_id "+roomID+" is not a room id")
			return
		}
		if req.Reason != pool.RoomEndedNormally && req.Reason != pool.RoomHostLost {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "reason must be ended or host_lost")
			return
		}
		err := rooms.RoomEnded(r.Context(), roomID, req.Reason)
		switch {
		case err == nil:
			m.RecordP2PRoomEnd(req.Reason)
			log.InfoContext(r.Context(), "room ended", slog.String("room_id", roomID), slog.String("reason", req.Reason))
			w.WriteHeader(http.StatusNoContent)
		case errors.Is(err, pool.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "not_found", "no such room")
		case errors.Is(err, pool.ErrNotRoom):
			WriteError(w, r, http.StatusConflict, "not_p2p", "that server is not a p2p_host room")
		default:
			log.ErrorContext(r.Context(), "ending a room failed", slog.Any("error", err),
				slog.String("room_id", roomID), slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
		}
	}
}

type roomEventsRequest struct {
	Events []pool.RoomEvent `json:"events"`
}

func handleRoomEvents(rooms RoomStore, m *metrics.Metrics, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req roomEventsRequest
		if !decodeBodyLimit(w, r, &req, maxRoomBodyBytes) {
			return
		}
		if err := pool.ValidateRoomEvents(req.Events); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := rooms.RecordRoomEvents(r.Context(), req.Events); err != nil {
			log.ErrorContext(r.Context(), "recording room events failed", slog.Any("error", err),
				slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		for _, e := range req.Events {
			m.RecordP2PEvent(e.Type)
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

// hostKeyThumbprint decodes a host_key (base64url, unpadded, 32 raw bytes) into its RFC 7638
// thumbprint, the value a host claim's cnf.jkt carries.
func hostKeyThumbprint(raw string) (string, bool) {
	key, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return "", false
	}
	return token.Thumbprint(ed25519.PublicKey(key)), true
}

// mintFor answers one tickets-route request: a host claim for a room's host presenting a
// key, a client claim for everyone else, and the contract's refusals in between. It writes
// the error itself and reports false when it did. A nil rooms store means p2p is off, so a
// host_key is refused as not_p2p and every claim is a client claim, exactly as before.
// Every claim names the proxy the allocation is bound to (binding.ProxyID), so it is
// valid at that proxy only.
func mintFor(w http.ResponseWriter, r *http.Request, rooms RoomStore, issuer TicketIssuer, m *metrics.Metrics, log *slog.Logger,
	playerID string, binding pool.TicketBinding, hostKey string) (string, time.Time, bool) {
	allocationID, serverID := binding.AllocationID, binding.ServerID
	bind := token.Bind{ProxyID: binding.ProxyID, Region: binding.ProxyRegion}
	if hostKey != "" {
		if _, ok := hostKeyThumbprint(hostKey); !ok {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "host_key must be the base64url (unpadded) 32-byte Ed25519 public key")
			return "", time.Time{}, false
		}
	}
	var transportName, host string
	if rooms != nil {
		var err error
		transportName, host, err = rooms.HostOf(r.Context(), allocationID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return "", time.Time{}, false
		}
	}
	isRoom := transportName == transport.P2PHost
	switch {
	case hostKey != "" && !isRoom:
		m.RecordP2PHostClaim(metrics.HostClaimNotP2P)
		WriteError(w, r, http.StatusConflict, "not_p2p", "host_key is only for a p2p_host match")
		return "", time.Time{}, false
	case isRoom && hostKey != "" && !strings.EqualFold(playerID, host):
		m.RecordP2PHostClaim(metrics.HostClaimNotHost)
		WriteError(w, r, http.StatusForbidden, "not_host", "you are not this room's host")
		return "", time.Time{}, false
	case isRoom && hostKey == "" && strings.EqualFold(playerID, host):
		m.RecordP2PHostClaim(metrics.HostClaimKeyRequired)
		WriteError(w, r, http.StatusConflict, "host_key_required", "the room's host must send host_key and gets a host claim")
		return "", time.Time{}, false
	}

	var ticket string
	var expiresAt time.Time
	var err error
	if isRoom && hostKey != "" {
		hi, ok := issuer.(HostIssuer)
		if !ok {
			err = errors.New("the ticket issuer cannot mint host claims")
		} else {
			jkt, _ := hostKeyThumbprint(hostKey)
			ticket, expiresAt, err = hi.IssueHost(strings.ToLower(playerID), allocationID, serverID, bind, jkt)
		}
		if err == nil {
			m.RecordP2PHostClaim(metrics.HostClaimIssued)
		}
	} else {
		ticket, expiresAt, err = issuer.Issue(strings.ToLower(playerID), allocationID, serverID, bind)
	}
	if err != nil {
		log.ErrorContext(r.Context(), "minting a join ticket failed",
			slog.Any("error", err),
			slog.String("allocation_id", allocationID),
			slog.String("request_id", RequestID(r.Context())),
		)
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
		return "", time.Time{}, false
	}
	return ticket, expiresAt, true
}
