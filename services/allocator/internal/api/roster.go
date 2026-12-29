// The signed roster of a peer-hosted match (docs/p2p-wire-contract.md §3.4, design 31 §5).
//
// A p2p_host host simulates the match but holds no Economy or Session key, so it cannot ask who
// may play or which items a player owns. The Matchmaker, which owns the match's roster, gathers
// that once and asks this service to sign it: the Allocator holds the placement-claim key every
// client already trusts for tickets, so the host and the peers verify the roster with the JWKS
// they already fetch. The Allocator adds what only it knows (the room, the host) and refuses a
// roster that does not include the host, or a match that is not a live p2p_host room.
//
// The signature covers the exact payload bytes, which travel with it base64url-encoded; the
// verifier parses the roster from those bytes. No canonical JSON has to agree between Go and C#.
package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
	"github.com/otomo-live/otomo/services/allocator/internal/token"
)

// RosterSigner signs a roster's payload with the placement-claim key. token.Issuer implements it.
type RosterSigner interface {
	SignDetached(payload []byte) (kid string, signature []byte)
}

var _ RosterSigner = (*token.Issuer)(nil)

// RosterTTL is how long a signed roster stays valid. The host verifies it once at start; a peer
// verifies it when it joins or rejoins, which can be late in a long match, so it outlives one.
const RosterTTL = 2 * time.Hour

// Roster limits: a match is at most 64 players; a name is what Session lets a player choose; item
// ids are catalogue ids (letters, digits, '.', '_', ':', '-').
const (
	maxRosterMembers    = 64
	maxRosterNameRunes  = 64
	maxRosterItems      = 128
	maxRosterItemLength = 128
	maxRosterBodyBytes  = 256 << 10
)

var rosterItemPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

// RosterMember is one player as the roster carries them. Field order is alphabetical so the
// payload is also canonical JSON for a verifier that still re-canonicalises.
//
// OwnedItems is the held items the roster lists for the player. OwnedSpells is its deprecated
// old name (docs/reference/compatibility.md): a request may still send it, and the signed roster
// carries the same list under both names for the deprecation window, so an SDK that reads only
// owned_spells keeps working. Remove it in the next major release.
type RosterMember struct {
	DisplayName string   `json:"display_name"`
	Loadout     []string `json:"loadout"`
	OwnedItems  []string `json:"owned_items"`
	OwnedSpells []string `json:"owned_spells"`
	PlayerID    string   `json:"player_id"`
}

// Roster is the signed document (alphabetical fields, as above).
type Roster struct {
	ExpiresAt    int64          `json:"expires_at"`
	HostPlayerID string         `json:"host_player_id"`
	MatchID      string         `json:"match_id"`
	Members      []RosterMember `json:"members"`
	Room         string         `json:"room"`
}

// RosterEnvelope is the answer: the roster for reading, and the signed bytes with their signature.
type RosterEnvelope struct {
	Roster    json.RawMessage `json:"roster"`
	Payload   string          `json:"payload"`
	Kid       string          `json:"kid"`
	Signature string          `json:"signature"`
}

type rosterRequest struct {
	Members []RosterMember `json:"members"`
}

// rosterRoute is mounted with the room routes: without ALLOCATOR_P2P_ENABLED there are no rooms
// and nothing to sign.
func rosterRoute(store MatchStore, rooms RoomStore, signer RosterSigner, now func() time.Time, log *slog.Logger) []Route {
	if rooms == nil || store == nil {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return []Route{{
		Pattern: "POST /internal/matches/{match_id}/roster",
		Role:    servicekey.RoleMatchmaker,
		Handler: handleSignRoster(store, rooms, signer, now, log),
	}}
}

// handleSignRoster serves POST /internal/matches/{match_id}/roster: {members:[...]} in, the
// signed envelope out. 400 invalid_request for a bad body; 404 not_found for a match the
// Allocator never held; 409 allocation_ended for one that is over, not_p2p for a match not on a
// room, no_host for a room with no host yet, host_not_in_roster when the members omit the host;
// 500 when no signer is wired.
func handleSignRoster(store MatchStore, rooms RoomStore, signer RosterSigner, now func() time.Time, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req rosterRequest
		if !decodeBodyLimit(w, r, &req, maxRosterBodyBytes) {
			return
		}
		matchID := r.PathValue("match_id")
		if err := pool.ValidateMatchID(matchID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		members, legacy, problem := cleanRosterMembers(req.Members)
		if problem != "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", problem)
			return
		}
		if legacy {
			log.WarnContext(r.Context(), "a roster request lists members' items as owned_spells, which is deprecated; send owned_items",
				slog.String("match_id", r.PathValue("match_id")))
		}
		if signer == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "no roster signer is configured")
			return
		}

		info, err := store.MatchAllocation(r.Context(), matchID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		if info.Status != "reserved" && info.Status != "active" {
			WriteError(w, r, http.StatusConflict, "allocation_ended", "the match's allocation is not live")
			return
		}
		transportName, host, err := rooms.HostOf(r.Context(), info.AllocationID)
		if err != nil {
			writeAllocationError(w, r, err, log)
			return
		}
		if transportName != "p2p_host" {
			WriteError(w, r, http.StatusConflict, "not_p2p", "a roster is signed for a p2p_host match only")
			return
		}
		host = strings.ToLower(host)
		if host == "" {
			WriteError(w, r, http.StatusConflict, "no_host", "the room has no host")
			return
		}
		hostListed := false
		for _, m := range members {
			if m.PlayerID == host {
				hostListed = true
				break
			}
		}
		if !hostListed {
			WriteError(w, r, http.StatusConflict, "host_not_in_roster", "the roster does not include the room's host")
			return
		}

		roster := Roster{
			ExpiresAt:    now().Add(RosterTTL).Unix(),
			HostPlayerID: host,
			MatchID:      strings.ToLower(matchID),
			Members:      members,
			Room:         info.ServerID,
		}
		payload, err := encodeRoster(roster)
		if err != nil {
			log.ErrorContext(r.Context(), "encode roster", slog.Any("error", err))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		kid, sig := signer.SignDetached(payload)
		WriteJSON(w, http.StatusOK, RosterEnvelope{
			Roster:    payload,
			Payload:   base64.RawURLEncoding.EncodeToString(payload),
			Kid:       kid,
			Signature: base64.RawURLEncoding.EncodeToString(sig),
		})
	}
}

// encodeRoster is compact JSON with no HTML escaping and no trailing newline.
func encodeRoster(r Roster) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// cleanRosterMembers validates and normalises the members: ids lowercase and distinct, names
// stripped of control and format characters and cut to maxRosterNameRunes, item lists checked
// and never null. A member's items are read from owned_items, or from the deprecated
// owned_spells when owned_items is absent (legacy reports that); the cleaned member carries the
// list under both names. It returns a message for the first problem.
func cleanRosterMembers(in []RosterMember) (out []RosterMember, legacy bool, problem string) {
	if len(in) == 0 || len(in) > maxRosterMembers {
		return nil, false, "members must list 1 to 64 players"
	}
	out = make([]RosterMember, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, m := range in {
		if err := pool.ValidatePlayerID(m.PlayerID); err != nil {
			return nil, false, err.Error()
		}
		id := strings.ToLower(m.PlayerID)
		if seen[id] {
			return nil, false, "members lists player " + id + " twice"
		}
		seen[id] = true
		loadout, problem := cleanRosterItems(m.Loadout, "loadout")
		if problem != "" {
			return nil, false, problem
		}
		items, field := m.OwnedItems, "owned_items"
		if items == nil && m.OwnedSpells != nil {
			items, field, legacy = m.OwnedSpells, "owned_spells", true
		}
		owned, problem := cleanRosterItems(items, field)
		if problem != "" {
			return nil, false, problem
		}
		out = append(out, RosterMember{PlayerID: id, DisplayName: cleanName(m.DisplayName), Loadout: loadout,
			OwnedItems: owned, OwnedSpells: owned})
	}
	return out, legacy, ""
}

func cleanRosterItems(in []string, field string) ([]string, string) {
	if len(in) > maxRosterItems {
		return nil, field + " has more than 128 entries"
	}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if len(item) == 0 || len(item) > maxRosterItemLength || !rosterItemPattern.MatchString(item) {
			return nil, field + " entry " + strconvQuote(item) + " is not an item id"
		}
		out = append(out, item)
	}
	return out, ""
}

// cleanName keeps what a player can see: no control or format characters (which also covers the
// bidi overrides a name could use to disguise itself), valid UTF-8, at most maxRosterNameRunes.
func cleanName(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' ' {
			continue
		}
		if n == maxRosterNameRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func strconvQuote(s string) string {
	if len(s) > 40 {
		s = s[:40] + "..."
	}
	q, _ := json.Marshal(s)
	return string(q)
}

// rosterSigner is the issuer as a RosterSigner, or nil when it cannot sign (a test's fake).
func rosterSigner(issuer TicketIssuer) RosterSigner {
	if s, ok := issuer.(RosterSigner); ok {
		return s
	}
	return nil
}
