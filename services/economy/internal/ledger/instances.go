package ledger

import (
	"errors"
	"fmt"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/instances"
)

// Instanced items (design/33): the requests, results and refusals of the two keyed calls a
// player makes on a copy they hold, and the shape a copy has wherever a result names one.

// The op names of the two calls, stored in idempotency.op like the others.
const (
	// OpInstanceUpgrade spends materials to raise one copy's level.
	OpInstanceUpgrade = "instance_upgrade"
	// OpInstanceDismantle destroys one copy for the item's declared grants.
	OpInstanceDismantle = "instance_dismantle"
)

// The refusals the instance rules raise are that package's own sentinels, named here so the API's
// error table reads every status from one place, as ErrAttrsAboveMax is.
var (
	// ErrNotInstanced: the item exists but is not declared under `instances.items`.
	ErrNotInstanced = instances.ErrNotInstanced
	// ErrMaterialUnknown: an upgrade's pot names an item that is not a declared material.
	ErrMaterialUnknown = instances.ErrMaterialUnknown
	// ErrPotNotExact: the pot's total is not the cost of a whole number of levels. The error in
	// the chain is an *instances.PotError carrying the totals that are.
	ErrPotNotExact = instances.ErrPotNotExact
	// ErrInstanceMaxLevel: the copy is at max_level, or the pot would carry it past.
	ErrInstanceMaxLevel = instances.ErrMaxLevel
	// ErrInvalidPot: a pot that is not a pot (a negative amount, or one no pot could hold).
	ErrInvalidPot = instances.ErrInvalidPot
)

var (
	// ErrInstanceNotFound: the player holds no copy of that item under that unique_ref. It is the
	// answer for another player's ref too: a ref is only ever looked up among the caller's rows.
	ErrInstanceNotFound = errors.New("instance not found")
	// ErrInstanceLimit: a grant or a roll that would give a player more copies of one instanced
	// item than `instances.max_per_item`. Refused whole, so nothing is charged.
	ErrInstanceLimit = errors.New("instance limit reached")
	// ErrReleaseChanged: an upgrade that named the release its odds were worked out under, and
	// another release is in force. Nothing is spent; the caller reads the rules again.
	ErrReleaseChanged = errors.New("the rules were republished")
)

// MaxUniqueRefLength bounds a unique_ref a caller may name. The service mints 12 characters; the
// bound is looser so a ref minted under a later length still reads.
const MaxUniqueRefLength = 32

// ValidUniqueRef reports whether s could name a copy: 1 to MaxUniqueRefLength characters of
// [0-9a-z], which is the alphabet the service mints refs from.
func ValidUniqueRef(s string) bool {
	if s == "" || len(s) > MaxUniqueRefLength {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

// InstanceRef is the copy a draw produced: its ref and the attributes it was rolled with.
type InstanceRef struct {
	UniqueRef string     `json:"unique_ref"`
	Attrs     AttrsState `json:"attrs"`
}

// Instance is one copy of an instanced item.
type Instance struct {
	Item      string     `json:"item"`
	UniqueRef string     `json:"unique_ref"`
	Attrs     AttrsState `json:"attrs"`
}

// InstanceUpgradeRequest spends Materials on one copy. The player names the copy and the pot;
// how many levels that buys, and what they roll, is the rules' answer.
type InstanceUpgradeRequest struct {
	PlayerID  uuid.UUID
	ItemID    string
	UniqueRef string
	Materials []instances.Material
	Key       string
	// Release, when set, is the config release the caller computed its preview under. An
	// upgrade is refused with ErrReleaseChanged when another is in force.
	Release string
}

// Validate checks the shape of an upgrade. What the pot may hold is the rules' to say, an empty
// pot included: its total is 0, which the rules refuse as not exact, with the totals that are.
func (r InstanceUpgradeRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.ItemID):
		return fmt.Errorf("%w: item is required and must be a valid item name", ErrInvalidRequest)
	case !ValidUniqueRef(r.UniqueRef):
		return fmt.Errorf("%w: unique_ref must be 1-%d characters of [0-9a-z]", ErrInvalidRequest, MaxUniqueRefLength)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case len(r.Materials) > instances.MaxPotLegs:
		return fmt.Errorf("%w: at most %d materials per call", ErrInvalidRequest, instances.MaxPotLegs)
	case len(r.Release) > MaxKeyLength:
		return fmt.Errorf("%w: release is longer than %d characters", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// InstanceUpgradeResult is what an upgrade answers, and what a replay returns: every level's
// weights and outcome, so the odds a player was shown can be checked against the ones used.
type InstanceUpgradeResult struct {
	PlayerID    uuid.UUID        `json:"player_id"`
	Item        string           `json:"item"`
	UniqueRef   string           `json:"unique_ref"`
	Release     string           `json:"release,omitempty"`
	LevelBefore int64            `json:"level_before"`
	LevelAfter  int64            `json:"level_after"`
	Steps       []instances.Step `json:"steps"`
	Attrs       AttrsState       `json:"attrs"`
	// Consumed is the materials taken, in item-id order, each with what the player has left.
	Consumed []ItemMove `json:"consumed"`
	Replayed bool       `json:"-"`
}

// InstanceDismantleRequest destroys one copy for the item's declared grants.
type InstanceDismantleRequest struct {
	PlayerID  uuid.UUID
	ItemID    string
	UniqueRef string
	Key       string
}

// Validate checks the shape of a dismantle.
func (r InstanceDismantleRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.ItemID):
		return fmt.Errorf("%w: item is required and must be a valid item name", ErrInvalidRequest)
	case !ValidUniqueRef(r.UniqueRef):
		return fmt.Errorf("%w: unique_ref must be 1-%d characters of [0-9a-z]", ErrInvalidRequest, MaxUniqueRefLength)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	}
	return nil
}

// InstanceDismantleResult is what a dismantle answers: what the copy was turned into.
type InstanceDismantleResult struct {
	PlayerID  uuid.UUID `json:"player_id"`
	Item      string    `json:"item"`
	UniqueRef string    `json:"unique_ref"`
	// Items is what the player was granted, each with the total now held. Empty for an item
	// whose dismantle list is empty.
	Items    []ItemMove `json:"items"`
	Replayed bool       `json:"-"`
}
