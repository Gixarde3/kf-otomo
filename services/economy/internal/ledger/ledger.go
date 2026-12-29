// Package ledger holds the value types and the errors of the ledger, and nothing that
// touches Postgres or HTTP.
//
// Money is an int64 count of minor units throughout. There is no float anywhere in this
// service, and none may be added: design/24 §2.2 says "no floats, ever", and the reason is
// arithmetic that has to be exact when it is summed a million times.
//
// The three operations are the two primitives EC-B2 asks for plus the match-reward path
// decided as T1/T2:
//
//	OpGrant  a configured reward class paid to a player, from a system:faucet account
//	OpLoot   the same payout, but only against a match the platform observed (T1)
//	OpSpend  money leaving a player for a system:sink account
//
// Nothing in this package decides which class a match pays or how much it is worth; that
// is rules, which the economy owns (T4).
package ledger

import (
	"errors"
	"fmt"
	"strings"

	"uuid"
)

// The op names stored in idempotency.op. They are also the `op` of every response, so an
// operator reading a row and an operator reading a body see the same three strings.
const (
	OpGrant = "grant"
	OpLoot  = "loot"
	OpSpend = "spend"
)

// Owner kinds, design/24 §2.2. A player account is one wallet in one currency; a system
// account is the other side of every pair.
const (
	OwnerPlayer = "player"
	OwnerFaucet = "system:faucet"
	OwnerSink   = "system:sink"
)

// MaxKeyLength bounds an idempotency key. A match id is 36 characters, so this is room for
// a caller's own key with a prefix and nothing unbounded.
const MaxKeyLength = 128

// The errors every caller of the ledger maps onto a status. They are sentinels so the API
// layer can be sure it has not invented a case the ledger does not raise; the detail a
// client needs beyond the code is in the message the API chooses.
var (
	// ErrUnknownRewardClass: the caller named a class this service does not have (T2).
	// It is refused before any row is touched.
	ErrUnknownRewardClass = errors.New("unknown reward class")
	// ErrUnknownCurrency: a spend named a currency this service does not hold.
	ErrUnknownCurrency = errors.New("unknown currency")
	// ErrBudgetExceeded: the grant would pass the faucet's ceiling for this player inside
	// its window (T3). The transaction is rolled back, so nothing of the call is written.
	ErrBudgetExceeded = errors.New("budget exceeded")
	// ErrInsufficientFunds: a spend whose debit would take a player account below zero.
	// Rolled back, so a multi-currency spend either moves all of it or none.
	ErrInsufficientFunds = errors.New("insufficient funds")
	// ErrMatchNotObserved: a match reward for a match (or a player in a match) the
	// platform has no record of (T1).
	ErrMatchNotObserved = errors.New("match not observed")
	// ErrIdempotencyReuse: the key is already spent on a different operation. Returning
	// the other operation's result would be a lie, so the call is refused instead.
	ErrIdempotencyReuse = errors.New("idempotency key reused")
	// ErrInvalidRequest: the request is malformed in a way the ledger will not guess at.
	ErrInvalidRequest = errors.New("invalid request")
	// ErrMinorSpendLimit: the player is a minor (Session's age state) and the debit would take
	// what they spent of that currency inside ECONOMY_MINOR_SPEND_WINDOW above its cap. Rolled
	// back like every other refusal.
	ErrMinorSpendLimit = errors.New("minor spend limit reached")
	// ErrAgeStateUnavailable: spend caps are configured and Session could not say how old the
	// player is. A cap that cannot be checked is not skipped: nothing is spent and the call can be
	// retried.
	ErrAgeStateUnavailable = errors.New("age state unavailable")
)

// Balance is one currency's balance after a call.
type Balance struct {
	Currency string `json:"currency"`
	Balance  int64  `json:"balance"`
}

// Entry is one appended row, as returned to the caller and stored as part of a result.
// A grant produces two (the player's and the faucet's), a spend two (the player's and the
// sink's), and they share a TxnID.
type Entry struct {
	ID        uuid.UUID `json:"id"`
	TxnID     uuid.UUID `json:"txn_id"`
	AccountID uuid.UUID `json:"account_id"`
	OwnerKind string    `json:"owner_kind"`
	Currency  string    `json:"currency"`
	Delta     int64     `json:"delta"`
	Reason    string    `json:"reason"`
	Ref       string    `json:"ref,omitempty"`
}

// Result is what a mutating call answers, and what idempotency stores. A replay returns this
// stored value unchanged — balances as of the original call, the entries it appended — so a
// client cannot tell a replay from the original except by Replayed, which is set on the value
// handed back and never stored.
type Result struct {
	PlayerID uuid.UUID `json:"player_id"`
	Op       string    `json:"op"`
	Key      string    `json:"key"`
	Class    string    `json:"class,omitempty"`
	Balances []Balance `json:"balances"`
	Entries  []Entry   `json:"entries"`

	// Items is what the call actually moved in the item journal, and Duplicates is what it
	// could not: a possession the player already had. They are separate lists because they
	// mean different things to a client — one is "you have this now", the other is "you drew
	// this again", and a game shows them differently.
	Items      []ItemMove `json:"items,omitempty"`
	Duplicates []ItemMove `json:"duplicates,omitempty"`

	// Instances is the copies of instanced items the call created (design/33), each with the ref
	// and the attributes it was rolled with. An instanced item is never a duplicate: every grant
	// of one is a new copy.
	Instances []Instance `json:"instances,omitempty"`

	// Replayed is true when this answer came out of idempotency rather than out of work done
	// now. It is not part of the stored result: the stored result is what the first call
	// answered, and a replay answers exactly that.
	Replayed bool `json:"-"`
}

// GrantRequest is one call into the grant path: who is paid, under which key, by which
// configured class, and — for a match reward — which match.
type GrantRequest struct {
	PlayerID uuid.UUID
	Key      string // the idempotency key; the match id for OpLoot (T2)
	Op       string // OpGrant, OpLoot or OpClaim
	Reason   string
	Ref      string
	Class    string    // a configured reward class; never an amount (T2)
	MatchID  uuid.UUID // zero for OpGrant, set for OpLoot

	// Gated marks a payout a game server chose (the /grants and /loot routes): the economy.trust
	// reward budget applies to it, and /grants additionally needs the class to be grant_route.
	// Entitlement claims, staff grants and the other internal paths leave it false: they are bounded
	// by their own mechanisms (mint limits, a reason and a role).
	Gated bool
}

// SpendRequest is one call into the spend path: what leaves a player's accounts, under
// which key. The caller supplies the price here because the primitive is what a purchase
// (EC-B5) or a roll (EC-B6) will call with a price it has already decided; no HTTP route
// exposes it yet.
type SpendRequest struct {
	PlayerID uuid.UUID
	Key      string
	Reason   string
	Ref      string
	Costs    []Cost
}

// Cost is one currency's debit, in minor units.
type Cost struct {
	Currency string
	Amount   int64
}

// Validate checks the shape of a grant request. It is deliberately strict about the op and
// the key, because both are what make the call replayable, and a call that cannot be
// replayed is one the caller will retry into a double payment.
func (r GrantRequest) Validate() error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case r.Op != OpGrant && r.Op != OpLoot && r.Op != OpClaim:
		return fmt.Errorf("%w: op %q is not one of %s, %s, %s", ErrInvalidRequest, r.Op, OpGrant, OpLoot, OpClaim)
	case r.Class == "":
		return fmt.Errorf("%w: class is required", ErrInvalidRequest)
	case r.Reason == "":
		return fmt.Errorf("%w: reason is required", ErrInvalidRequest)
	case len(r.Reason) > 200:
		return fmt.Errorf("%w: reason is longer than 200 characters", ErrInvalidRequest)
	case len(r.Ref) > MaxKeyLength:
		return fmt.Errorf("%w: ref is longer than %d characters", ErrInvalidRequest, MaxKeyLength)
	case (r.Op == OpLoot) != (r.MatchID != uuid.Nil()):
		// A match reward without a match id would be unverifiable, and a plain grant with
		// one would be checked against a match the caller had already claimed.
		return fmt.Errorf("%w: a match reward must carry match_id, and only a match reward may", ErrInvalidRequest)
	}
	return nil
}

// Validate checks the shape of a spend request, including that every cost is positive and
// every currency is one the rules hold. A non-positive cost would be a grant through the
// wrong door.
func (r SpendRequest) Validate(knownCurrency func(string) bool) error {
	switch {
	case r.PlayerID == uuid.Nil():
		return fmt.Errorf("%w: player_id is required", ErrInvalidRequest)
	case !ValidKey(r.Key):
		return fmt.Errorf("%w: key must be 1-%d characters of [A-Za-z0-9._:-]", ErrInvalidRequest, MaxKeyLength)
	case r.Reason == "":
		return fmt.Errorf("%w: reason is required", ErrInvalidRequest)
	case len(r.Costs) == 0:
		return fmt.Errorf("%w: at least one cost is required", ErrInvalidRequest)
	}
	seen := map[string]bool{}
	for _, c := range r.Costs {
		switch {
		case !knownCurrency(c.Currency):
			return fmt.Errorf("%w: %q", ErrUnknownCurrency, c.Currency)
		case c.Amount <= 0:
			return fmt.Errorf("%w: cost of %q must be positive", ErrInvalidRequest, c.Currency)
		case seen[c.Currency]:
			return fmt.Errorf("%w: %q is charged twice", ErrInvalidRequest, c.Currency)
		}
		seen[c.Currency] = true
	}
	return nil
}

// ValidKey reports whether k is an acceptable idempotency key. The character set is the
// same one the request-id check uses, for the same reason: a key reaches log lines and the
// `ref` column, so it may not carry a newline or a control character.
func ValidKey(k string) bool {
	if k == "" || len(k) > MaxKeyLength {
		return false
	}
	for _, c := range k {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("._:-", c):
		default:
			return false
		}
	}
	return true
}
