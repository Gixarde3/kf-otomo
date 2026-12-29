package ledger

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
)

// The operations this service will do beyond the two primitives in ledger.go. Each one is a
// keyed, all-or-nothing transaction that writes its own fact, the money it moved and the items
// it moved in one commit — so a purchase that cannot pay for its second currency writes
// nothing, and a roll whose third draw would overflow a stack pays nothing at all.
//
// The op names are also stored in idempotency.op, so an operator reading a row and an operator
// reading a response body see the same strings.
const (
	OpPurchase = "purchase"
	OpRoll     = "roll"
	OpClaim    = "claim"
	OpProgress = "progress"
	// OpGauge is a gauge counter's set, kept separate from OpProgress so a caller that reuses one
	// key across the two routes is refused as a key reuse rather than answered with the other
	// route's stored shape.
	OpGauge = "gauge"
	// OpFact is a declared-fact report, its own keyed call for the same reason: the result it stores
	// has a different shape, so a reused key must be a reuse refusal and not a replay of the wrong
	// body.
	OpFact    = "fact"
	OpConsume = "consume"
	OpAttrs   = "attrs"
	OpAdvance = "advance"
	// OpEntitlementClaim is a claim of an entitlement with an optional early-claim charge, in one
	// transaction. It stores its own result shape, so it has its own op.
	OpEntitlementClaim = "entitlement_claim"
	// OpMatchReport is a dedicated server's report of one player's rewards for one match (design 32
	// R0). The idempotency key is the match id, so a player is paid for a match once, and it shares
	// that key space with OpLoot, so a match cannot be paid by both.
	OpMatchReport = "match_report"
)

// The errors the operations raise. They are sentinels, like the ledger's own, so the API layer
// can be sure it has not invented a case the store does not raise.
var (
	// ErrUnknownItem: a name the item catalogue does not hold. A class, an offer or a pool that
	// names one is refused at load; this is the caller naming one directly.
	ErrUnknownItem = errors.New("unknown item")
	// ErrInsufficientItems: a consume of more than the player holds.
	ErrInsufficientItems = errors.New("insufficient items")
	// ErrStackOverflow: a grant that would take a stack past its max_stack. Refused rather than
	// silently merged, because a silent merge makes "how many did I get" unanswerable.
	ErrStackOverflow = errors.New("stack overflow")
	// ErrUnknownOffer: a shop offer the shop does not sell.
	ErrUnknownOffer = errors.New("unknown offer")
	// ErrOfferClosed: an offer outside its window.
	ErrOfferClosed = errors.New("offer closed")
	// ErrOfferLimitReached: the player has already bought the offer as often as the limit allows
	// inside its window.
	ErrOfferLimitReached = errors.New("offer limit reached")
	// ErrUnknownPool: a gacha pool that does not exist.
	ErrUnknownPool = errors.New("unknown pool")
	// ErrPoolClosed: a pool outside its window.
	ErrPoolClosed = errors.New("pool closed")
	// ErrNoMatch: a roll by payment that no open payment_match pool's cost equals exactly.
	ErrNoMatch = errors.New("no pool matches that payment")
	// ErrUnknownTrack: a progress track that does not exist.
	ErrUnknownTrack = errors.New("unknown track")
	// ErrTrackNotClaimable: a claim for a step the counter has not reached, a step already
	// claimed, or a track whose term has closed.
	ErrTrackNotClaimable = errors.New("track not claimable")
	// ErrUnknownCounter: a progress report naming a counter no track listens to.
	ErrUnknownCounter = errors.New("unknown counter")
	// ErrCounterMode: a report sent to the wrong of a counter's two modes — a delta at a gauge
	// counter, or a value at a cumulative one. It is refused rather than coerced: adding a delta
	// to a streak would make "wins in a row" a total, and setting a cumulative counter would make
	// a lifetime total forget everything before the last report.
	ErrCounterMode = errors.New("counter mode mismatch")
	// ErrItemNotHeld: an attrs call named an item this player has no possession row for. It is
	// the same refusal a consume of nothing is, kept separate because nothing was being spent:
	// the caller asked to change the state of a thing it does not have.
	ErrItemNotHeld = errors.New("item not held")
	// ErrItemAttrsCorrupt: a stored attrs value the schema cannot read. It is a data fault rather
	// than a caller's mistake, so it is the one attrs error that answers 500 — a client can do
	// nothing about it, and an operator should see the item id in the log.
	ErrItemAttrsCorrupt = errors.New("item attrs corrupt")
	// ErrUnknownFact: a facts report naming a fact the rules document does not declare.
	ErrUnknownFact = errors.New("unknown fact")
	// ErrUnknownFactField: a facts report carrying a field the fact does not declare.
	ErrUnknownFactField = errors.New("unknown fact field")
	// ErrMissingFactField: a facts report omitting a field the fact declares.
	ErrMissingFactField = errors.New("missing fact field")
	// ErrInvalidFactField: a facts report carrying a value of the wrong type for its field.
	ErrInvalidFactField = errors.New("invalid fact field")
)

// ErrAttrsAboveMax is the attrs schema's own sentinel, named here so a caller that imports only the
// ledger can match the refusal without a second import — and so the API's error table has one
// place to read every status from. It is the same value: an advance past a ceiling is refused by
// attrs.Advance, which is the only code that can decide it.
var ErrAttrsAboveMax = attrs.ErrAboveMax

// ItemMove is one movement in the item journal: what moved and what the player holds afterwards.
// Qty is always positive — the direction is the list it is in (dropped, granted, consumed).
type ItemMove struct {
	Item  string `json:"item"`
	Qty   int64  `json:"qty"`
	Total int64  `json:"total"`
}

// ItemQty is one item leg of a consume: which item, and how many of it to take.
type ItemQty struct {
	Item string `json:"item"`
	Qty  int64  `json:"qty"`
}

// MoneyQty is one currency leg of a consume: what to pay, in minor units.
//
// A consume only ever moves value *out* of a player, so a caller naming an amount cannot mint with
// it: the amount is bounded by the balance the guarded debit finds, and a call that cannot pay
// rolls back whole. That is why this body may carry a number where a grant may not (T4) — a
// grant's amount is a payout and comes from a document; a consume's price is a cost the game has
// already decided, and charging more than a player has is the only thing it can get wrong.
type MoneyQty struct {
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

// ConsumeRequest takes value out of a player's inventory in one transaction: any number of item
// legs, any number of currency legs, and an optional change to the attrs of one item the player
// holds.
//
// One call is the whole upgrade: spend the duplicate copies (Items), pay the currency
// (Currencies), raise the level (Advance) — all or nothing, keyed so a retried button press
// applies once. A refusal anywhere rolls the lot back, including the money.
//
// ItemID names the item whose attrs change, and may also be consumed by Qty of it. It is required
// whenever Set or Advance is present, and optional for a plain consume.
type ConsumeRequest struct {
	PlayerID uuid.UUID
	ItemID   string
	Qty      int64

	Items      []ItemQty
	Currencies []MoneyQty
	Set        *attrs.Patch
	Advance    *attrs.Advance

	Key    string
	Reason string
	Ref    string
}

// MaxConsumeLegs bounds how many item or currency legs one call may carry. An upgrade is two or
// three legs; a hundred is a caller that should have sent a document.
const MaxConsumeLegs = 16

// MaxConsumeQty bounds one leg's quantity, so a single call cannot be asked to move a number no
// stack could hold.
const MaxConsumeQty = 100_000

// Validate checks the shape of a consume.
func (r ConsumeRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case r.Reason == "":
		return fmt.Errorf("%w: reason is required", ErrInvalidRequest)
	case r.ItemID != "" && !ValidKey(r.ItemID):
		return fmt.Errorf("%w: item id %q is not a valid item name", ErrInvalidRequest, r.ItemID)
	case r.Qty < 0:
		return fmt.Errorf("%w: qty must not be negative", ErrInvalidRequest)
	case r.Qty > MaxConsumeQty:
		return fmt.Errorf("%w: qty must not exceed %d", ErrInvalidRequest, int64(MaxConsumeQty))
	case r.Qty > 0 && r.ItemID == "":
		return fmt.Errorf("%w: qty needs item_id: it is how much of that item to take", ErrInvalidRequest)
	case len(r.Items) > MaxConsumeLegs:
		return fmt.Errorf("%w: at most %d item legs per call", ErrInvalidRequest, MaxConsumeLegs)
	case len(r.Currencies) > MaxConsumeLegs:
		return fmt.Errorf("%w: at most %d currency legs per call", ErrInvalidRequest, MaxConsumeLegs)
	case (r.Set != nil || r.Advance != nil) && r.ItemID == "":
		return fmt.Errorf("%w: item_id names the item the attrs belong to", ErrInvalidRequest)
	case r.Qty == 0 && len(r.Items) == 0 && len(r.Currencies) == 0 && r.Set == nil && r.Advance == nil:
		return fmt.Errorf("%w: a consume must move something: qty, items, currencies, attrs or an advance", ErrInvalidRequest)
	}

	// One leg per item and per currency: two legs of one item would be two moves under one lock,
	// and the second would read a quantity the first already changed.
	seenItem := map[string]bool{}
	if r.Qty > 0 {
		seenItem[r.ItemID] = true
	}
	for _, it := range r.Items {
		if !ValidKey(it.Item) {
			return fmt.Errorf("%w: item leg %q is not a valid item name", ErrInvalidRequest, it.Item)
		}
		if it.Qty <= 0 || it.Qty > MaxConsumeQty {
			return fmt.Errorf("%w: item leg %q has qty %d; it must be 1-%d", ErrInvalidRequest, it.Item, it.Qty, int64(MaxConsumeQty))
		}
		if seenItem[it.Item] {
			return fmt.Errorf("%w: %q is named twice; one leg per item", ErrInvalidRequest, it.Item)
		}
		seenItem[it.Item] = true
	}
	seenMoney := map[string]bool{}
	for _, m := range r.Currencies {
		if !ValidKey(m.Currency) {
			return fmt.Errorf("%w: currency leg %q is not a valid currency name", ErrInvalidRequest, m.Currency)
		}
		if m.Amount <= 0 {
			return fmt.Errorf("%w: currency leg %q has amount %d; it must be positive", ErrInvalidRequest, m.Currency, m.Amount)
		}
		if seenMoney[m.Currency] {
			return fmt.Errorf("%w: %q is charged twice; one leg per currency", ErrInvalidRequest, m.Currency)
		}
		seenMoney[m.Currency] = true
	}
	// What a field may hold is the instance's declaration, which the store holds; the request is
	// only checked for being a request here.
	if r.Set != nil && r.Set.Empty() {
		return fmt.Errorf("%w: attrs must name at least one field", attrs.ErrInvalid)
	}
	return nil
}

// ConsumeResult is what a consume answers. Consumed stays the single-item shape a plain consume
// always answered; Items carries every leg when a call moved more than one, Balances and Entries
// are the money it took, and Attrs is the item's state after, when the call asked to change it.
type ConsumeResult struct {
	PlayerID uuid.UUID `json:"player_id"`
	Key      string    `json:"key"`
	Consumed ItemMove  `json:"consumed"`
	// Items is every item the call took, in the order it took them. Omitted when the call took
	// none, so a currency-only call does not answer an empty array that reads as "nothing".
	Items    []ItemMove  `json:"items,omitempty"`
	Balances []Balance   `json:"balances,omitempty"`
	Entries  []Entry     `json:"entries,omitempty"`
	Attrs    *AttrsState `json:"attrs,omitempty"`
	Replayed bool        `json:"-"`
}

// AttrsState is the attrs of the item a call touched. It is a named type rather than attrs.Attrs so
// a response body and the store's return value cannot drift apart.
type AttrsState = attrs.Attrs

// AttrsRequest sets the attrs of one item a player holds. The patch is partial: the keys it names
// change and the others stay.
type AttrsRequest struct {
	PlayerID uuid.UUID
	ItemID   string
	Set      attrs.Patch
	Key      string
	Reason   string
	Ref      string
}

// Validate checks the shape of an attrs write.
func (r AttrsRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.ItemID):
		return fmt.Errorf("%w: item id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case r.Reason == "":
		return fmt.Errorf("%w: reason is required", ErrInvalidRequest)
	}
	if r.Set.Empty() {
		return fmt.Errorf("%w: attrs must name at least one field", attrs.ErrInvalid)
	}
	return nil
}

// AttrsResult is what an attrs write answers, and what a replay returns.
type AttrsResult struct {
	PlayerID uuid.UUID  `json:"player_id"`
	Item     string     `json:"item"`
	Attrs    AttrsState `json:"attrs"`
	Replayed bool       `json:"-"`
}

// AdvanceRequest moves one value of one item a player holds, by a positive amount and no further
// than Max. It is an upgrade without a price: "one more level, up to ten" — for the case
// where the game has already charged for the attempt.
type AdvanceRequest struct {
	PlayerID uuid.UUID
	ItemID   string
	Advance  attrs.Advance
	Key      string
	Reason   string
	Ref      string
}

// Validate checks the shape of an advance.
func (r AdvanceRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.ItemID):
		return fmt.Errorf("%w: item id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case r.Reason == "":
		return fmt.Errorf("%w: reason is required", ErrInvalidRequest)
	}
	return nil
}

// AdvanceResult is what an advance answers: the item's state after, and the value it now holds.
type AdvanceResult struct {
	PlayerID uuid.UUID  `json:"player_id"`
	Item     string     `json:"item"`
	Attrs    AttrsState `json:"attrs"`
	Value    int64      `json:"value"`
	Replayed bool       `json:"-"`
}

// PurchaseRequest buys a shop offer. Quantity multiplies both sides and counts against the
// offer's per-player limit as that many offers.
type PurchaseRequest struct {
	PlayerID uuid.UUID
	OfferID  string
	Quantity int64
	Key      string
}

// Validate checks the shape of a purchase.
func (r PurchaseRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.OfferID == "":
		return fmt.Errorf("%w: offer_id is required", ErrInvalidRequest)
	case r.Quantity <= 0:
		return fmt.Errorf("%w: quantity must be positive", ErrInvalidRequest)
	case r.Quantity > MaxPurchaseQuantity:
		return fmt.Errorf("%w: quantity must not exceed %d", ErrInvalidRequest, MaxPurchaseQuantity)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// MaxPurchaseQuantity bounds one purchase, so a single call cannot be asked to move a number a
// stack cannot hold or a limit cannot count.
const MaxPurchaseQuantity = 100

// PurchaseResult is what a purchase answers, and what a replay returns.
type PurchaseResult struct {
	PlayerID   uuid.UUID  `json:"player_id"`
	OfferID    string     `json:"offer_id"`
	Quantity   int64      `json:"quantity"`
	Balances   []Balance  `json:"balances"`
	Entries    []Entry    `json:"entries"`
	Items      []ItemMove `json:"items,omitempty"`
	Duplicates []ItemMove `json:"duplicates,omitempty"`
	// Instances is the copies of instanced items the purchase created (design/33).
	Instances []Instance `json:"instances,omitempty"`
	Replayed  bool       `json:"-"`
}

// RollRequest draws from a gacha pool: `Count` independent draws for one price. The price is the
// pool's cost multiplied by Count, which is what a ten-pull means and what a client cannot lie
// about.
//
// A roll names its pool either by PoolID or by Payment, never both: with Payment the service finds
// the payment_match pool whose cost is exactly that payment. A roll by payment is a single draw.
type RollRequest struct {
	PlayerID uuid.UUID
	PoolID   string
	Payment  []PaymentEntry
	Count    int64
	Key      string
}

// PaymentEntry is one line of a payment: an amount of one currency, or of one item.
type PaymentEntry struct {
	Currency string `json:"currency,omitempty"`
	Item     string `json:"item,omitempty"`
	Amount   int64  `json:"amount"`
}

// Validate checks the shape of a roll.
func (r RollRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.PoolID != "" && len(r.Payment) > 0:
		return fmt.Errorf("%w: name the pool by pool_id or by payment, not both", ErrInvalidRequest)
	case r.PoolID == "" && len(r.Payment) == 0:
		return fmt.Errorf("%w: pool_id or payment is required", ErrInvalidRequest)
	case len(r.Payment) > 0 && r.Count != 1:
		return fmt.Errorf("%w: a roll by payment is a single draw; count must be absent or 1", ErrInvalidRequest)
	case r.Count <= 0:
		return fmt.Errorf("%w: count must be positive", ErrInvalidRequest)
	case r.Count > MaxBundleCount:
		// A count above the default is not refused here: whether it is on offer depends on the
		// pool, which this request alone cannot answer. The store asks the pool.
		return fmt.Errorf("%w: count must not exceed %d", ErrInvalidRequest, MaxBundleCount)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	for _, e := range r.Payment {
		if (e.Currency == "") == (e.Item == "") || e.Amount <= 0 {
			return fmt.Errorf("%w: each payment entry names a currency or an item, and a positive amount", ErrInvalidRequest)
		}
	}
	return nil
}

// DefaultMaxRollCount is how many draws one roll may ask for on a pool that declares no
// max_count. It is a default, not a ceiling: a pool may declare its own max_count (up to
// MaxBundleCount) or a bundle of an exact larger size.
const DefaultMaxRollCount = 10

// MaxBundleCount is the hard ceiling on one request, matching the bundle ceiling the rules accept.
// Anything above it is refused before the pool is read, because it is absurd rather than large.
const MaxBundleCount = 100

// Draw is one draw's outcome.
type Draw struct {
	Item   string `json:"item"`
	Rarity string `json:"rarity,omitempty"`
	// Duplicate is true when the draw landed on a possession the player already had and the
	// pool's duplicate policy applied.
	Duplicate bool `json:"duplicate"`
	// Paid is what a duplicate converted to, if the policy converts. Zero when it was ignored
	// or the draw was not a duplicate.
	PaidCurrency string `json:"paid_currency,omitempty"`
	PaidAmount   int64  `json:"paid_amount,omitempty"`
	// CopyItem is the item a copy_currency duplicate granted one of, when it granted one. Empty
	// for every other policy, for a draw that was not a duplicate, and for a copy the item's
	// max_stack had no room for. The grant itself, with the total held afterwards, is in the
	// roll's Items.
	CopyItem string `json:"copy_item,omitempty"`
	// FromPity is true when pity forced this draw's rarity, so a support ticket can be answered
	// with the pool's own rule rather than a guess.
	FromPity bool `json:"from_pity,omitempty"`
	// Instance is the copy this draw created, when the item is instanced (design/33): its ref and
	// the attributes it was rolled with. Absent for every other draw.
	Instance *InstanceRef `json:"instance,omitempty"`
}

// RollResult is what a roll answers, and what a replay returns. Release names the config release
// the pool was read from, and Pity is the counter as it stands after the roll.
type RollResult struct {
	PlayerID uuid.UUID  `json:"player_id"`
	PoolID   string     `json:"pool_id"`
	Release  string     `json:"release,omitempty"`
	Count    int64      `json:"count"`
	Draws    []Draw     `json:"draws"`
	Balances []Balance  `json:"balances"`
	Entries  []Entry    `json:"entries"`
	Items    []ItemMove `json:"items,omitempty"`
	// Consumed is the items the pool's cost removed from the player's inventory. Items, above, is
	// what the draws granted.
	Consumed []ItemMove `json:"consumed,omitempty"`
	Pity     int64      `json:"pity"`
	Replayed bool       `json:"-"`
}

// ClaimRequest claims the next reachable step of a track. The caller names the track and no
// step: which step is claimable is the server's answer, computed from the counter, so a client
// cannot skip ahead and cannot be paid twice for one rung.
type ClaimRequest struct {
	PlayerID uuid.UUID
	TrackID  string
	Key      string
}

// Validate checks the shape of a claim.
func (r ClaimRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.TrackID == "":
		return fmt.Errorf("%w: track_id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// ClaimResult is what a claim answers. The fields of the grant it made are flattened in, so a
// client applies one body the same way it applies any other payout.
type ClaimResult struct {
	PlayerID uuid.UUID  `json:"player_id"`
	TrackID  string     `json:"track_id"`
	Period   string     `json:"period"`
	Step     int        `json:"step"`
	Target   int64      `json:"target"`
	Class    string     `json:"class"`
	Balances []Balance  `json:"balances"`
	Entries  []Entry    `json:"entries"`
	Items    []ItemMove `json:"items,omitempty"`
	// Duplicates follows the same meaning as everywhere else: a possession the player already
	// had, which a rank-up reward or an event skin can easily be.
	Duplicates []ItemMove `json:"duplicates,omitempty"`
	// Instances is the copies of instanced items the claim created (design/33).
	Instances []Instance `json:"instances,omitempty"`
	Replayed  bool       `json:"-"`
}

// StepState is one rung of a track as the player route reports it.
type StepState struct {
	Step      int    `json:"step"`
	Target    int64  `json:"target"`
	Class     string `json:"class"`
	Reached   bool   `json:"reached"`
	Claimed   bool   `json:"claimed"`
	Claimable bool   `json:"claimable"`
}

// TrackState is one track's progress for one player, in one period.
type TrackState struct {
	TrackID string `json:"track_id"`
	// Counter is set for a legacy counter track and empty for a fact track; On is the fact the
	// track listens to, always set for a loaded track.
	Counter string `json:"counter"`
	On      string `json:"on,omitempty"`
	Period  string `json:"period"`
	// Value is where the track stands: the total for a cumulative counter, the present value for a
	// gauge — a streak of 0 after a loss, even though Best still says 5 — and the value a fact
	// track's own row has accumulated.
	Value int64 `json:"value"`
	// Best is the high-water mark a step is measured against. For a gauge counter it is the peak in
	// this period, which is why a streak rung stays reached after the loss that ended the streak;
	// for a fact track it is the best value the track has ever held in any period. A cumulative
	// counter's best equals its value, because a cumulative counter never comes down; carrying it
	// for both means a client reads one field either way.
	Best   int64  `json:"best"`
	Mode   string `json:"mode"`
	Repeat bool   `json:"repeat"`
	// AutoClaim is true when the track pays its steps itself on the report that reaches them, so a
	// client does not offer a claim button for it. Absent for an ordinary track.
	AutoClaim bool        `json:"auto_claim,omitempty"`
	Steps     []StepState `json:"steps"`
	// Repetition is how many times a repeating track has been completed; it is part of a claim's
	// key, so a client needs it to reason about which rung it is on.
	Repetition int `json:"repetition"`
}

// ProgressRequest reports that a counter advanced for a player. The game server sends these; it
// names a counter the task documents listen to and a delta, never a reward.
//
// A report is keyed by the caller (the game server's match id is the natural key), so a retried
// report advances the counter once.
type ProgressRequest struct {
	PlayerID uuid.UUID
	Counter  string
	Delta    int64
	Key      string
	Reason   string
	Ref      string
}

// Validate checks the shape of a progress report.
func (r ProgressRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.Counter == "":
		return fmt.Errorf("%w: counter is required", ErrInvalidRequest)
	case r.Delta <= 0:
		return fmt.Errorf("%w: delta must be positive", ErrInvalidRequest)
	case r.Delta > MaxProgressDelta:
		return fmt.Errorf("%w: delta must not exceed %d", ErrInvalidRequest, MaxProgressDelta)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// MaxProgressDelta bounds one report, so a single call cannot add a counter value that would
// take several lifetimes to earn legitimately.
const MaxProgressDelta = 1_000_000

// TrackProgress is one track's standing after a report: the value it holds in the period the report
// landed in, and the high-water mark its steps are measured against — the peak within that period
// for a gauge counter, the best value the track has ever held for a fact track.
type TrackProgress struct {
	TrackID string `json:"track_id"`
	Period  string `json:"period"`
	// Value is the counter after the report: the total for a cumulative counter, the value just set
	// for a gauge, the value a fact track's row has accumulated.
	Value int64 `json:"value"`
	// Best is the high-water mark after the report. It is answered here because it is what a step is
	// measured against: a game server reading "did this win complete the streak ladder" needs the
	// peak, not just the present.
	Best int64 `json:"best"`
}

// FactRequest is one fact report: which player, which declared fact, its typed fields, and the
// caller's key. It never names a reward — what a fact is worth is a track's step, claimed on the
// player plane.
type FactRequest struct {
	PlayerID uuid.UUID
	Fact     string
	Fields   map[string]json.RawMessage
	Key      string
	Reason   string
	Ref      string
}

// Validate checks the shape of a fact report before the store touches it.
func (r FactRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.Fact == "":
		return fmt.Errorf("%w: fact is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// FactResult is what a fact report answers: where each track listening to that fact now stands.
type FactResult struct {
	PlayerID uuid.UUID       `json:"player_id"`
	Fact     string          `json:"fact"`
	Tracks   []TrackProgress `json:"tracks"`
	// Triggers is what each entitlement trigger listening to this fact did. Absent when none
	// listens, so a deployment without triggers answers exactly what it always did.
	Triggers []TriggerOutcome `json:"triggers,omitempty"`
	// AutoClaims is what the auto_claim tracks paid because this report moved them past a step.
	// Absent when no step was paid or refused, so a deployment without auto_claim answers exactly
	// what it always did.
	AutoClaims []AutoClaimOutcome `json:"auto_claims,omitempty"`
	Key        string             `json:"key"`
	Replayed   bool               `json:"-"`
}

// The results an auto-claimed step can have.
const (
	// AutoClaimPaid: the step's reward class was paid and the step recorded as claimed.
	AutoClaimPaid = "claimed"
	// AutoClaimRefused: a guard or ceiling refused the payment. The report still counted, nothing
	// was recorded as claimed, and the step stays claimable by the player.
	AutoClaimRefused = "refused"
)

// AutoClaimOutcome is what one auto_claim step did for one report. A refusal is a result, not an
// error: the fact or progress is recorded either way.
type AutoClaimOutcome struct {
	TrackID string `json:"track_id"`
	Period  string `json:"period"`
	Step    int    `json:"step"`
	Target  int64  `json:"target"`
	Class   string `json:"class"`
	Result  string `json:"result"`
	// Code is the refusal's reason, the same words a player claim's error code uses; empty when paid.
	Code     string     `json:"code,omitempty"`
	Balances []Balance  `json:"balances,omitempty"`
	Items    []ItemMove `json:"items,omitempty"`
	// Duplicates follows the meaning it has on a claim.
	Duplicates []ItemMove `json:"duplicates,omitempty"`
	// Instances is the copies of instanced items the step created (design/33).
	Instances []Instance `json:"instances,omitempty"`
}

// The results a trigger can have.
const (
	TriggerMinted  = "minted"
	TriggerSkipped = "skipped"
	TriggerRefused = "refused"
)

// TriggerOutcome is what one trigger did for one fact report. A refusal is a result, not an
// error: the fact is recorded either way.
type TriggerOutcome struct {
	Index         int        `json:"index"`
	Kind          string     `json:"kind"`
	Result        string     `json:"result"`
	EntitlementID *uuid.UUID `json:"entitlement_id,omitempty"`
	Class         string     `json:"class,omitempty"`
	AvailableAt   *time.Time `json:"available_at,omitempty"`
	// Code is the refusal's error code (the one the create route would answer), or for a skip the
	// reason: when_not_met or no_pick_matched.
	Code string `json:"code,omitempty"`
}

// ProgressResult is what a report answers: where each listening track now stands.
type ProgressResult struct {
	PlayerID   uuid.UUID          `json:"player_id"`
	Counter    string             `json:"counter"`
	Tracks     []TrackProgress    `json:"tracks"`
	AutoClaims []AutoClaimOutcome `json:"auto_claims,omitempty"`
	Key        string             `json:"key"`
	Replayed   bool               `json:"-"`
}

// GaugeRequest reports the present value of a gauge counter. Where a progress report says "one more
// of these happened", a gauge report says "this is how many there are now": a current run length is 5
// while it runs and 0 the moment it ends, and the game server knows both numbers, so it sends the value
// rather than a delta.
//
// It is keyed like every other internal call — the match id is the natural key — so a retried report
// sets the same value twice rather than counting anything twice.
type GaugeRequest struct {
	PlayerID uuid.UUID
	Counter  string
	Value    int64
	Key      string
	Reason   string
	Ref      string
}

// Validate checks the shape of a gauge report.
//
// Zero is a legal value and a negative one is not: zero is what a streak is after a loss, which is
// the whole point of a gauge, and a negative streak has no meaning to any track. The ceiling is the
// same one a delta has, for the same reason — a single call must not be able to claim a lifetime
// ladder's top rung, and a gauge's high-water mark is exactly what those rungs are compared against.
func (r GaugeRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.Counter == "":
		return fmt.Errorf("%w: counter is required", ErrInvalidRequest)
	case r.Value < 0:
		return fmt.Errorf("%w: value must be zero or more; a gauge counter cannot go below zero", ErrInvalidRequest)
	case r.Value > MaxProgressDelta:
		return fmt.Errorf("%w: value must not exceed %d", ErrInvalidRequest, MaxProgressDelta)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// GaugeResult is what a gauge report answers: where each track on the counter now stands, with both
// numbers, because the two answer different questions. Value is "what the streak is now"; Best is
// "how high it has ever been in this track's period", which is what a step's target is compared
// against and therefore what a client needs to say a streak achievement was reached.
//
// It is a list for the same reason ProgressResult is: one set fans out to every track on the counter,
// and a counter may legitimately carry a daily streak and a lifetime one at once. The daily track's
// peak is today's; the lifetime track's peak is the player's best ever, because a lifetime term's
// period is "all".
type GaugeResult struct {
	PlayerID   uuid.UUID          `json:"player_id"`
	Counter    string             `json:"counter"`
	Tracks     []TrackProgress    `json:"tracks"`
	AutoClaims []AutoClaimOutcome `json:"auto_claims,omitempty"`
	Key        string             `json:"key"`
	Replayed   bool               `json:"-"`
}

// The two modes of the economy.trust document. In observe a would-be refusal is counted and the call
// proceeds as before; in enforce it is refused (or, in a match report, clamped or dropped).
const (
	TrustObserve = "observe"
	TrustEnforce = "enforce"
)

// TierDedicated is the only tier R0 pays: a match on a platform-run game server.
const TierDedicated = "dedicated"

// The R0 refusals (design 32). They are sentinels like the rest so the API maps them in one place.
var (
	// ErrGrantRouteClosed: a /grants call for a class that economy.trust does not mark grant_route.
	// Reward-class payouts go through a match report, so a leaked key cannot pay them one unit at a
	// time under keys it composes.
	ErrGrantRouteClosed = errors.New("class is not payable through grants")
	// ErrRewardBudgetExceeded: the payout would pass a per-player item, currency or match-count
	// budget of economy.trust inside its window.
	ErrRewardBudgetExceeded = errors.New("reward budget exceeded")
	// ErrOriginNotSupported: a match report for a match whose origin is not dedicated. P2P-origin
	// matches pay nothing until design 32 R3.
	ErrOriginNotSupported = errors.New("match origin not supported")
)

// MatchReportLine is one reward class a server claims a player earned in a match, and how many
// times: a mission bundle is count 1, a pickup class is the number of pickups. The amount of one
// unit still comes from the class (T2); the server names a class and a count, never a quantity.
type MatchReportLine struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// MatchReportPlayer is what one player earned in the match.
type MatchReportPlayer struct {
	PlayerID uuid.UUID
	Rewards  []MatchReportLine
	// Reported is what the server reported when a hook lowered Rewards (design/44 §3): the
	// replay hash and the recorded request are of the report, not of the hook's answer. Nil
	// means Rewards is the report.
	Reported []MatchReportLine
}

// ReportedLines is what the server reported: Reported when a hook changed Rewards, else Rewards.
func (p MatchReportPlayer) ReportedLines() []MatchReportLine {
	if p.Reported != nil {
		return p.Reported
	}
	return p.Rewards
}

// MatchReportRequest is the whole match in one body. Each player is applied in its own
// transaction, keyed by (player, match): one player's refusal does not hold back the others, and a
// retry of the whole body pays whoever has not been paid.
type MatchReportRequest struct {
	MatchID uuid.UUID
	Players []MatchReportPlayer
}

// Bounds of a report body.
const (
	MaxReportPlayers = 64
	MaxReportLines   = 64
	// MaxReportCount bounds one line's count before any limit is consulted; it is a sanity bound on
	// the arithmetic, not a limit on rewards.
	MaxReportCount = 1_000_000
)

// Validate checks the shape of a match report.
func (r MatchReportRequest) Validate() error {
	if r.MatchID == uuid.Nil() {
		return fmt.Errorf("%w: match_id is required", ErrInvalidRequest)
	}
	if len(r.Players) == 0 || len(r.Players) > MaxReportPlayers {
		return fmt.Errorf("%w: players must hold 1-%d entries", ErrInvalidRequest, MaxReportPlayers)
	}
	seenPlayer := map[uuid.UUID]bool{}
	for _, p := range r.Players {
		if p.PlayerID == uuid.Nil() {
			return fmt.Errorf("%w: every player needs a player_id", ErrInvalidRequest)
		}
		if seenPlayer[p.PlayerID] {
			return fmt.Errorf("%w: player %s is reported twice; one entry per player", ErrInvalidRequest, p.PlayerID)
		}
		seenPlayer[p.PlayerID] = true
		if len(p.Rewards) == 0 || len(p.Rewards) > MaxReportLines {
			return fmt.Errorf("%w: rewards of %s must hold 1-%d lines", ErrInvalidRequest, p.PlayerID, MaxReportLines)
		}
		seenClass := map[string]bool{}
		for _, l := range p.Rewards {
			switch {
			case l.Class == "":
				return fmt.Errorf("%w: a reward line needs a class", ErrInvalidRequest)
			case l.Count < 1 || l.Count > MaxReportCount:
				return fmt.Errorf("%w: count of %q must be 1-%d", ErrInvalidRequest, l.Class, MaxReportCount)
			case seenClass[l.Class]:
				return fmt.Errorf("%w: class %q appears twice for %s; a class pays once per match, with its count", ErrInvalidRequest, l.Class, p.PlayerID)
			}
			seenClass[l.Class] = true
		}
	}
	return nil
}

// The outcomes of one reward line.
const (
	LinePaid    = "paid"    // paid as asked
	LineClamped = "clamped" // paid, but fewer than asked
	LineDropped = "dropped" // paid nothing
)

// MatchReportLineResult is what became of one requested line. Reason names the first limit that
// cut it ("" when paid as asked): class_unlisted, class_count, max_classes, unit_cap, budget,
// stack_full, instance_limit or money_ceiling. instance_limit is a class that grants copies of an
// instanced item the player already holds as many of as the rules allow (design/33): the line is
// cut to the copies that fit, and what is withheld becomes nothing.
type MatchReportLineResult struct {
	Class     string `json:"class"`
	Requested int64  `json:"requested"`
	Paid      int64  `json:"paid"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
}

// Per-player report statuses.
const (
	ReportApplied = "applied"
	ReportRefused = "refused"
)

// MatchReportPlayerResult is one player's answer: what each line became, and what moved. It is
// stored beside the idempotency key, so a replay answers exactly this.
type MatchReportPlayerResult struct {
	PlayerID uuid.UUID `json:"player_id"`
	Status   string    `json:"status"`
	// Code and Retryable are set for a refused player. A retryable refusal wrote nothing and may be
	// sent again (the platform's match record can arrive after the server's report).
	Code      string                  `json:"code,omitempty"`
	Retryable bool                    `json:"retryable,omitempty"`
	Rewards   []MatchReportLineResult `json:"rewards,omitempty"`
	// Violations are the limits the report met, one entry per limit and unit (for example
	// "budget:item:resource.fire_essence"). In observe mode they were counted and not applied.
	Violations []string   `json:"violations,omitempty"`
	Balances   []Balance  `json:"balances,omitempty"`
	Items      []ItemMove `json:"items,omitempty"`
	Duplicates []ItemMove `json:"duplicates,omitempty"`
	// Instances is the copies of instanced items the report created (design/33).
	Instances []Instance `json:"instances,omitempty"`
	Hash      string     `json:"request_hash,omitempty"`
	Replayed  bool       `json:"-"`
}

// MatchReportResult is the answer to a whole report.
type MatchReportResult struct {
	MatchID uuid.UUID
	Mode    string
	Players []MatchReportPlayerResult
}
