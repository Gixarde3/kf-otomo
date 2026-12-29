package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// The player surface: a player's own wallet, inventory, shop, gacha and tasks.
//
// Every one of these reads the player id from the verified token and never from the request, so
// there is no path parameter or body field a caller could change to reach another player's value.
// The mutating calls carry an `idempotency_key`; when a caller omits one the service mints one,
// which makes that call safe against a network retry of the same request but not against the caller
// retrying a *decision* — a client that wants a retry to be free must send the key it sent before.

// PlayerInventory answers GET /api/player/economy/inventory.
func PlayerInventory(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		items, err := d.Ledger.Inventory(r.Context(), id.Subject)
		if err != nil {
			logFailure(d, r, "inventory read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, inventoryResponse{PlayerID: id.Subject, Items: items})
	}
}

type inventoryResponse struct {
	PlayerID uuid.UUID `json:"player_id"`
	Items    any       `json:"items"`
}

// offerView is one offer on the shelf as a client sees it. It carries the price and the grants —
// prices are not secret — but not the rules behind them: a client never sends either back.
type offerView struct {
	ID        string          `json:"id"`
	Cost      []rules.Granted `json:"cost"`
	Grants    []rules.Granted `json:"grants"`
	Limit     limitView       `json:"limit"`
	Window    windowView      `json:"window"`
	Available bool            `json:"available"`
}

type limitView struct {
	Count  int64  `json:"count"`
	Window string `json:"window,omitempty"`
}

type windowView struct {
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
}

// PlayerShop answers GET /api/player/economy/shop: the offers that are on the shelf now, and
// nothing about the ones that are not. The store enforces the window and the limit again on
// purchase; this route is for display, and a stale shelf is not a way to buy an expired offer.
func PlayerShop(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		set := d.ruleSet()
		now := nowFunc()
		// Each offer as this player sees it: a variant point shows the player's variant's price
		// (design/37 §10.3), the same one a purchase charges.
		viewer := rules.Viewer{Now: now}
		if id := auth.IdentityFrom(r.Context()); id != nil {
			viewer = d.viewer(r.Context(), id.Subject, now)
		}
		shelf := set.PlayerOffers(viewer)
		offers := make([]offerView, 0, len(shelf))
		for _, o := range shelf {
			if !o.Window.OpenAt(now) {
				continue
			}
			offers = append(offers, offerView{
				ID:        o.ID,
				Cost:      o.Cost,
				Grants:    o.Grants,
				Limit:     limitView{Count: o.Limit.Count, Window: o.Limit.Window.Std().String()},
				Window:    windowView{Start: stamp(o.Window.Start), End: stamp(o.Window.End)},
				Available: true,
			})
		}
		writeJSON(w, map[string]any{
			"release": set.Release(),
			"offers":  offers,
		})
	}
}

// purchaseBody is the body of POST /api/player/economy/shop/purchase.
type purchaseBody struct {
	OfferID        string `json:"offer_id"`
	Quantity       int64  `json:"quantity"`
	IdempotencyKey string `json:"idempotency_key"`
}

// PlayerPurchase buys an offer. The price comes from the shop document, never from the request.
func PlayerPurchase(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body purchaseBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid purchase request: "+err.Error())
			return
		}
		if body.Quantity == 0 {
			body.Quantity = 1
		}
		res, err := d.Ledger.Purchase(r.Context(), ledger.PurchaseRequest{
			PlayerID: id.Subject,
			OfferID:  body.OfferID,
			Quantity: body.Quantity,
			Key:      keyOrNew(body.IdempotencyKey),
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, purchaseResponse{PurchaseResult: res, Replayed: res.Replayed})
	}
}

type purchaseResponse struct {
	ledger.PurchaseResult
	Replayed bool `json:"replayed"`
}

// poolView is one gacha pool as a client sees it: what it costs, what it can drop and at what
// weight, the pity rule, and how many draws this player has gone without the pity rarity.
//
// The weights are disclosed on purpose. Design/24 §5.3 asks for a stated odds policy and the
// operator's own design document asks for odds visible in the game; the server still decides the
// draw, so publishing them costs nothing but surprises.
type poolView struct {
	ID          string          `json:"id"`
	Cost        []rules.Granted `json:"cost"`
	Entries     []entryView     `json:"entries"`
	TotalWeight int64           `json:"total_weight"`
	Pity        pityView        `json:"pity"`
	MaxCount    int64           `json:"max_count"`
	Duplicates  any             `json:"duplicates"`
	// Bundle is the pool's declared multi-pull, with what one purchase of it costs; absent when
	// the pool sells single draws only.
	Bundle     *bundleView `json:"bundle,omitempty"`
	PityMisses int64       `json:"pity_misses"`
	Window     windowView  `json:"window"`
	Open       bool        `json:"open"`
	// Listed is the pool's declaration; an unlisted pool is only in this list because Discovered.
	Listed       bool `json:"listed"`
	Discovered   bool `json:"discovered"`
	PaymentMatch bool `json:"payment_match"`
}

type bundleView struct {
	Count int64           `json:"count"`
	Cost  []rules.Granted `json:"cost"`
}

type entryView struct {
	Item   string `json:"item"`
	Weight int64  `json:"weight"`
	Rarity string `json:"rarity,omitempty"`
}

type pityView struct {
	After    int64    `json:"after"`
	Rarity   string   `json:"rarity,omitempty"`
	Rarities []string `json:"rarities,omitempty"`
}

// PlayerPools answers GET /api/player/economy/gacha/pools.
func PlayerPools(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		set := d.ruleSet()
		pity, err := d.Ledger.PityFor(r.Context(), id.Subject)
		if err != nil {
			logFailure(d, r, "pity read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		now := nowFunc()
		pools := make([]poolView, 0, len(set.Pools()))
		for _, p := range set.Pools() {
			_, discovered := pity[p.ID]
			if !p.IsListed() && !discovered {
				continue
			}
			entries := make([]entryView, 0, len(p.Entries))
			for _, e := range p.Entries {
				entries = append(entries, entryView{Item: e.Item, Weight: e.Weight, Rarity: e.Rarity})
			}
			pools = append(pools, poolView{
				ID:          p.ID,
				Cost:        p.Cost,
				Entries:     entries,
				TotalWeight: p.TotalWeight(),
				Pity:        pityView{After: p.Pity.After, Rarity: p.Pity.Rarity, Rarities: p.Pity.Rarities},
				MaxCount:    p.EffectiveMaxCount(ledger.DefaultMaxRollCount),
				Duplicates:  p.Duplicates,
				Bundle:      bundleOf(p),
				PityMisses:  pity[p.ID],
				Window:      windowView{Start: stamp(p.Window.Start), End: stamp(p.Window.End)},
				Open:        p.Window.OpenAt(now),

				Listed:       p.IsListed(),
				Discovered:   discovered,
				PaymentMatch: p.PaymentMatch,
			})
		}
		writeJSON(w, map[string]any{
			"release": set.Release(),
			"pools":   pools,
		})
	}
}

// rollBody is the body of POST /api/player/economy/gacha/roll.
//
// It names the pool by `pool_id` or by `payment` (the exact cost of a payment_match pool), exactly
// one of them. Payment is a pointer so that an empty array is present-but-empty rather than absent.
type rollBody struct {
	PoolID         string                 `json:"pool_id"`
	Payment        *[]ledger.PaymentEntry `json:"payment"`
	Count          int64                  `json:"count"`
	IdempotencyKey string                 `json:"idempotency_key"`
}

// PlayerRoll draws from a pool. The count is the number of draws; the price is the pool's cost
// multiplied by it.
func PlayerRoll(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body rollBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid roll request: "+err.Error())
			return
		}
		if body.Count == 0 {
			body.Count = 1
		}
		var payment []ledger.PaymentEntry
		switch {
		case body.Payment != nil && body.PoolID != "":
			d.refuse(w, r, fmt.Errorf("%w: name the pool by pool_id or by payment, not both", ledger.ErrInvalidRequest))
			return
		case body.Payment == nil && body.PoolID == "":
			d.refuse(w, r, fmt.Errorf("%w: pool_id or payment is required", ledger.ErrInvalidRequest))
			return
		case body.Payment != nil && len(*body.Payment) == 0:
			d.refuse(w, r, fmt.Errorf("%w: payment must not be empty", ledger.ErrInvalidRequest))
			return
		case body.Payment != nil && body.Count != 1:
			d.refuse(w, r, fmt.Errorf("%w: a roll by payment is a single draw; count must be absent or 1", ledger.ErrInvalidRequest))
			return
		case body.Payment != nil:
			payment = *body.Payment
		}
		res, err := d.Ledger.Roll(r.Context(), ledger.RollRequest{
			PlayerID: id.Subject,
			PoolID:   body.PoolID,
			Payment:  payment,
			Count:    body.Count,
			Key:      keyOrNew(body.IdempotencyKey),
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, rollResponse{RollResult: res, Replayed: res.Replayed})
	}
}

type rollResponse struct {
	ledger.RollResult
	Replayed bool `json:"replayed"`
}

// PlayerTasks answers GET /api/player/economy/tasks: every track, its progress in the current
// period and which rung is claimable.
func PlayerTasks(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		tracks, err := d.Ledger.Tasks(r.Context(), id.Subject)
		if err != nil {
			logFailure(d, r, "task read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		writeJSON(w, tasksResponse{PlayerID: id.Subject, Tracks: tracks})
	}
}

type tasksResponse struct {
	PlayerID uuid.UUID           `json:"player_id"`
	Tracks   []ledger.TrackState `json:"tracks"`
}

// taskClaimBody is the body of POST /api/player/economy/tasks/claim. It names a track and no step: the
// server decides which rung is next, so a client cannot skip ahead and cannot claim one twice.
type taskClaimBody struct {
	TrackID        string `json:"track_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

// PlayerClaim claims the next reachable rung of a track.
func PlayerClaim(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body taskClaimBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid claim request: "+err.Error())
			return
		}
		res, err := d.Ledger.Claim(r.Context(), ledger.ClaimRequest{
			PlayerID: id.Subject,
			TrackID:  body.TrackID,
			Key:      keyOrNew(body.IdempotencyKey),
		})
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, claimResponse{ClaimResult: res, Replayed: res.Replayed})
	}
}

type claimResponse struct {
	ledger.ClaimResult
	Replayed bool `json:"replayed"`
}

// bundleOf is the pool's bundle as a client sees it: its count and the price of one purchase.
func bundleOf(p rules.Pool) *bundleView {
	if p.Bundle == nil {
		return nil
	}
	return &bundleView{Count: p.Bundle.Count, Cost: p.PriceOf(p.Bundle.Count)}
}

// viewer is the rules.Viewer the shelf is resolved for: the same one a purchase uses.
func (d Deps) viewer(ctx context.Context, player uuid.UUID, now time.Time) rules.Viewer {
	return store.Viewer(ctx, d.Experiments, player, now)
}
