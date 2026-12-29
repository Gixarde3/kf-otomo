// A game server's read of a player's loadout, on the internal listener.
//
// Why it exists: a game server sometimes needs another player's loadout outside a party or
// a match, to draw that player's profile card or to form a team in a game that runs its own
// lobby. The player plane serves only the caller's own loadout (GET /loadout) and a party
// member's (GET /party/loadouts), and neither can name an arbitrary player.
//
// Both routes sit behind session_matchmaker.key, the key of the game-server-facing caller
// that already reads a player's profile and standing on this listener. They are reads: they
// change nothing, and a loadout that has outlived the game's lifetime reads as absent
// exactly as it does for the player, without being deleted.

package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// PlayerLoadoutPattern reads one player's loadout, and PlayerLoadoutsPattern reads up to
// MaxLoadoutBatch at once. Like the other internal routes they are not in Routes(): that
// table is the public listener's.
const (
	PlayerLoadoutPattern  = "GET /internal/session/players/{player_id}/loadout"
	PlayerLoadoutsPattern = "POST /internal/session/players/loadouts"
)

// MaxLoadoutBatch is the most players one batch read names.
const MaxLoadoutBatch = 100

// maxLoadoutsBatchBody bounds {"player_ids":[...]}: 100 quoted UUIDs and commas is under
// 4 KiB, so 16 KiB leaves room for whitespace.
const maxLoadoutsBatchBody = 16 << 10

// PlayerLoadout serves GET /internal/session/players/{player_id}/loadout. The body is
// exactly what the player's own GET /loadout answers: the stored document, which carries its
// schema_version and revision, with the revision repeated in ETag. 400 invalid_player_id for
// a malformed or nil id; 404 player_not_found when the id has no profile; 404
// loadout_not_found when none is saved or it has expired; 404 loadout_not_enabled and 503
// rules_unavailable as on the player route; 500 when a store fails.
func (h *Handlers) PlayerLoadout(w http.ResponseWriter, r *http.Request) {
	if !h.loadoutConfigured(w, r) {
		return
	}
	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	// The profile is read first so that "no such player" and "no loadout yet" are different
	// answers for a caller that is forming a team from ids it was given.
	if _, err := h.Profiles.GetProfile(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrProfileNotFound) {
			WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
			return
		}
		h.internalError(w, r, err)
		return
	}
	policy, ok := h.loadoutPolicy(w, r)
	if !ok {
		return
	}
	l, err := h.Loadouts.GetLive(r.Context(), id, policy.ActiveVersion, policy.Lifetime)
	if errors.Is(err, store.ErrLoadoutNotFound) {
		WriteError(w, r, http.StatusNotFound, "loadout_not_found", "this player has no saved loadout")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeLoadout(w, l)
}

// loadoutsBatchBody is the body of POST /internal/session/players/loadouts.
type loadoutsBatchBody struct {
	PlayerIDs []string `json:"player_ids"`
}

// loadoutsBatchResponse maps each requested player id to the loadout document, or null for
// a player with none saved, an expired one, or no profile.
type loadoutsBatchResponse struct {
	Loadouts map[string]json.RawMessage `json:"loadouts"`
}

// PlayerLoadouts serves POST /internal/session/players/loadouts: the single read for up to
// MaxLoadoutBatch players, through the same store (and so the same cache) and the same
// lifetime. Each value is the document GET .../loadout returns, or null. Unlike the single
// read it does not tell an unknown player from one with no loadout: both are null, which
// spares up to 100 profile reads, and a caller that needs the difference asks singly.
// 400 invalid_player_id for any malformed or nil id, 400 invalid_player_ids for an empty or
// oversized list. Repeated ids are answered once.
func (h *Handlers) PlayerLoadouts(w http.ResponseWriter, r *http.Request) {
	if !h.loadoutConfigured(w, r) {
		return
	}
	var body loadoutsBatchBody
	if !decodeBody(w, r, maxLoadoutsBatchBody, &body) {
		return
	}
	if len(body.PlayerIDs) == 0 || len(body.PlayerIDs) > MaxLoadoutBatch {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_ids", "player_ids must name 1 to 100 players")
		return
	}
	ids := make([]uuid.UUID, 0, len(body.PlayerIDs))
	for _, s := range body.PlayerIDs {
		id, err := uuid.Parse(s)
		if err != nil || id == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "every player_id must be a UUID")
			return
		}
		ids = append(ids, id)
	}
	policy, ok := h.loadoutPolicy(w, r)
	if !ok {
		return
	}
	out := loadoutsBatchResponse{Loadouts: make(map[string]json.RawMessage, len(ids))}
	for _, id := range ids {
		key := id.String()
		if _, seen := out.Loadouts[key]; seen {
			continue
		}
		l, err := h.Loadouts.GetLive(r.Context(), id, policy.ActiveVersion, policy.Lifetime)
		switch {
		case err == nil:
			out.Loadouts[key] = l.Document
		case errors.Is(err, store.ErrLoadoutNotFound):
			out.Loadouts[key] = json.RawMessage("null")
		default:
			h.internalError(w, r, err)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
