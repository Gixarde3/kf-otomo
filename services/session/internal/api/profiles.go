// Profile routes (SE-2): POST /me/init, GET /me and PATCH /me.
//
// The wire shape is the one design/12-godot-sdk-guide.md §7.1 gives and the SDK parses
// (sdk/csharp/Otomo.Sdk/Session/ISessionClient.cs): player_id, display_name,
// and discriminator as a number.

package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/rules"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// maxProfileBody caps a PATCH /me body. It carries one short name.
const maxProfileBody = 1 << 10

// provisionalPrefix starts every name POST /me/init assigns. Four random digits follow,
// so the provisional names are spread over many (name, discriminator) pairs and a busy
// server does not run one name out of discriminators.
const provisionalPrefix = "Player"

// profileResponse is the profile on the wire.
//
// ext is the player's instance-declared extension fields (design/28-extensions.md), as the
// published ext.session.player schema shaped them. It is always present and `{}` when
// nothing has been written, so a client never has to tell "no extensions" from "not sent";
// no player route writes it, and this is where a player reads what the platform wrote on
// their behalf.
type profileResponse struct {
	PlayerID      string          `json:"player_id"`
	DisplayName   string          `json:"display_name"`
	Discriminator int             `json:"discriminator"`
	Ext           json.RawMessage `json:"ext"`

	// Display is the item the player shows in each slot they have set, as {slot: item_id}
	// (internal/api/display.go). It is here rather than only on GET /display so a client has
	// its card in the one call it already makes: the same map, from the same store, and `{}`
	// when nothing is set so a client never tells "none chosen" from "not sent".
	Display map[string]string `json:"display"`

	// NextRenameAt is when the cooldown lets the player rename again, or null when they may
	// rename now, so a game can disable its rename button with a countdown. It is
	// worked out from the last rename and the cooldown in force for this request, so it is
	// advisory: PATCH /me decides, by the database clock.
	NextRenameAt *time.Time `json:"next_rename_at"`
}

// nextRenameAt is when a player last renamed at changedAt may rename again under cooldown, or
// nil when that time has passed, the player has never renamed, or there is no cooldown.
func nextRenameAt(changedAt *time.Time, cooldown time.Duration, now time.Time) *time.Time {
	if changedAt == nil || cooldown <= 0 {
		return nil
	}
	at := changedAt.Add(cooldown).UTC()
	if !at.After(now) {
		return nil
	}
	return &at
}

func profileFrom(p store.Profile) profileResponse {
	ext := p.Ext
	if len(ext) == 0 {
		// The column is NOT NULL DEFAULT '{}', so this is only ever a profile the store
		// built in memory (a fresh init), never a row. Stated once here rather than at
		// every call site.
		ext = json.RawMessage("{}")
	}
	return profileResponse{
		PlayerID:      p.PlayerID.String(),
		DisplayName:   p.DisplayName,
		Discriminator: p.Discriminator,
		Ext:           json.RawMessage(ext),
	}
}

// renameRequest is the PATCH /me body.
type renameRequest struct {
	DisplayName *string `json:"display_name"`
}

// provisionalName returns a name such as "Player4417". It is assigned by the server,
// so it is not checked against the name rules; the player replaces it with PATCH /me,
// and that first rename does not wait for the cooldown.
func provisionalName() string {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		// crypto/rand does not fail on supported platforms. A fixed suffix still works:
		// the discriminator is random and collisions are retried.
		return provisionalPrefix
	}
	return fmt.Sprintf("%s%04d", provisionalPrefix, n.Int64())
}

// initProfile serves POST /me/init: the player's profile, created on the first call.
// It answers 200 either way, so a client can call it after every login.
func (h *Handlers) initProfile(w http.ResponseWriter, r *http.Request) {
	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id := auth.IdentityFrom(r.Context()).PlayerUUID()

	p, _, err := h.Profiles.InitProfile(r.Context(), id, provisionalName)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.writeProfile(w, r, p)
}

// getProfile serves GET /me.
func (h *Handlers) getProfile(w http.ResponseWriter, r *http.Request) {
	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id := auth.IdentityFrom(r.Context()).PlayerUUID()

	p, err := h.Profiles.GetProfile(r.Context(), id)
	if errors.Is(err, store.ErrProfileNotFound) {
		writeProfileNotFound(w, r)
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.writeProfile(w, r, p)
}

// writeProfile renders one profile, with the player's display map.
//
// The map is read here rather than inside profileFrom because it is a second store read and a
// function that cannot fail must not look like it might. A nil display store writes `{}`: the
// service is not wired for display slots, and a profile that answered with no member at all would
// make an old client and a new one disagree about the shape.
func (h *Handlers) writeProfile(w http.ResponseWriter, r *http.Request, p store.Profile) {
	out := profileFrom(p)
	out.NextRenameAt = nextRenameAt(p.NameChangedAt, h.rules().Names.RenameCooldown(), time.Now())
	out.Display = map[string]string{}
	if h.Display != nil {
		m, err := h.Display.DisplayMap(r.Context(), p.PlayerID)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if m != nil {
			out.Display = m
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// renameProfile serves PATCH /me {"display_name"}. The name rules and the cooldown come
// from the rules in force for this request.
func (h *Handlers) renameProfile(w http.ResponseWriter, r *http.Request) {
	var req renameRequest
	if !decodeBody(w, r, maxProfileBody, &req) {
		return
	}
	names := h.rules().Names
	if req.DisplayName == nil {
		WriteErrorDetails(w, r, http.StatusBadRequest, "invalid_display_name", "display_name is required",
			nameRuleDetails(names, rules.RuleRequired))
		return
	}

	name, err := names.Check(*req.DisplayName)
	if err != nil {
		var nameErr *rules.NameError
		if errors.As(err, &nameErr) {
			WriteErrorDetails(w, r, http.StatusBadRequest, "invalid_display_name", nameErr.Reason,
				nameRuleDetails(names, nameErr.Rule))
			return
		}
		h.internalError(w, r, err)
		return
	}

	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id := auth.IdentityFrom(r.Context()).PlayerUUID()

	rename := h.Profiles.RenameProfile
	if names.Unique {
		rename = h.Profiles.RenameProfileUnique
	}
	p, err := rename(r.Context(), id, name, names.RenameCooldown())
	var tooSoon *store.RenameTooSoonError
	switch {
	case err == nil:
		// The same answer as GET /me, display map and next_rename_at included. A display read
		// that fails here answers 500 although the rename is saved; repeating the same rename
		// is then free (it changes nothing and starts no cooldown) and answers the profile.
		h.writeProfile(w, r, p)
		if p.Renamed {
			h.announceRename(r, p)
		}
	case errors.As(err, &tooSoon):
		// Retry-After in whole seconds, rounded up so a client that waits exactly that
		// long is not refused again. The body carries the same number and the time, so a
		// client that cannot read headers still has them.
		wait := time.Until(tooSoon.RetryAt)
		secs := int64((wait + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
		WriteErrorDetails(w, r, http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("display name may change once every %d hours", names.RenameCooldownHours),
			renameCooldownDetails{
				RetryAfterSeconds: secs,
				RetryAt:           tooSoon.RetryAt.UTC(),
				CooldownHours:     names.RenameCooldownHours,
			})
	case errors.Is(err, store.ErrProfileNotFound):
		writeProfileNotFound(w, r)
	case errors.Is(err, store.ErrNameTaken):
		WriteError(w, r, http.StatusConflict, "name_taken", "another player already has that display name; choose another")
	case errors.Is(err, store.ErrNameUnavailable):
		WriteError(w, r, http.StatusConflict, "name_unavailable", "too many players have that display name; choose another")
	default:
		h.internalError(w, r, err)
	}
}

// nameRuleDetailsBody is the details object of a PATCH /me 400 invalid_display_name: the rule
// that failed (rules.Rule*) and the length limits in force, so a game can explain the refusal
// in its own words.
type nameRuleDetailsBody struct {
	Rule      string `json:"rule"`
	MinLength int    `json:"min_length"`
	MaxLength int    `json:"max_length"`
}

func nameRuleDetails(n rules.Names, rule string) nameRuleDetailsBody {
	return nameRuleDetailsBody{Rule: rule, MinLength: n.MinLength, MaxLength: n.MaxLength}
}

// renameCooldownDetails is the details object of a PATCH /me 429 inside the rename cooldown.
type renameCooldownDetails struct {
	RetryAfterSeconds int64     `json:"retry_after_seconds"`
	RetryAt           time.Time `json:"retry_at"`
	CooldownHours     int       `json:"cooldown_hours"`
}

// FriendIDs lists a player's accepted friends. *store.DB implements it.
type FriendIDs interface {
	AcceptedFriends(ctx context.Context, player string) ([]string, error)
}

// announceRename sends profile.renamed{player_id, display_name, discriminator} to each of the
// player's accepted friends and to the other members of their current party, once each, so a
// friends list and a lobby show the new name without reading anything. Friends get it whether
// or not they are online: the stream keeps it for its TTL, and a friend who signs in later
// reads the list fresh anyway. Like every event it is a hint. The rename is committed, so a
// friend list or party that cannot be read is logged and sends what it can.
func (h *Handlers) announceRename(r *http.Request, p store.Profile) {
	if h.Publisher == nil {
		return
	}
	player := p.PlayerID.String()
	warn := func(what string, err error) {
		if h.Log != nil {
			h.Log.LogAttrs(r.Context(), slog.LevelWarn, "rename not announced to "+what,
				slog.String("error", err.Error()),
				slog.String("request_id", RequestID(r.Context())),
			)
		}
	}

	seen := map[string]bool{player: true}
	var to []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			to = append(to, id)
		}
	}
	if h.FriendIDs != nil {
		friends, err := h.FriendIDs.AcceptedFriends(r.Context(), player)
		if err != nil {
			warn("friends", err)
		}
		for _, f := range friends {
			add(f)
		}
	}
	if h.Parties != nil {
		party, err := h.Parties.GetParty(r.Context(), player)
		switch {
		case errors.Is(err, store.ErrNotInParty):
		case err != nil:
			warn("party", err)
		default:
			for _, m := range party.Members {
				add(m.PlayerID)
			}
		}
	}

	payload := map[string]any{
		"player_id":     player,
		"display_name":  p.DisplayName,
		"discriminator": p.Discriminator,
	}
	notices := make([]store.Notice, 0, len(to))
	for _, id := range to {
		notices = append(notices, store.Notice{PlayerID: id, Type: events.TypeProfileRenamed, Payload: payload})
	}
	h.publish(r, notices)
}

// writeProfileNotFound is the answer for a player who has not called POST /me/init yet.
func writeProfileNotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "profile_not_found", "no profile yet; call POST /me/init first")
}

// NameCheckLimit and NameCheckWindow cap GET /names/check per player: 30 checks a minute, enough
// to validate as a player types a few candidates and too few to walk a list of names.
const (
	NameCheckLimit  = 30
	NameCheckWindow = time.Minute
)

// Reasons GET /names/check gives for available:false.
const (
	nameTaken    = "taken"
	nameInvalid  = "invalid"
	nameReserved = "reserved"
	nameCooldown = "cooldown"
)

// nameCheckResponse is the GET /names/check body. Reason is absent when available.
type nameCheckResponse struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// checkName serves GET /names/check?name=: whether PATCH /me would accept that name for the
// caller right now, under the rules in force. It answers 200 either way; an unusable name is
// the answer, not an error. The checks run in the order the rename runs them: the name rules
// (invalid, reserved), then the cooldown, then, under names.unique, another holder (taken). The
// caller's current name is available (a rename to it changes nothing). It reads and locks
// nothing, so a name reported available can still be taken before the rename; PATCH decides.
func (h *Handlers) checkName(w http.ResponseWriter, r *http.Request) {
	if h.Profiles == nil {
		h.internalError(w, r, errors.New("no profile store configured"))
		return
	}
	id := auth.IdentityFrom(r.Context()).PlayerUUID()
	if h.Limits != nil {
		wait, err := h.Limits.Allow(r.Context(), "name_check", id.String(), NameCheckLimit, NameCheckWindow)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if wait > 0 {
			secs := int64((wait + time.Second - 1) / time.Second)
			w.Header().Set("Retry-After", strconv.FormatInt(max(secs, 1), 10))
			WriteError(w, r, http.StatusTooManyRequests, "rate_limit_exceeded",
				fmt.Sprintf("at most %d name checks a minute", NameCheckLimit))
			return
		}
	}

	names := h.rules().Names
	name, err := names.Check(r.URL.Query().Get("name"))
	if err != nil {
		var nameErr *rules.NameError
		if !errors.As(err, &nameErr) {
			h.internalError(w, r, err)
			return
		}
		reason := nameInvalid
		if nameErr.Reserved {
			reason = nameReserved
		}
		writeJSON(w, http.StatusOK, nameCheckResponse{Reason: reason})
		return
	}

	res, err := h.Profiles.CheckName(r.Context(), id, name, names.RenameCooldown(), names.Unique)
	switch {
	case errors.Is(err, store.ErrProfileNotFound):
		writeProfileNotFound(w, r)
	case err != nil:
		h.internalError(w, r, err)
	case res.Same:
		writeJSON(w, http.StatusOK, nameCheckResponse{Available: true})
	case res.RetryAt != nil:
		writeJSON(w, http.StatusOK, nameCheckResponse{Reason: nameCooldown})
	case res.Taken:
		writeJSON(w, http.StatusOK, nameCheckResponse{Reason: nameTaken})
	default:
		writeJSON(w, http.StatusOK, nameCheckResponse{Available: true})
	}
}
