// Package gift holds the value types and the errors of the gift box and of gift campaigns.
//
// A gift is an entitlement whose kind declares `player_claim`: the player opens it themselves, from
// the game's gift box, rather than a game server claiming it for them. Nothing about a gift is new
// value machinery. It pays through its reward class and the ledger, exactly as every entitlement
// claim does, so a gift is bounded by the same faucet ceilings and lands in the same journal.
//
// A campaign is how staff send gifts: "give these players this reward class, with this note,
// between these times". It is one row whatever the audience. A player's gift is minted the first
// time that player reads their gift box while the campaign is open, keyed by the campaign, so a
// campaign to every player costs nothing up front and mints exactly once per player who comes back.
//
// Like packages ledger and entitlement, nothing here touches Postgres or HTTP.
package gift

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Bounds a campaign is held to. They are product limits rather than storage ones (the table's
// CHECKs repeat the text ones): a title is a line on a gift card, a message a few sentences, and a
// named audience a support list, not the player base. A campaign for everyone is audience "all".
const (
	MaxTitleRunes   = 80
	MaxMessageRunes = 1000
	MaxReasonRunes  = 280
	MaxRecipients   = 5000
	// MaxWindow is the longest a campaign may stay open. A gift box that keeps a campaign open
	// for a year is a standing faucet nobody remembers turning on.
	MaxWindow = 90 * 24 * time.Hour
	// MaxBoxRows is the most gifts one read of the gift box answers. A player who has more is
	// shown the newest, and the rest appear as these are opened.
	MaxBoxRows = 100
)

// Audience names who a campaign is for.
type Audience string

const (
	// AudienceAll is every player who reads their gift box while the campaign is open, including
	// players whose account is newer than the campaign.
	AudienceAll Audience = "all"
	// AudiencePlayers is the players the campaign names, and no one else.
	AudiencePlayers Audience = "players"
)

// Status is where a campaign is in its life, derived from its times and its cancellation.
type Status string

const (
	StatusScheduled Status = "scheduled"
	StatusOpen      Status = "open"
	StatusEnded     Status = "ended"
	StatusCancelled Status = "cancelled"
)

var (
	// ErrInvalidRequest: the request is malformed in a way the store will not guess at.
	ErrInvalidRequest = errors.New("invalid gift campaign request")
	// ErrKindNotGift: the kind is declared but does not declare player_claim, so players could
	// not open what the campaign sends.
	ErrKindNotGift = errors.New("entitlement kind is not a gift kind")
	// ErrUnknownPlayers: an audience named players identity has no record of. Nothing is stored.
	ErrUnknownPlayers = errors.New("unknown players in the audience")
	// ErrKeyReused: the idempotency key already made a different campaign.
	ErrKeyReused = errors.New("gift campaign idempotency key reused")
	// ErrNotFound: no campaign with that id.
	ErrNotFound = errors.New("gift campaign not found")
	// ErrAlreadyCancelled: the campaign was cancelled before.
	ErrAlreadyCancelled = errors.New("gift campaign already cancelled")
	// ErrEnded: the campaign's window has passed; there is nothing left to cancel.
	ErrEnded = errors.New("gift campaign already ended")
)

// UnknownPlayersError lists the ids identity did not know, so staff can fix the list.
type UnknownPlayersError struct {
	IDs []uuid.UUID
}

func (e *UnknownPlayersError) Error() string {
	shown := e.IDs
	if len(shown) > 10 {
		shown = shown[:10]
	}
	parts := make([]string, 0, len(shown))
	for _, id := range shown {
		parts = append(parts, id.String())
	}
	more := ""
	if len(e.IDs) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(e.IDs)-len(shown))
	}
	return fmt.Sprintf("%d players are unknown: %s%s", len(e.IDs), strings.Join(parts, ", "), more)
}

func (e *UnknownPlayersError) Unwrap() error { return ErrUnknownPlayers }

// Gift is one gift as the player's gift box shows it: what it is called, what it says, what it
// pays (from the reward class as configured now) and until when it can be opened.
type Gift struct {
	ID          uuid.UUID       `json:"id"`
	Title       string          `json:"title"`
	Message     string          `json:"message"`
	Kind        string          `json:"kind"`
	Class       string          `json:"class"`
	Contents    []rules.Granted `json:"contents"`
	AvailableAt time.Time       `json:"available_at"`
	ExpiresAt   *time.Time      `json:"expires_at"`
	CreatedAt   time.Time       `json:"created_at"`
	OpenedAt    *time.Time      `json:"opened_at"`
	CampaignID  *uuid.UUID      `json:"campaign_id,omitempty"`
}

// OpenResult is what opening a gift answers: the gift, now opened, and what the claim paid.
// Applied is false when the gift had already been opened (a retry, a second device): the answer
// is then the payment the first open made, replayed by the ledger, and nothing moved.
type OpenResult struct {
	Gift       Gift              `json:"gift"`
	Applied    bool              `json:"applied"`
	Balances   []ledger.Balance  `json:"balances"`
	Items      []ledger.ItemMove `json:"items"`
	Duplicates []ledger.ItemMove `json:"duplicates,omitempty"`
	Instances  []ledger.Instance `json:"instances,omitempty"`
}

// CampaignRequest is one campaign as staff ask for it. The actor is the verified token's, never
// the body's.
type CampaignRequest struct {
	Title     string
	Message   string
	Kind      string
	Class     string
	Audience  Audience
	PlayerIDs []uuid.UUID
	StartsAt  time.Time // zero means now
	EndsAt    time.Time
	// ExistingOnly keeps an "all" campaign to players whose account was made before StartsAt: a
	// compensation for players who were there, which a new account cannot collect.
	ExistingOnly bool
	Reason       string
	Key          string
	Actor        string
}

// Normalise trims the free text and fills the default start. It does not validate.
func (r *CampaignRequest) Normalise(now time.Time) {
	r.Title = strings.TrimSpace(r.Title)
	r.Message = strings.TrimSpace(strings.ReplaceAll(r.Message, "\r\n", "\n"))
	r.Reason = strings.TrimSpace(r.Reason)
	r.Kind = strings.TrimSpace(r.Kind)
	r.Class = strings.TrimSpace(r.Class)
	if r.StartsAt.IsZero() {
		r.StartsAt = now
	}
	r.StartsAt = r.StartsAt.UTC().Truncate(time.Second)
	r.EndsAt = r.EndsAt.UTC().Truncate(time.Second)
}

// Validate checks everything about a request that needs neither the rules nor the database.
func (r CampaignRequest) Validate(now time.Time) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidRequest}, args...)...)
	}
	switch {
	case r.Title == "":
		return bad("title is required")
	case utf8.RuneCountInString(r.Title) > MaxTitleRunes:
		return bad("title is longer than %d characters", MaxTitleRunes)
	case strings.ContainsAny(r.Title, "\n\r\t"):
		return bad("title is one line")
	case utf8.RuneCountInString(r.Message) > MaxMessageRunes:
		return bad("message is longer than %d characters", MaxMessageRunes)
	case hasControl(r.Title) || hasControl(strings.ReplaceAll(r.Message, "\n", "")):
		return bad("title and message cannot carry control characters")
	case r.Kind == "":
		return bad("kind is required")
	case r.Class == "":
		return bad("class is required")
	case r.Reason == "":
		return bad("a reason is required: it is the record of why the value exists")
	case utf8.RuneCountInString(r.Reason) > MaxReasonRunes:
		return bad("reason is longer than %d characters", MaxReasonRunes)
	case !ledger.ValidKey(r.Key):
		return bad("idempotency_key must be 1-%d characters of [A-Za-z0-9._:-]", ledger.MaxKeyLength)
	case r.Actor == "":
		return bad("the actor is required")
	case r.EndsAt.IsZero():
		return bad("ends_at is required")
	case !r.EndsAt.After(r.StartsAt):
		return bad("ends_at must be after starts_at")
	case !r.EndsAt.After(now):
		return bad("ends_at is in the past")
	case r.EndsAt.Sub(r.StartsAt) > MaxWindow:
		return bad("a campaign stays open at most %d days", int(MaxWindow.Hours()/24))
	case r.StartsAt.After(now.Add(MaxWindow)):
		return bad("starts_at is more than %d days away", int(MaxWindow.Hours()/24))
	}
	switch r.Audience {
	case AudienceAll:
		if len(r.PlayerIDs) > 0 {
			return bad("audience \"all\" takes no player_ids")
		}
	case AudiencePlayers:
		if r.ExistingOnly {
			return bad("existing_players_only is for audience \"all\"; a named list is already exact")
		}
		if len(r.PlayerIDs) == 0 {
			return bad("audience \"players\" needs at least one player id")
		}
		if len(r.PlayerIDs) > MaxRecipients {
			return bad("audience \"players\" names at most %d players; send everyone a campaign with audience \"all\"", MaxRecipients)
		}
		seen := make(map[uuid.UUID]struct{}, len(r.PlayerIDs))
		for _, id := range r.PlayerIDs {
			if id == uuid.Nil() {
				return bad("player_ids cannot contain the nil id")
			}
			if _, dup := seen[id]; dup {
				return bad("player %s is listed twice", id)
			}
			seen[id] = struct{}{}
		}
	default:
		return bad("audience must be \"all\" or \"players\"")
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// Campaign is one campaign as staff read it, with what it has done so far.
type Campaign struct {
	ID         uuid.UUID       `json:"id"`
	Title      string          `json:"title"`
	Message    string          `json:"message"`
	Kind       string          `json:"kind"`
	Class      string          `json:"class"`
	Contents   []rules.Granted `json:"contents"`
	Audience   Audience        `json:"audience"`
	Recipients int             `json:"recipients"`
	// EligibleBefore, for audience "all", is the account age limit: only players made before it
	// receive the gift. Nil is every player.
	EligibleBefore *time.Time `json:"eligible_before"`
	StartsAt       time.Time  `json:"starts_at"`
	EndsAt         time.Time  `json:"ends_at"`
	Reason         string     `json:"reason"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	CancelledAt    *time.Time `json:"cancelled_at"`
	CancelledBy    string     `json:"cancelled_by,omitempty"`
	CancelReason   string     `json:"cancel_reason,omitempty"`
	Status         Status     `json:"status"`
	// Delivered is how many players' gift boxes hold this campaign's gift, and Opened how many of
	// them opened it. Withdrawn is how many unopened gifts a cancellation took back.
	Delivered int `json:"delivered"`
	Opened    int `json:"opened"`
	Withdrawn int `json:"withdrawn"`
}

// StatusAt derives the campaign's status at now.
func (c Campaign) StatusAt(now time.Time) Status {
	switch {
	case c.CancelledAt != nil:
		return StatusCancelled
	case now.Before(c.StartsAt):
		return StatusScheduled
	case now.Before(c.EndsAt):
		return StatusOpen
	default:
		return StatusEnded
	}
}

// DeliveryProblem is a campaign a gift box read could not deliver to a player, and why: the kind
// or class left the rules since the campaign was made, or the kind's own cap is full. The read
// still answers; the campaign is tried again on the next read.
type DeliveryProblem struct {
	CampaignID uuid.UUID
	Err        error
}

// ErrPlayerAgeUnknown is a delivery problem: identity could not say when the player's account was
// made, so an existing-players-only campaign waits rather than guessing.
var ErrPlayerAgeUnknown = errors.New("player account age unknown")

// PlayerCreation answers when a player's account was made. players.Client implements it.
type PlayerCreation interface {
	CreatedAt(ctx context.Context, id uuid.UUID) (time.Time, error)
}

// Key is the entitlement key a campaign's gift is minted under for every player.
func Key(campaignID uuid.UUID) string { return "gift:" + campaignID.String() }
