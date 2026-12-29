package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// The Matchmaker's routes on Session's internal listener
// (design/19 MS-1, MS-2, MS-3). Like the Allocator's
// callback they are not in Routes(): no gateway can reach them, and every one needs
// session_matchmaker.key.
const (
	PartyReadPattern   = "GET /internal/session/parties/{party_id}"
	PartyRosterPattern = "GET /internal/session/parties/{party_id}/roster"
	PartyStatePattern  = "POST /internal/session/parties/{party_id}/state"
	MatchEventPattern  = "POST /internal/session/events"
)

// maxMatchBody bounds a state change or an event; a placement and a claim are small.
const maxMatchBody = 16 << 10

// MatchStateStore is what the Matchmaker's routes need from Postgres. *store.DB
// implements it.
type MatchStateStore interface {
	PartyByID(ctx context.Context, partyID string) (*store.Party, error)
	RosterByID(ctx context.Context, partyID string) (*store.Roster, error)
	TransitionParty(ctx context.Context, partyID string, t store.Transition) (*store.Party, []store.Notice, error)
}

type matchmakerMember struct {
	PlayerID string `json:"player_id"`
	Status   string `json:"status"`
}

type matchmakerParty struct {
	PartyID  string             `json:"party_id"`
	LeaderID string             `json:"leader_id"`
	State    string             `json:"state"`
	Revision int                `json:"revision"`
	Settings map[string]string  `json:"settings"`
	Members  []matchmakerMember `json:"members"`
	MatchID  *string            `json:"match_id"`
}

func (h *Handlers) partyID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("party_id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "party_id must be a UUID")
		return "", false
	}
	if h.Match == nil {
		WriteError(w, r, http.StatusNotImplemented, "not_implemented", "matchmaking is not wired")
		return "", false
	}
	return id.String(), true
}

// MatchmakerParty serves GET /internal/session/parties/{party_id} (MS-1): leader,
// members with presence, settings, state, revision and match id; 404 not_found.
func (h *Handlers) MatchmakerParty(w http.ResponseWriter, r *http.Request) {
	id, ok := h.partyID(w, r)
	if !ok {
		return
	}
	p, err := h.Match.PartyByID(r.Context(), id)
	if errors.Is(err, store.ErrPartyNotFound) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such party")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	ids := make([]string, 0, len(p.Members))
	for _, m := range p.Members {
		ids = append(ids, m.PlayerID)
	}
	statuses := map[string]string{}
	if h.Presence != nil {
		if statuses, err = h.Presence.Statuses(r.Context(), ids); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	out := matchmakerParty{PartyID: p.ID, LeaderID: p.LeaderID, State: p.State, Revision: p.Revision,
		Settings: p.Settings, Members: make([]matchmakerMember, 0, len(p.Members))}
	if out.Settings == nil {
		out.Settings = map[string]string{}
	}
	for _, id := range ids {
		status := statuses[id]
		if status == "" {
			status = "offline"
		}
		out.Members = append(out.Members, matchmakerMember{PlayerID: id, Status: status})
	}
	if p.MatchID != "" {
		out.MatchID = &p.MatchID
	}
	writeJSON(w, http.StatusOK, out)
}

// rosterResponse is a roster and nothing else: the party, its leader, the player ids of
// its members, how many there are, and the revision they were read at. It carries no
// state, settings, presence or match id — a matchmaker filling a match's roster needs
// membership, and every extra field would be one this service has to keep true for
// another service's use.
type rosterResponse struct {
	PartyID  string   `json:"party_id"`
	LeaderID string   `json:"leader_id"`
	Players  []string `json:"players"`
	Size     int      `json:"size"`
	Revision int      `json:"revision"`
}

// rosterIsConsistent reports a stored membership that cannot be answered honestly: the
// leader must be one of the members, and no player may be listed twice. Neither can happen
// through a path in this service — party_member's primary key is player_id, and every
// leader change writes party.leader_id from the member list — so a roster that says
// otherwise is a store inconsistency, and answering it would be a guess: adding the leader
// invents a member, dropping them places someone in a match they are not in.
func rosterIsConsistent(r *store.Roster) error {
	if r == nil {
		return errors.New("store returned no roster")
	}
	seen := make(map[string]struct{}, len(r.Players))
	leaderInMembers := false
	for _, player := range r.Players {
		if _, dup := seen[player]; dup {
			return fmt.Errorf("store: party %s lists player %s twice", r.PartyID, player)
		}
		seen[player] = struct{}{}
		if player == r.LeaderID {
			leaderInMembers = true
		}
	}
	if !leaderInMembers {
		return fmt.Errorf("store: party %s names leader %s, who is not one of its members", r.PartyID, r.LeaderID)
	}
	return nil
}

// PartyRoster serves GET /internal/session/parties/{party_id}/roster: the party's
// membership, for a matchmaker filling a match's roster (design/19 §3; 03 §7.3). It is the
// read that turns a queue entry into players, and it needs nothing but Postgres — no
// presence, no Valkey — because a roster must not depend on who is online.
//
// 400 invalid_request for an id that is not a UUID, 404 not_found for a party that does not
// exist, 500 for a party whose stored membership contradicts itself.
func (h *Handlers) PartyRoster(w http.ResponseWriter, r *http.Request) {
	id, ok := h.partyID(w, r)
	if !ok {
		return
	}
	roster, err := h.Match.RosterByID(r.Context(), id)
	if errors.Is(err, store.ErrPartyNotFound) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such party")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := rosterIsConsistent(roster); err != nil {
		h.internalError(w, r, err)
		return
	}
	out := rosterResponse{
		PartyID:  roster.PartyID,
		LeaderID: roster.LeaderID,
		// Never a member nobody put there, and never JSON null: a roster is a list even
		// when it is empty.
		Players:  append([]string{}, roster.Players...),
		Size:     len(roster.Players),
		Revision: roster.Revision,
	}
	writeJSON(w, http.StatusOK, out)
}

type stateRequest struct {
	From      string          `json:"from"`
	To        string          `json:"to"`
	Revision  *int            `json:"revision"`
	MatchID   string          `json:"match_id"`
	Placement json.RawMessage `json:"placement"`
}

// PartyState serves POST /internal/session/parties/{party_id}/state (MS-3): a move
// through forming -> queued -> matched -> forming, conditional on from. 204 on success;
// 409 state_conflict with details.current when the party is no longer in from, which the
// Matchmaker ignores rather than retries; 409 revision_mismatch for a stale revision;
// 404 not_found; 400 invalid_request for a pair the state machine does not have. The
// party's members get party.updated only after the change has committed.
func (h *Handlers) PartyState(w http.ResponseWriter, r *http.Request) {
	id, ok := h.partyID(w, r)
	if !ok {
		return
	}
	var req stateRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMatchBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "request body is not the documented JSON")
		return
	}
	if req.MatchID != "" {
		if _, err := uuid.Parse(req.MatchID); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "match_id must be a UUID")
			return
		}
	}
	if string(req.Placement) == "null" {
		req.Placement = nil
	}
	_, notices, err := h.Match.TransitionParty(r.Context(), id, store.Transition{From: req.From, To: req.To,
		Revision: req.Revision, MatchID: req.MatchID, Placement: req.Placement})
	var conflict *store.StateConflictError
	var stale *store.RevisionMismatchError
	switch {
	case errors.As(err, &conflict):
		WriteErrorDetails(w, r, http.StatusConflict, "state_conflict", "the party is no longer in that state",
			map[string]string{"current": conflict.Current})
		return
	case errors.As(err, &stale):
		WriteErrorDetails(w, r, http.StatusConflict, "revision_mismatch", "the party has changed since that revision",
			map[string]int{"current_revision": stale.Current})
		return
	case errors.Is(err, store.ErrPartyNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "no such party")
		return
	case errors.Is(err, store.ErrInvalidTransition):
		WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	h.publish(r, notices)
	w.WriteHeader(http.StatusNoContent)
}

type eventRequest struct {
	PlayerID string          `json:"player_id"`
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
}

// MatchEvent serves POST /internal/session/events (MS-2): one match event for one
// player, written by the same atomic producer every other event uses, so it wakes a
// long-poll held on any Session instance and keeps resync semantics. Only match.found,
// match.failed and match.returned are accepted; anything else is 400 unknown_type. The
// answer is 200 {"seq"} with the event's sequence number.
func (h *Handlers) MatchEvent(w http.ResponseWriter, r *http.Request) {
	var req eventRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMatchBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "request body is not the documented JSON")
		return
	}
	if !events.MatchType(req.Type) {
		WriteError(w, r, http.StatusBadRequest, "unknown_type", "type must be match.found, match.failed or match.returned")
		return
	}
	if _, err := uuid.Parse(req.PlayerID); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "player_id must be a UUID")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(req.Payload, &payload); err != nil || payload == nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "payload must be a JSON object")
		return
	}
	if h.Publisher == nil {
		WriteError(w, r, http.StatusNotImplemented, "not_implemented", "events are not wired")
		return
	}
	ev, err := h.Publisher.Publish(r.Context(), req.PlayerID, req.Type, payload)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"seq": ev.Seq})
}
