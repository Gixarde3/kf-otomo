// Package entitlement holds the value types and the errors of an entitlement: a reward owed to
// a player, claimable once, not before a time, and paid through a reward class when it is
// claimed.
//
// The shape is the platform's, not one game's. A box that opens on a timer, a compensation
// grant after an incident, an event mail, a pre-registration reward and a daily box are the
// same row with a different Kind, Rule and AvailableAt. None of them needs a table of its own,
// none of them names an amount, and the amount is whatever the reward class configured for
// Rule says it is (T2) — which is what keeps a caller from inventing value.
//
// Meta is the one field this package does not interpret, and the store does not decode it: it
// travels as bytes from the caller to the column and back, so an instance can put a box's
// flavour text, a ticket number or an event id in it without the platform growing a column (or
// a validator) per game. It never carries value: a reward is paid through Rule and the ledger,
// never through a field the game writes.
//
// Like package ledger, nothing here touches Postgres or HTTP.
package entitlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
)

// MaxMetaBytes bounds meta. It is a size cap and nothing else: the platform does not look
// inside the document, does not require a shape, and does not know a single key in it. The cap
// exists so meta cannot become a document store, and the column carries the same limit as a
// CHECK so a caller that bypasses this package is refused by the schema rather than trusted.
const MaxMetaBytes = 8 << 10

// The errors a caller of the entitlement store maps onto a status. They are sentinels for the
// same reason the ledger's are: the API layer must be able to tell the cases apart, and a case
// this package does not raise is a bug rather than a new status.
var (
	// ErrInvalidRequest: the request is malformed in a way the store will not guess at.
	ErrInvalidRequest = errors.New("invalid entitlement request")
	// ErrKindUnknown: the kind is not declared in the instance's rules. Closed by default:
	// a kind the platform was not told about cannot mint a reward, so a typo is refused
	// rather than stored (the same rule extensions follow).
	ErrKindUnknown = errors.New("entitlement kind unknown")
	// ErrCap: the player already holds the kind's max_open unclaimed entitlements.
	ErrCap = errors.New("entitlement cap reached")
	// ErrNotFound: no entitlement with that id, or none of that id belongs to this player.
	// The two are one error on purpose: a caller has no business learning that another
	// player's entitlement exists.
	ErrNotFound = errors.New("entitlement not found")
	// ErrNotReady: the entitlement exists and is unclaimed, but available_at has not
	// arrived. Nothing is paid, and the row is untouched.
	ErrNotReady = errors.New("entitlement not ready")
	// ErrClaimed: the entitlement was already claimed. The payout itself is idempotent on the
	// entitlement id (the ledger's key), so this is an answer about the row, not a second
	// charge; see store.Entitlements.Claim.
	ErrClaimed = errors.New("entitlement already claimed")
	// ErrKeyReused: the caller's create key already made an entitlement with a different kind
	// or rule. Answering the stored one would be a lie about what was created.
	ErrKeyReused = errors.New("entitlement idempotency key reused")
	// ErrClassNotAllowed: the class is declared, but the kind's `classes` list does not include
	// it. It stops a cheap kind from being minted with an expensive class.
	ErrClassNotAllowed = errors.New("reward class not allowed for this entitlement kind")
	// ErrMintLimited: the player has already been given the kind's mint_limit of rows inside the
	// rolling window. Claimed rows count; only time makes room.
	ErrMintLimited = errors.New("entitlement mint limit reached")
	// ErrOutOfRange: available_at - now falls outside the kind's delay bounds.
	ErrOutOfRange = errors.New("available_at is outside the kind's delay bounds")
	// ErrPlayerNotFound: identity has no such player, so no row is recorded for the id.
	ErrPlayerNotFound = errors.New("player not found")
	// ErrPlayersUnavailable: the identity check could not be made (session unreachable or
	// answering something unexpected). Nothing is minted: an unanswered question is not a yes.
	ErrPlayersUnavailable = errors.New("player check unavailable")
	// ErrExpired: the row has an expires_at and it has passed (a gift a player did not open in
	// time, or one whose campaign staff cancelled). Nothing is paid, and the row stays as the
	// record that it was owed.
	ErrExpired = errors.New("entitlement expired")
	// ErrNotPlayerClaimable: the player tried to open a row whose kind does not declare
	// player_claim. To the player it is answered as not found, like another player's row.
	ErrNotPlayerClaimable = errors.New("entitlement kind is not opened by the player")
	// ErrEarlyNotOffered: the kind declares no early_claim, so there is no price to read.
	ErrEarlyNotOffered = errors.New("early claim not offered for this entitlement kind")
	// ErrClassUnknown is what a rule that names no configured reward class answers. It is the
	// ledger's own sentinel rather than a second error for the same condition: the class is
	// unknown to one rules document, read by one transaction.
	ErrClassUnknown = ledger.ErrUnknownRewardClass
)

// PlayerChecker answers whether a player exists in the platform's identity. A nil error means
// the player exists; ErrPlayerNotFound means identity said no; anything else is wrapped in
// ErrPlayersUnavailable. The store holds this seam rather than a client, so the economy depends
// on a question and not on which service answers it.
type PlayerChecker interface {
	CheckPlayer(ctx context.Context, id uuid.UUID) error
}

// Entitlement is one reward owed to one player: the id a claim names, who it is owed to, the
// instance's kind and the reward class it pays, when it becomes claimable, and — once it has
// been paid — when it was claimed. Meta is the caller's opaque document.
type Entitlement struct {
	ID          uuid.UUID       `json:"id"`
	PlayerID    uuid.UUID       `json:"player_id"`
	Kind        string          `json:"kind"`
	Rule        string          `json:"rule"`
	Source      string          `json:"source"`
	AvailableAt time.Time       `json:"available_at"`
	ClaimedAt   *time.Time      `json:"claimed_at"`
	Meta        json.RawMessage `json:"meta"`
	CreatedAt   time.Time       `json:"created_at"`
	// ExpiresAt is when the row stops being claimable; nil means never.
	ExpiresAt *time.Time `json:"expires_at"`
	// CampaignID names the gift campaign the row was delivered from; nil for every other row.
	CampaignID *uuid.UUID `json:"campaign_id,omitempty"`
}

// Expired reports whether the row can no longer be claimed at now.
func (e Entitlement) Expired(now time.Time) bool {
	return e.ExpiresAt != nil && !now.Before(*e.ExpiresAt)
}

// CreateRequest is one call into the create path: a reward owed to a player, by which kind, for
// which configured class, and from when.
type CreateRequest struct {
	PlayerID    uuid.UUID
	Kind        string          // a kind the instance declares; never a free-form label
	Rule        string          // a configured reward class; never an amount
	Source      string          // audit only: what created this row
	AvailableAt time.Time       // zero means claimable now
	Meta        json.RawMessage // opaque; stored and returned untouched
	Key         string          // optional: the caller's key for this create
	ExpiresAt   time.Time       // zero means the row never expires
	CampaignID  uuid.UUID       // the gift campaign delivering the row; Nil for every other mint
}

// Validate checks the shape of a create request. What kind is declared and what a class pays
// is the store's question, because only it holds the rules.
func (r CreateRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case r.Kind == "":
		return fmt.Errorf("%w: kind is required", ErrInvalidRequest)
	case r.Rule == "":
		return fmt.Errorf("%w: rule is required", ErrInvalidRequest)
	case r.Key != "" && !ledger.ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, ledger.MaxKeyLength)
	case len(r.Source) > ledger.MaxKeyLength:
		return fmt.Errorf("%w: source is longer than %d characters", ErrInvalidRequest, ledger.MaxKeyLength)
	case len(r.Meta) > MaxMetaBytes:
		return fmt.Errorf("%w: meta is longer than %d bytes", ErrInvalidRequest, MaxMetaBytes)
	case !r.ExpiresAt.IsZero() && !r.AvailableAt.IsZero() && !r.ExpiresAt.After(r.AvailableAt):
		return fmt.Errorf("%w: expires_at must be after available_at", ErrInvalidRequest)
	}
	return nil
}

// ClaimResult is what a claim answers.
//
// Applied is true when this call paid the class and false when it found the payment already
// made — the concurrent case, where two claims raced and the ledger's key let exactly one of
// them through. Balances are the balances after the payout (the ones the winner observed, for
// the loser), so a caller can render the wallet without a second read.
type ClaimResult struct {
	Applied  bool             `json:"applied"`
	Balances []ledger.Balance `json:"balances"`

	// Items is what a claim paid that is not a balance: the item journal's moves, empty (never
	// null) when the class pays only currency. Duplicates are the possessions the class named that
	// the player already held, and Instances the copies of instanced items it rolled, each with
	// its attributes, exactly as the ledger answers a grant.
	Items      []ledger.ItemMove `json:"items"`
	Duplicates []ledger.ItemMove `json:"duplicates,omitempty"`
	Instances  []ledger.Instance `json:"instances,omitempty"`
}

// ClaimResultOf is the claim answer for a ledger result.
func ClaimResultOf(res ledger.Result) ClaimResult {
	items := res.Items
	if items == nil {
		items = []ledger.ItemMove{}
	}
	return ClaimResult{Applied: !res.Replayed, Balances: res.Balances, Items: items,
		Duplicates: res.Duplicates, Instances: res.Instances}
}

// Cost is one currency of an early-claim charge.
type Cost struct {
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

// EarlyClaimRequest is a claim that may charge for being early. Key is the caller's retry key:
// the charge and the payout are one transaction recorded under it.
type EarlyClaimRequest struct {
	ID       uuid.UUID
	PlayerID uuid.UUID
	Key      string
}

// EarlyClaimResult is what an early-flagged claim answers: the ordinary claim answer plus what the
// wallet was charged. Charged is an empty list when the row was already due.
type EarlyClaimResult struct {
	ClaimResult
	EntitlementID uuid.UUID `json:"entitlement_id"`
	Early         bool      `json:"early"`
	Charged       []Cost    `json:"charged"`
	Replayed      bool      `json:"replayed"`
}

// EarlyPrice is what claiming a row now would cost. Cost is empty when the row is already due.
type EarlyPrice struct {
	Cost        []Cost    `json:"cost"`
	AvailableAt time.Time `json:"available_at"`
}
