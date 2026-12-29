// Package rules holds the rules Session enforces: party and friend limits,
// display-name rules, the lobby settings a leader may choose (design/13-player-plane-plan.md
// §2) and the display slots a player may point at an item.
//
// The types mirror the `session.rules` Config namespace field for field, JSON tags
// included (services/config/internal/seed/seed/session.rules/schema.json), so the
// document published in a release decodes straight into Rules. Until the loader (LB-1)
// fetches that document, the service runs on Defaults, which are the seeded values.
//
// Handlers never hold a Rules value across requests. They ask a Source for the current
// one on each call, so a loader that swaps in a newer document changes behaviour on the
// next request without any handler knowing where the rules came from.
package rules

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Rules is one complete, usable set of rules. Build one with Defaults; a value built by
// hand must go through Compile before its name rules can check anything.
type Rules struct {
	Party   Party   `json:"party"`
	Friends Friends `json:"friends"`
	Names   Names   `json:"names"`
	Lobby   Lobby   `json:"lobby"`
	Display Display `json:"display"`
	Invites Invites `json:"invites"`
}

// Party is the `party` section.
type Party struct {
	MaxSize int `json:"max_size"`
}

// Friends is the `friends` section.
type Friends struct {
	MaxFriends int `json:"max_friends"`
}

// Invites is the `invites` section: the limits on friend invitations, a code a player shares
// that makes the redeemer and the sharer friends. TTLSeconds and MaxRedemptions are pointers
// because absent is a value: no expiry, no cap. A document that leaves either out keeps the
// default, which is absent.
type Invites struct {
	Enabled        bool       `json:"enabled"`
	TTLSeconds     *int       `json:"ttl_seconds,omitempty"`
	MaxRedemptions *int       `json:"max_redemptions,omitempty"`
	RedeemRate     RedeemRate `json:"redeem_rate"`
}

// RedeemRate is how many invite codes one player may try in a window. Every attempt counts,
// a wrong code as much as a right one, which is what makes guessing codes impractical.
type RedeemRate struct {
	Count         int `json:"count"`
	WindowSeconds int `json:"window_seconds"`
}

// TTL is how long a code lives, 0 for no expiry.
func (i Invites) TTL() time.Duration {
	if i.TTLSeconds == nil {
		return 0
	}
	return time.Duration(*i.TTLSeconds) * time.Second
}

// MaxRedeems is the most times one code may be redeemed, 0 for no cap.
func (i Invites) MaxRedeems() int {
	if i.MaxRedemptions == nil {
		return 0
	}
	return *i.MaxRedemptions
}

// Window is the redeem rate's window as a duration.
func (r RedeemRate) Window() time.Duration { return time.Duration(r.WindowSeconds) * time.Second }

// Names is the `names` section: the display-name rules, applied after trimming.
type Names struct {
	MinLength           int      `json:"min_length"`
	MaxLength           int      `json:"max_length"`
	AllowedPattern      string   `json:"allowed_pattern"`
	RenameCooldownHours int      `json:"rename_cooldown_hours"`
	Reserved            []string `json:"reserved"`

	// Unique makes a bare display_name belong to one player at a time. Absent or false, two
	// players may share a name and the discriminator tells them apart ("Name#1234"). True,
	// a rename to a name another player holds is refused; see store.RenameProfileUnique for how
	// names are compared. It never renames anyone: duplicates that exist when it is turned on
	// stay, and only later renames are checked.
	Unique bool `json:"unique"`

	// pattern is AllowedPattern compiled. It is set by Compile and never decoded, so a
	// Rules value cannot carry a pattern that disagrees with its own string.
	pattern *regexp.Regexp
}

// Display is the `display` section: the slots a player may point at an item — a title beside
// their name, a frame around it, an avatar.
//
// The list is closed and it is data. Session does not know what a slot *means*; it knows only that
// a path may name one of these and that a stored row may hold only one of these, so a typo is a
// refusal rather than a row nothing ever reads. An undeclared slot cannot be written at all, which
// is what makes the column safe to index and to read without a second validation pass.
//
// The compiled-in default is the empty list: the platform names no slot. An instance publishes its
// own set, and publishing an empty list is how it says "this instance has no display slots": the
// list is closed either way, and a name that is not in it is refused.
type Display struct {
	Slots []string `json:"slots"`
}

// Allows reports whether slot is one the rules declare. The comparison is exact: slot names are
// lower-case by their schema, so there is nothing to normalise and nothing a case difference could
// mean.
func (d Display) Allows(slot string) bool { return slices.Contains(d.Slots, slot) }

// Lobby is the `lobby` section (design/14-launch-handoff.md §2).
type Lobby struct {
	Settings map[string]Setting `json:"settings"`
}

// Setting is one lobby setting: the values a leader may pick and the one a new party
// starts with.
type Setting struct {
	Description string   `json:"description,omitempty"`
	Allowed     []string `json:"allowed"`
	Default     string   `json:"default"`
}

// DefaultPartyMaxSize is the party size the compiled-in fallback allows. It is a platform-neutral
// middle of the schema's range (1 to 16), not a recommendation: an instance sets party.max_size to
// whatever its match format needs.
const DefaultPartyMaxSize = 8

// Defaults returns the compiled-in fallback rules, used until a document is loaded and whenever
// a document is missing or invalid. They are deliberately minimal: generic limits for parties,
// friends, names and invitations, and nothing an instance would have to know to override, so no
// lobby settings and no display slots. A fresh stack therefore refuses every lobby setting and
// every display slot until an instance publishes session.rules. The seeded document is example
// data and is not required to equal this.
func Defaults() *Rules {
	r := &Rules{
		Party:   Party{MaxSize: DefaultPartyMaxSize},
		Friends: Friends{MaxFriends: 200},
		Names: Names{
			MinLength:           3,
			MaxLength:           16,
			AllowedPattern:      `^[A-Za-z0-9_]+$`,
			RenameCooldownHours: 24,
			Reserved:            []string{"admin", "moderator", "otomo", "staff", "system"},
		},
		// No slots: the platform names none, and an instance publishes its own list.
		Display: Display{Slots: []string{}},
		// Invitations are on, never expire and have no cap; only guessing is limited.
		Invites: Invites{Enabled: true, RedeemRate: RedeemRate{Count: 20, WindowSeconds: 3600}},
		// No settings: a party's settings object may only use keys the published rules declare.
		Lobby: Lobby{Settings: map[string]Setting{}},
	}
	if err := r.Compile(); err != nil {
		// The defaults are constants in this file. A failure here is a bug caught by the
		// package's own tests, never something a deployment can cause.
		panic(fmt.Sprintf("rules: compiled-in defaults do not compile: %v", err))
	}
	return r
}

// Compile prepares r for use: it compiles the name pattern. It is the one step between
// decoding a document and handing it to handlers.
func (r *Rules) Compile() error {
	re, err := regexp.Compile(r.Names.AllowedPattern)
	if err != nil {
		return fmt.Errorf("names.allowed_pattern: %w", err)
	}
	r.Names.pattern = re
	return nil
}

// RenameCooldown returns the wait between renames as a duration. Zero means a player may
// rename at any time.
func (n Names) RenameCooldown() time.Duration {
	return time.Duration(n.RenameCooldownHours) * time.Hour
}

// The rules a display name can break, as NameError.Rule names them. PATCH /me puts the rule
// in its 400 (details.rule), so a game can say which rule failed without reading the message.
// They are part of the wire contract and never change meaning.
const (
	RuleRequired   = "required"   // no display_name in the request
	RuleEncoding   = "encoding"   // not valid UTF-8
	RuleLength     = "length"     // shorter than names.min_length or longer than names.max_length
	RuleCharacters = "characters" // a character names.allowed_pattern does not allow
	RuleReserved   = "reserved"   // on the names.reserved list
)

// NameError is a display name that breaks a rule. Its message is written for the player,
// because it is what the 400 carries.
type NameError struct {
	Reason string
	// Rule is the rule that failed: one of the Rule constants above.
	Rule string
	// Reserved is true when the name is refused only because it is on the reserved list, so a
	// caller can tell that apart from a name that breaks the length or character rules.
	Reserved bool
}

func (e *NameError) Error() string { return e.Reason }

// Check applies the name rules to raw and returns the name to store: raw with surrounding
// whitespace removed. Length is counted in Unicode code points, as the schema says, so a
// name is never judged by how many bytes its characters take.
func (n Names) Check(raw string) (string, error) {
	name := strings.TrimSpace(raw)

	if !utf8.ValidString(name) {
		return "", &NameError{Reason: "display_name is not valid UTF-8", Rule: RuleEncoding}
	}
	if count := utf8.RuneCountInString(name); count < n.MinLength || count > n.MaxLength {
		return "", &NameError{Reason: fmt.Sprintf(
			"display_name must be %d to %d characters long", n.MinLength, n.MaxLength), Rule: RuleLength}
	}
	if n.pattern == nil || !n.pattern.MatchString(name) {
		return "", &NameError{Reason: "display_name contains characters that are not allowed", Rule: RuleCharacters}
	}
	for _, reserved := range n.Reserved {
		if strings.EqualFold(name, reserved) {
			return "", &NameError{Reason: "that display_name is reserved", Rule: RuleReserved, Reserved: true}
		}
	}
	return name, nil
}

// Source hands out the rules in force right now. Handlers call Current on every request
// and never keep the result, so whatever sits behind a Source can replace the rules at
// any time.
type Source interface {
	Current() *Rules
}

// Static is a Source that always returns the same rules. It is what the service uses
// until the loader (LB-1) exists, and what tests use to pin a rule.
type Static struct {
	R *Rules
}

// Current returns the fixed rules, or Defaults when none were given.
func (s Static) Current() *Rules {
	if s.R == nil {
		return Defaults()
	}
	return s.R
}
