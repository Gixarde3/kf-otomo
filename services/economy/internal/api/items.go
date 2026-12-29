package api

import (
	"context"
	"errors"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The internal item surface: what a game server does to an item a player already owns, and
// what another service reads about one.
//
// Four routes, all behind a service key:
//
//	GET  /internal/economy/items/{id}     catalogue facts, and whether a named player holds it
//	POST /internal/economy/consume        value out: items, currencies, and an optional attrs change
//	POST /internal/economy/items/attrs    set the keys a patch names on one possession
//	POST /internal/economy/items/advance  move one value of one possession by a positive amount
//
// The split is not decoration. A consume is the upgrade — it spends copies and currency and
// raises a level in one commit, and a failure in any part leaves the player exactly where they
// were. The other two exist for the movements that cost nothing: an item's next-available time,
// a counter reset, a cooldown, a level a game has already charged for in its own flow.
//
// The three writes refuse an item the player does not hold, and none of them can create a
// possession: an item enters an inventory through a grant, a purchase, a roll or a claim, which
// are the paths the rules govern. The read above refuses nothing a player holds; it answers.

// Catalogue is the item read: one entry of the rules' catalogue, and — when a player is named
// — whether that player holds it. *store.Ledger implements it, and the read is on the store
// rather than assembled here because the catalogue and the possession are one answer (see
// internal/store/item.go).
//
// It is a dependency of the Deps struct rather than a method on Ledger because it is a *read*
// another service makes, not a movement of value: the route below is the only one on this
// listener a caller other than a game server needs, and a nil Catalogue answers it 500 without
// touching the code that spends.
type Catalogue interface {
	Item(ctx context.Context, id string, playerID uuid.UUID) (store.ItemFacts, error)
}

// ReadItem answers GET /internal/economy/items/{id}[?player_id=…].
//
// Without a player id it is the catalogue entry: id, stackable, max_stack, display_slot and
// `{}` attrs. With one it also answers `owned`, and the attrs on that player's possession,
// which is what lets a caller decide "the player does not hold this" without a second request.
//
// 404 item_unknown when the id is not in the catalogue — the rules are the catalogue, so an
// undeclared id is not a 200 with an empty body. 400 invalid_body for a player_id that is not
// a UUID. A player_id the catalogue has no record of is not an error: the answer is `owned:
// false`, because a player who owns nothing is a player, not a bad request.
func ReadItem(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if id == "" {
			WriteError(w, r, http.StatusNotFound, "item_unknown", "the item is not in the catalogue")
			return
		}

		var playerID uuid.UUID
		if raw := r.URL.Query().Get("player_id"); raw != "" {
			parsed, err := uuid.Parse(raw)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
				return
			}
			playerID = parsed
		}

		if d.Catalogue == nil {
			d.refuse(w, r, errors.New("no catalogue configured"))
			return
		}
		facts, err := d.Catalogue.Item(r.Context(), id, playerID)
		if err != nil {
			if errors.Is(err, ledger.ErrUnknownItem) {
				WriteError(w, r, http.StatusNotFound, "item_unknown", "the item is not in the catalogue")
				return
			}
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, facts)
	}
}

// consumeItemBody is one item leg of a consume.
type consumeItemBody struct {
	Item string `json:"item"`
	Qty  int64  `json:"qty"`
}

// consumeMoneyBody is one currency leg of a consume.
type consumeMoneyBody struct {
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

// consumeBody is the body of POST /internal/economy/consume.
//
// `qty` without `items` is the plain consume this service always had: take N of `item_id`. The
// upgrade is the same route with more legs:
//
//	{"player_id": "…", "key": "upgrade:item:sample:7", "reason": "item.upgrade",
//	 "item_id": "item:sample", "advance": {"field": "level", "by": 1, "max": 10},
//	 "items": [{"item": "item:sample:dup", "qty": 3}],
//	 "currencies": [{"currency": "coin", "amount": 500}]}
//
// Nothing in this body is a payout: every amount is a price, bounded by what the player holds, and
// a call that cannot pay rolls back whole. That is why a consume may carry a number where a grant
// may not (T4).
type consumeBody struct {
	PlayerID string `json:"player_id"`
	Key      string `json:"key"`
	Reason   string `json:"reason"`
	Ref      string `json:"ref"`

	ItemID string `json:"item_id"`
	Qty    int64  `json:"qty"`

	Items      []consumeItemBody  `json:"items"`
	Currencies []consumeMoneyBody `json:"currencies"`
	Attrs      *attrs.Patch       `json:"attrs"`
	Advance    *attrs.Advance     `json:"advance"`
}

// itemAttrsBody is the body of POST /internal/economy/items/attrs. The patch is partial: the keys
// it names change and the others are left as they are.
type itemAttrsBody struct {
	PlayerID string      `json:"player_id"`
	Key      string      `json:"key"`
	Reason   string      `json:"reason"`
	Ref      string      `json:"ref"`
	ItemID   string      `json:"item_id"`
	Attrs    attrs.Patch `json:"attrs"`
}

// itemAdvanceBody is the body of POST /internal/economy/items/advance.
type itemAdvanceBody struct {
	PlayerID string        `json:"player_id"`
	Key      string        `json:"key"`
	Reason   string        `json:"reason"`
	Ref      string        `json:"ref"`
	ItemID   string        `json:"item_id"`
	Advance  attrs.Advance `json:"advance"`
}

// Consume answers POST /internal/economy/consume.
func Consume(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body consumeBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid consume request: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}

		req := ledger.ConsumeRequest{
			PlayerID: playerID,
			ItemID:   body.ItemID,
			Qty:      body.Qty,
			Set:      body.Attrs,
			Advance:  body.Advance,
			Key:      body.Key,
			Reason:   body.Reason,
			Ref:      body.Ref,
		}
		for _, it := range body.Items {
			req.Items = append(req.Items, ledger.ItemQty{Item: it.Item, Qty: it.Qty})
		}
		for _, m := range body.Currencies {
			req.Currencies = append(req.Currencies, ledger.MoneyQty{Currency: m.Currency, Amount: m.Amount})
		}

		res, err := d.Ledger.Consume(r.Context(), req)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, consumeResponse{ConsumeResult: res, Replayed: res.Replayed})
	}
}

type consumeResponse struct {
	ledger.ConsumeResult
	Replayed bool `json:"replayed"`
}

// ItemAttrs answers POST /internal/economy/items/attrs.
func ItemAttrs(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body itemAttrsBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid attrs request: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		res, err := d.Ledger.SetAttrs(r.Context(), ledger.AttrsRequest{
			PlayerID: playerID,
			ItemID:   body.ItemID,
			Set:      body.Attrs,
			Key:      body.Key,
			Reason:   body.Reason,
			Ref:      body.Ref,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, attrsResponse{AttrsResult: res, Replayed: res.Replayed})
	}
}

type attrsResponse struct {
	ledger.AttrsResult
	Replayed bool `json:"replayed"`
}

// ItemAdvance answers POST /internal/economy/items/advance.
func ItemAdvance(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body itemAdvanceBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid advance request: "+err.Error())
			return
		}
		playerID, err := uuid.Parse(body.PlayerID)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
			return
		}
		res, err := d.Ledger.AdvanceAttr(r.Context(), ledger.AdvanceRequest{
			PlayerID: playerID,
			ItemID:   body.ItemID,
			Advance:  body.Advance,
			Key:      body.Key,
			Reason:   body.Reason,
			Ref:      body.Ref,
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, advanceResponse{AdvanceResult: res, Replayed: res.Replayed})
	}
}

type advanceResponse struct {
	ledger.AdvanceResult
	Replayed bool `json:"replayed"`
}
