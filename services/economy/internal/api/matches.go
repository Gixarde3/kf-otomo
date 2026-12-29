// Package api: the match-claim write side of T1.

package api

import (
	"context"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// ClaimWriter is the one method this route needs from the store: record that a player was in a
// match. It is an interface so the handler can be tested without Postgres, and so the claim
// source stays the store's business rather than the API's.
type ClaimWriter interface {
	ObserveMatch(ctx context.Context, c store.MatchClaim) error
}

// matchBody is the body of POST /internal/economy/matches.
//
// One match, many players: a match is a single fact, and recording it as four separate calls
// would let a retry leave a half-recorded match. `ended_at` is optional — omitted means "now",
// which is what a producer reporting live wants.
type matchBody struct {
	MatchID   string   `json:"match_id"`
	PlayerIDs []string `json:"player_ids"`
	Source    string   `json:"source"`
	EndedAt   string   `json:"ended_at"`
	// Origin is who hosted the match: "dedicated" (the default) or "p2p_host". Optional, so a
	// matchmaker that does not send it keeps working.
	Origin string `json:"origin"`
	// HostPlayerID is the host the matchmaker placed for a p2p_host match. Optional; a host that
	// is not one of player_ids is refused.
	HostPlayerID string `json:"host_player_id"`
}

// Matches records a platform-observed match. It answers 204 with no body: the caller learns that
// the fact was recorded, which is all it needs, and there is nothing to return that it did not
// just send.
//
// Authorisation is the route table's, not this handler's: the match-claim route admits
// RoleMatchmaker only, so a game server's key is refused with 403 before this code runs.
//
// Re-observing the same (match, player) is a no-op in the store, so a producer retrying its own
// notification changes nothing. A failure part-way through the player list leaves the rows written
// before it — all idempotent — and the caller retries.
func Matches(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body matchBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}

		matchID, err := uuid.Parse(body.MatchID)
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_match_id", "match_id must be a UUID")
			return
		}
		if len(body.PlayerIDs) == 0 {
			WriteError(w, r, http.StatusBadRequest, "no_players", "player_ids must name at least one player")
			return
		}
		if body.Source == "" {
			WriteError(w, r, http.StatusBadRequest, "missing_source", "source is required: it is how an audit separates the allocator from a replay job")
			return
		}

		if body.Origin != "" && body.Origin != "dedicated" && body.Origin != "p2p_host" {
			WriteError(w, r, http.StatusBadRequest, "invalid_origin", "origin must be dedicated or p2p_host")
			return
		}

		var ended time.Time
		if body.EndedAt != "" {
			ended, err = time.Parse(time.RFC3339, body.EndedAt)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_ended_at", "ended_at must be RFC 3339")
				return
			}
		}

		// Every id is checked before the first row is written: a 400 tells the caller not to
		// retry, so it must leave nothing behind.
		players := make([]uuid.UUID, 0, len(body.PlayerIDs))
		seen := make(map[uuid.UUID]struct{}, len(body.PlayerIDs))
		for _, raw := range body.PlayerIDs {
			playerID, err := uuid.Parse(raw)
			if err != nil || playerID == uuid.Nil() {
				WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_ids must all be UUIDs")
				return
			}
			// A repeated player id is not an error — a caller assembling a roster from two
			// sources can produce one — but it is one row, not two.
			if _, dup := seen[playerID]; dup {
				continue
			}
			seen[playerID] = struct{}{}
			players = append(players, playerID)
		}

		if d.Claims == nil {
			logRefusal(d, r, "no claim writer configured; refusing the request")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}

		var host uuid.UUID
		if body.HostPlayerID != "" {
			h, err := uuid.Parse(body.HostPlayerID)
			listed := false
			for _, p := range players {
				if p == h {
					listed = true
				}
			}
			if err != nil || h == uuid.Nil() || !listed || body.Origin != "p2p_host" {
				WriteError(w, r, http.StatusBadRequest, "invalid_host", "host_player_id must be one of player_ids, for a p2p_host match")
				return
			}
			host = h
		}
		for _, playerID := range players {
			if err := d.Claims.ObserveMatch(r.Context(), store.MatchClaim{
				MatchID:    matchID,
				PlayerID:   playerID,
				EndedAt:    ended,
				Source:     body.Source,
				Origin:     body.Origin,
				HostPlayer: host,
			}); err != nil {
				logRefusal(d, r, "observe match: "+err.Error())
				WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
				return
			}
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

// logRefusal writes one line about a refused or failed call when a logger is configured.
func logRefusal(d Deps, r *http.Request, msg string) {
	if d.Logger != nil {
		d.Logger.Error(msg, "request_id", RequestID(r.Context()), "path", r.URL.Path)
	}
}
