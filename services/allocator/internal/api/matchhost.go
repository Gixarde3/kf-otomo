// Who hosted a peer-hosted match: the one fact Patch needs to decide whether a player may
// upload that match's replay.
//
// A p2p_host match's only copy of the replay is on the host's machine, so the host uploads it.
// Patch must not take the uploader's word for being the host, and it must not learn the
// answer from a table it does not own, so it asks the service that chose the host. The route is
// read-only, answers about one match, and carries no secret: the host's id is already in the
// signed roster every player of the match holds.
package api

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// matchHostResponse is what GET /internal/matches/{match_id}/host answers. It is the same
// whether the match is live or over, because a replay is uploaded after the match ends.
type matchHostResponse struct {
	MatchID      string     `json:"match_id"`
	Transport    string     `json:"transport"`
	HostPlayerID string     `json:"host_player_id"`
	Status       string     `json:"status"`
	Room         string     `json:"room"`
	CreatedAt    time.Time  `json:"created_at"`
	EndedAt      *time.Time `json:"ended_at"`
}

// matchHostRoute is mounted with the room routes: without ALLOCATOR_P2P_ENABLED there are no
// hosts to name.
func matchHostRoute(store MatchStore, rooms RoomStore, log *slog.Logger) []Route {
	if rooms == nil || store == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return []Route{{
		Pattern: "GET /internal/matches/{match_id}/host",
		Role:    servicekey.RolePatch,
		Handler: handleMatchHost(store, rooms, log),
	}}
}

// handleMatchHost serves GET /internal/matches/{match_id}/host. 400 invalid_request for a match
// id that is not a UUID, 404 not_found for a match the Allocator never held, 409 not_p2p for a
// match that is not on a peer-hosted room and 409 no_host for a room with no host chosen yet.
// An ended match is answered normally: Status says so.
func handleMatchHost(store MatchStore, rooms RoomStore, log *slog.Logger) http.HandlerFunc {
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
		transportName, host, err := rooms.HostOf(r.Context(), info.AllocationID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		if transportName != "p2p_host" {
			WriteError(w, r, http.StatusConflict, "not_p2p", "the match was not placed on a peer-hosted room")
			return
		}
		if host == "" {
			WriteError(w, r, http.StatusConflict, "no_host", "the room has no host")
			return
		}
		WriteJSON(w, http.StatusOK, matchHostResponse{
			MatchID:      strings.ToLower(matchID),
			Transport:    transportName,
			HostPlayerID: strings.ToLower(host),
			Status:       info.Status,
			Room:         info.ServerID,
			CreatedAt:    info.CreatedAt,
			EndedAt:      info.EndedAt,
		})
	}
}
