package api

import (
	"context"
	"errors"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The ownership read: one boolean about one possession, for a caller that is not the player and
// holds no player token.
//
// It exists for chat. A message may carry an item as an attachment, and "does the sender own it"
// is inventory — which Economy owns — so chat asks rather than keeping a copy: an item granted or
// consumed a second ago has to be usable or unusable now, and a cached answer would be a lie with
// a window on it.
//
// It is deliberately narrower than the catalogue read on the display-slots branch
// (GET /internal/economy/items/{id}?player_id=…): that route answers what an item *is* and is
// admitted to Session, while the question chat asks is only whether a player holds it. One
// boolean, one role, no catalogue facts on a channel's hot path.

// Possessions is the one read this route needs: whether a player holds an item. *store.Ledger
// implements it.
//
// It is a dependency of Deps rather than a method on Ledger because it is a question about a
// possession rather than a movement of value: the Ledger interface is the write surface plus the
// player's own reads, and a nil Possessions answers 500 without touching the code that spends.
type Possessions interface {
	Owns(ctx context.Context, playerID uuid.UUID, itemID string) (bool, error)
}

// ownsResponse is the whole answer. `owned: false` is a 200: a player with no possession of the
// item is a player, not a bad request and not a missing route, and a caller that cannot tell the
// two apart would turn "you do not own that" into an outage.
type ownsResponse struct {
	PlayerID string `json:"player_id"`
	ItemID   string `json:"item_id"`
	Owned    bool   `json:"owned"`
}

// Owns serves GET /internal/economy/players/{player_id}/items/{item_id}.
//
// 400 invalid_request for a player_id that is not a UUID, 500 when the read fails. An item id
// that is not in the catalogue is not refused here: the question is what the player holds, and
// nothing is held under an id the catalogue does not know, so the answer is `owned: false`. Chat
// has already refused an undeclared attachment from its own document before it asks.
func Owns(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, err := uuid.Parse(r.PathValue("player_id"))
		if err != nil || playerID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "player_id must be a UUID")
			return
		}
		itemID := r.PathValue("item_id")
		if itemID == "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "item_id is required")
			return
		}

		if d.Possessions == nil {
			d.refuse(w, r, errors.New("no possessions configured"))
			return
		}
		owned, err := d.Possessions.Owns(r.Context(), playerID, itemID)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, ownsResponse{PlayerID: playerID.String(), ItemID: itemID, Owned: owned})
	}
}

// OwnedLister is the batch read behind a peer-hosted match's roster. *store.Ledger implements it;
// a Possessions without it answers the batch route 500.
type OwnedLister interface {
	OwnedItems(ctx context.Context, playerIDs []uuid.UUID, prefix string) (map[string][]string, error)
}

// ownedOmitter is the part of the read that says what it left out. It is optional so that a
// lister written before copies existed still serves the route; *store.Ledger implements it.
type ownedOmitter interface {
	OwnedList(ctx context.Context, playerIDs []uuid.UUID, prefix string) (store.OwnedList, error)
}

// MaxOwnedBatch is the most players one batch names: a match is at most this size.
const MaxOwnedBatch = 64

// ownedBatchBody is POST /internal/economy/players/owned: who, and which items by id prefix.
// The prefix is required and non-empty: "everything this player holds" is not a question the
// matchmaker needs to ask, and an empty prefix would make it one.
type ownedBatchBody struct {
	PlayerIDs []string `json:"player_ids"`
	Prefix    string   `json:"prefix"`
}

// ownedBatchResponse is the answer. `omitted` is present only when the descriptors of some copies
// of an instanced item were left out to keep the lists inside the roster's limits (design/33 §7):
// per player, how many. Such a player's list also ends with the entry "OMITTED:<n>", so whoever
// reads the signed roster sees it too.
type ownedBatchResponse struct {
	Prefix  string              `json:"prefix"`
	Players map[string][]string `json:"players"`
	Omitted map[string]int      `json:"omitted,omitempty"`
}

// OwnedBatch serves POST /internal/economy/players/owned for the matchmaker: for each player,
// the held items whose id starts with prefix. 400 invalid_request for a bad body (no players,
// more than MaxOwnedBatch, a non-UUID, a duplicate, an empty or over-long prefix); 500 when the
// read fails. Every named player is in the answer, with [] when they hold none.
func OwnedBatch(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body ownedBatchBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if len(body.PlayerIDs) == 0 || len(body.PlayerIDs) > MaxOwnedBatch {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "player_ids must name 1 to 64 players")
			return
		}
		if body.Prefix == "" || len(body.Prefix) > 64 {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "prefix must be 1 to 64 characters")
			return
		}
		ids := make([]uuid.UUID, 0, len(body.PlayerIDs))
		seen := make(map[uuid.UUID]bool, len(body.PlayerIDs))
		for _, raw := range body.PlayerIDs {
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil() || seen[id] {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "player_ids must be distinct UUIDs")
				return
			}
			seen[id] = true
			ids = append(ids, id)
		}
		lister, ok := d.Possessions.(OwnedLister)
		if !ok {
			d.refuse(w, r, errors.New("no owned-items read configured"))
			return
		}
		if full, ok := d.Possessions.(ownedOmitter); ok {
			list, err := full.OwnedList(r.Context(), ids, body.Prefix)
			if err != nil {
				d.refuse(w, r, err)
				return
			}
			writeJSON(w, ownedBatchResponse{Prefix: body.Prefix, Players: list.Players, Omitted: list.Omitted})
			return
		}
		owned, err := lister.OwnedItems(r.Context(), ids, body.Prefix)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, ownedBatchResponse{Prefix: body.Prefix, Players: owned})
	}
}
