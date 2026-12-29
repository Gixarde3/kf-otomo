// Display slots: the item a player shows in one place on their card.
//
// A slot is a name the instance publishes (session.rules: display.slots), for example a title beside
// the name. An item says which slot it can fill (economy's catalogue:
// display_slot). This file is the third piece: the player pointing one at the other.
//
//	GET    /display        every slot the caller has set, as {slot: item_id}
//	PUT    /display/{slot} {"item_id"} — the item must exist, be displayable in *this* slot, and be
//	                       one the caller owns; the answer is the whole map
//	DELETE /display/{slot} — clear it; the answer is the whole map
//
// All three answer with the player's complete map rather than the row that changed, because the
// caller has just redrawn a card: a client that has to merge one row into a map it read earlier is
// a client that can drift. Both writes are idempotent, so a retried tap is a 200 and not an error.
//
// The slot set is closed. An undeclared name is refused before anything is written, because a typo
// that becomes a column value is a row no reader ever asks for and no release ever removes; the
// permitted names are data (the compiled-in default declares none and the seed carries one
// example), so an instance adds a slot without a migration.
//
// Ownership is checked here, at set time, and never on a read: a read is the hot path (the profile,
// the party list, every card a client draws) and ownership is an economy fact that moves without
// this service being told. Both reasons are stated in internal/store/display.go, which is where the
// row that makes them matter lives.

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/economy"
)

// maxDisplayBody caps a PUT body: one item id.
const maxDisplayBody = 1 << 10

// DisplayStore is the part of the store the display routes use. *store.DB implements it; handler
// tests supply a fake so the refusal mapping can be checked without Postgres.
type DisplayStore interface {
	SetDisplay(ctx context.Context, playerID uuid.UUID, slot, itemID string) (time.Time, error)
	ClearDisplay(ctx context.Context, playerID uuid.UUID, slot string) error
	DisplayMap(ctx context.Context, playerID uuid.UUID) (map[string]string, error)
}

// DisplayItems is Session's read of economy's catalogue: the item's facts and, for a named player,
// whether they hold it. *economy.Client implements it.
//
// It is an interface so the handler can be given a nil one — a deployment without
// SESSION_ECONOMY_KEY_PATH — and answer 503 rather than call a client that is not there. The tests
// point the real client at a stub economy, so what they exercise is the mapping from that
// service's refusals to ours, not a mock of the idea of one.
type DisplayItems interface {
	Item(ctx context.Context, itemID, playerID string) (*economy.Item, error)
}

// displayBody is the PUT body. A slot's item is named, never its attrs or its position.
type displayBody struct {
	ItemID string `json:"item_id"`
}

// getDisplay serves GET /display: the caller's map, `{}` when nothing is set.
func (h *Handlers) getDisplay(w http.ResponseWriter, r *http.Request) {
	if h.Display == nil {
		h.internalError(w, r, errors.New("no display store configured"))
		return
	}
	h.respondDisplay(w, r, auth.IdentityFrom(r.Context()).PlayerUUID())
}

// setDisplay serves PUT /display/{slot} {"item_id"}.
//
// Refusals, in the order they are decided:
//
//	400 slot_unknown        the path names a slot the rules do not declare
//	400 invalid_body        no item_id in the body
//	404 item_unknown        economy's catalogue does not have the item
//	422 item_not_displayable the item cannot fill this slot (no slot, or another one)
//	403 item_not_owned      the caller does not hold it
//	503 display_unavailable no economy key configured, so ownership cannot be established
//
// Nothing is written unless every one of those passes.
func (h *Handlers) setDisplay(w http.ResponseWriter, r *http.Request) {
	var req displayBody
	if !decodeBody(w, r, maxDisplayBody, &req) {
		return
	}
	slot := r.PathValue("slot")
	if !h.rules().Display.Allows(slot) {
		WriteError(w, r, http.StatusBadRequest, "slot_unknown", "that slot is not one this instance declares")
		return
	}
	if req.ItemID == "" {
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "item_id is required")
		return
	}
	if h.Display == nil {
		h.internalError(w, r, errors.New("no display store configured"))
		return
	}
	if h.DisplayItems == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "display_unavailable",
			"display items are not available; the service has no economy key")
		return
	}

	id := auth.IdentityFrom(r.Context()).PlayerUUID()
	item, err := h.DisplayItems.Item(r.Context(), req.ItemID, id.String())
	switch {
	case errors.Is(err, economy.ErrItemUnknown):
		WriteError(w, r, http.StatusNotFound, "item_unknown", "that item is not in the catalogue")
		return
	case errors.Is(err, economy.ErrNotConfigured):
		WriteError(w, r, http.StatusServiceUnavailable, "display_unavailable",
			"display items are not available; the service has no economy key")
		return
	case errors.Is(err, economy.ErrUnavailable):
		// Economy is not deployed (its compose profile is off) or is down: the same 503 as no key,
		// which a client may retry later, rather than a 500 that reads as a Session bug.
		WriteError(w, r, http.StatusServiceUnavailable, "display_unavailable",
			"display items are not available; economy cannot be reached")
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	if !item.Displayable(slot) {
		WriteError(w, r, http.StatusUnprocessableEntity, "item_not_displayable",
			"that item cannot be shown in this slot")
		return
	}
	if !item.Owns() {
		WriteError(w, r, http.StatusForbidden, "item_not_owned", "you do not own that item")
		return
	}

	if _, err := h.Display.SetDisplay(r.Context(), id, slot, req.ItemID); err != nil {
		h.internalError(w, r, err)
		return
	}
	h.respondDisplay(w, r, id)
}

// clearDisplay serves DELETE /display/{slot}. Clearing a slot that is already empty is a 200: the
// caller asked for a state, and that is the state.
func (h *Handlers) clearDisplay(w http.ResponseWriter, r *http.Request) {
	slot := r.PathValue("slot")
	if !h.rules().Display.Allows(slot) {
		WriteError(w, r, http.StatusBadRequest, "slot_unknown", "that slot is not one this instance declares")
		return
	}
	if h.Display == nil {
		h.internalError(w, r, errors.New("no display store configured"))
		return
	}
	id := auth.IdentityFrom(r.Context()).PlayerUUID()
	if err := h.Display.ClearDisplay(r.Context(), id, slot); err != nil {
		h.internalError(w, r, err)
		return
	}
	h.respondDisplay(w, r, id)
}

// respondDisplay writes the player's whole map, which is the answer to all three routes.
func (h *Handlers) respondDisplay(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	m, err := h.Display.DisplayMap(r.Context(), id)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if m == nil {
		m = map[string]string{}
	}
	writeJSON(w, http.StatusOK, m)
}
