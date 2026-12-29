// The platform's profile read on the internal listener: one player's name and extension
// fields, by id.
//
// Why it exists: a game server draws another player's profile card, and the card shows that
// player's name#discriminator and the instance-declared ext fields (for a card game, their
// decks). The player plane never names another player (GET /me is the token's subject), and
// the internal plane could write ext (POST /internal/session/players/ext) but not read it or
// any profile, so the adapter had to keep its own copy of every player's name and decks. This
// is the read that removes that copy. It sits behind session_matchmaker.key like the ext
// write and the rank reads, on the listener no gateway reaches.
//
// It is a read; it changes nothing. Its key admission is unchanged: Matchmaker and economy.

package api

import (
	"errors"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// PlayerProfilePattern is the per-player profile read on the internal listener. Like the
// other internal routes it is not in Routes(): that table is the public listener's.
const PlayerProfilePattern = "GET /internal/session/players/{player_id}"

// playerProfileBody is the answer. named is true once the player has set their own name
// (name_changed_at is set), the fact the board's named_only filter uses; until then
// display_name is the server's placeholder. ext is shaped by profileFrom, exactly as
// GET /me serves it.
type playerProfileBody struct {
	PlayerID      string `json:"player_id"`
	DisplayName   string `json:"display_name"`
	Discriminator int    `json:"discriminator"`
	Named         bool   `json:"named"`
	Ext           any    `json:"ext"`
	// Display is set whenever a display store is configured (always, in a running service), so the
	// key is present and {} for a player with nothing equipped. A Handlers built without a store
	// leaves it nil and the key is absent.
	Display any `json:"display,omitempty"`
	// CreatedAt is when the player's profile was made (their first sign-in), UTC. The economy reads
	// it to keep a gift campaign to the players who existed before it started. Absent when the
	// store did not report it.
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// PlayerProfile serves GET /internal/session/players/{player_id}. 400 invalid_player_id for a
// malformed or nil id; 404 player_not_found when the id has no profile; 500 when the store
// fails, which a retry may fix.
func (h *Handlers) PlayerProfile(w http.ResponseWriter, r *http.Request) {
	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	p, err := h.Profiles.GetProfile(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrProfileNotFound):
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	view := profileFrom(p)
	body := playerProfileBody{
		PlayerID:      view.PlayerID,
		DisplayName:   view.DisplayName,
		Discriminator: view.Discriminator,
		Named:         p.NameChangedAt != nil,
		Ext:           view.Ext,
	}
	if !p.CreatedAt.IsZero() {
		at := p.CreatedAt.UTC()
		body.CreatedAt = &at
	}
	if h.Display != nil {
		m, err := h.Display.DisplayMap(r.Context(), id)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if m == nil {
			m = map[string]string{}
		}
		body.Display = m
	}
	writeJSON(w, http.StatusOK, body)
}
