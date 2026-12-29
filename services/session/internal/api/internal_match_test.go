package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const testParty = "3f0c1a52-0f7e-4b6a-9a2e-5b8f0f0b8f21"

type fakeMatchStore struct {
	party   *store.Party
	roster  *store.Roster
	err     error
	notices []store.Notice
	got     store.Transition
}

func (f *fakeMatchStore) PartyByID(context.Context, string) (*store.Party, error) {
	return f.party, f.err
}

func (f *fakeMatchStore) RosterByID(context.Context, string) (*store.Roster, error) {
	return f.roster, f.err
}

func (f *fakeMatchStore) TransitionParty(_ context.Context, _ string, t store.Transition) (*store.Party, []store.Notice, error) {
	f.got = t
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.party, f.notices, nil
}

type matchPublisher struct {
	mu   sync.Mutex
	sent []string
}

func (p *matchPublisher) Publish(_ context.Context, player, typ string, _ any) (events.Event, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, player+" "+typ)
	return events.Event{Seq: int64(4126 + len(p.sent))}, nil
}

func serveInternal(t *testing.T, h *Handlers, pattern, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	switch pattern {
	case PartyReadPattern:
		mux.HandleFunc(pattern, h.MatchmakerParty)
	case PartyRosterPattern:
		mux.HandleFunc(pattern, h.PartyRoster)
	case PartyStatePattern:
		mux.HandleFunc(pattern, h.PartyState)
	case MatchEventPattern:
		mux.HandleFunc(pattern, h.MatchEvent)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code, body.Error.Details
}

// TestStateChangeEventsFollowTheCommit is 03 R24: party.updated reaches the members only
// when the transition committed; a refused or failed one emits nothing.
func TestStateChangeEventsFollowTheCommit(t *testing.T) {
	path := "/internal/session/parties/" + testParty + "/state"
	notices := []store.Notice{{PlayerID: "a", Type: events.TypePartyUpdated}, {PlayerID: "b", Type: events.TypePartyUpdated}}

	for name, c := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"conflict":   {&store.StateConflictError{Current: store.StateMatched}, http.StatusConflict, "state_conflict"},
		"stale":      {&store.RevisionMismatchError{Current: 9}, http.StatusConflict, "revision_mismatch"},
		"not found":  {store.ErrPartyNotFound, http.StatusNotFound, "not_found"},
		"invalid":    {store.ErrInvalidTransition, http.StatusBadRequest, "invalid_request"},
		"store down": {errors.New("connection refused"), http.StatusInternalServerError, "internal_error"},
	} {
		t.Run(name, func(t *testing.T) {
			pub := &matchPublisher{}
			h := &Handlers{Match: &fakeMatchStore{err: c.err, notices: notices}, Publisher: pub}
			rec := serveInternal(t, h, PartyStatePattern, http.MethodPost, path, `{"from":"queued","to":"forming"}`)
			code, details := errorOf(t, rec)
			if rec.Code != c.status || code != c.code {
				t.Fatalf("= %d %s, want %d %s", rec.Code, code, c.status, c.code)
			}
			if name == "conflict" && details["current"] != "matched" {
				t.Fatalf("conflict details = %v, want current matched", details)
			}
			if len(pub.sent) != 0 {
				t.Fatalf("a transition that did not commit emitted %v", pub.sent)
			}
		})
	}

	pub := &matchPublisher{}
	fake := &fakeMatchStore{party: &store.Party{ID: testParty}, notices: notices}
	h := &Handlers{Match: fake, Publisher: pub}
	rec := serveInternal(t, h, PartyStatePattern, http.MethodPost, path,
		`{"from":"queued","to":"matched","match_id":"9b2a7f30-2f5e-4d3a-8a41-6c9d0e1f2a3b","placement":{"transport":"otomo-udp"}}`)
	if rec.Code != http.StatusNoContent || len(pub.sent) != 2 || fake.got.To != store.StateMatched || fake.got.MatchID == "" {
		t.Fatalf("committed transition = %d, sent %v, store saw %+v", rec.Code, pub.sent, fake.got)
	}
}

// MS-2: only the three match types are emitted, each through the producer, answering the
// event's sequence number; anything else is 400 unknown_type.
func TestMatchEventsAreTheOnlyTypesAccepted(t *testing.T) {
	pub := &matchPublisher{}
	h := &Handlers{Publisher: pub}
	for _, typ := range []string{"match.found", "match.failed", "match.returned"} {
		rec := serveInternal(t, h, MatchEventPattern, http.MethodPost, "/internal/session/events",
			`{"player_id":"`+testParty+`","type":"`+typ+`","payload":{"match_id":"m"}}`)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"seq":`) {
			t.Fatalf("%s = %d %s", typ, rec.Code, rec.Body)
		}
	}
	for _, typ := range []string{"party.updated", "friend.request", "match.whatever", ""} {
		rec := serveInternal(t, h, MatchEventPattern, http.MethodPost, "/internal/session/events",
			`{"player_id":"`+testParty+`","type":"`+typ+`","payload":{}}`)
		if code, _ := errorOf(t, rec); rec.Code != http.StatusBadRequest || code != "unknown_type" {
			t.Fatalf("%q = %d %s, want 400 unknown_type", typ, rec.Code, code)
		}
	}
	if len(pub.sent) != 3 {
		t.Fatalf("published %v, want only the three match events", pub.sent)
	}
	rec := serveInternal(t, h, MatchEventPattern, http.MethodPost, "/internal/session/events",
		`{"player_id":"not-a-uuid","type":"match.found","payload":{}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad player_id = %d", rec.Code)
	}
}

// MS-1: the party as the Matchmaker reads it, members with presence; 404 for no party.
func TestMatchmakerReadsAParty(t *testing.T) {
	party := &store.Party{ID: testParty, LeaderID: "a", State: store.StateQueued, Revision: 7,
		Settings: map[string]string{"mode": "standard"}, Members: []store.Member{{PlayerID: "a"}, {PlayerID: "b"}}}
	h := &Handlers{Match: &fakeMatchStore{party: party}, Presence: &fakePresence{statuses: map[string]string{"a": "online"}}}
	rec := serveInternal(t, h, PartyReadPattern, http.MethodGet, "/internal/session/parties/"+testParty, "")
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	members, _ := out["members"].([]any)
	if rec.Code != http.StatusOK || out["state"] != "queued" || out["revision"] != float64(7) || out["match_id"] != nil || len(members) != 2 ||
		members[0].(map[string]any)["status"] != "online" || members[1].(map[string]any)["status"] != "offline" {
		t.Fatalf("read = %d %s", rec.Code, rec.Body)
	}
	h.Match = &fakeMatchStore{err: store.ErrPartyNotFound}
	if rec := serveInternal(t, h, PartyReadPattern, http.MethodGet, "/internal/session/parties/"+testParty, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("no party = %d, want 404", rec.Code)
	}
}

// GET /party shows a matched party's match without a credential; in_game is unchanged.
func TestPartyResponseShowsTheMatchWhileMatched(t *testing.T) {
	h := &Handlers{}
	matched := h.partyFrom(&store.Party{ID: testParty, State: store.StateMatched, MatchID: "9b2a",
		MatchPlacement: json.RawMessage(`{"transport":"otomo-udp","region":"ap-southeast-1","endpoint":{"address":"play.example.com","port":27000},"meta":{"protocol":"enet"}}`)})
	raw, _ := json.Marshal(matched)
	if !strings.Contains(string(raw), `"match":{"match_id":"9b2a","transport":"otomo-udp","region":"ap-southeast-1","endpoint":{"address":"play.example.com","port":27000}}`) ||
		strings.Contains(string(raw), "credential") {
		t.Fatalf("matched party = %s", raw)
	}
	inGame, _ := json.Marshal(h.partyFrom(&store.Party{ID: testParty, State: store.StateInGame, AllocationID: "c4e1", MatchAddress: "play.example.com", MatchPort: 27000}))
	if !strings.Contains(string(inGame), `"match":{"allocation_id":"c4e1","address":"play.example.com","port":27000}`) {
		t.Fatalf("in_game party changed shape: %s", inGame)
	}
	forming, _ := json.Marshal(h.partyFrom(&store.Party{ID: testParty, State: store.StateForming}))
	if strings.Contains(string(forming), `"match"`) {
		t.Fatalf("a forming party has a match: %s", forming)
	}
}

// TestPartyRosterIsTheRosterAndNothingElse pins the body: five fields, the members' player
// ids in the store's order, a size that counts them and the revision they were read at. A
// field a matchmaker does not need is one this service would have to keep true for it.
func TestPartyRosterIsTheRosterAndNothingElse(t *testing.T) {
	fake := &fakeMatchStore{roster: &store.Roster{
		PartyID: testParty, LeaderID: "018f4a3e-1c2d-7abc-8def-0123456789a0",
		Players:  []string{"018f4a3e-1c2d-7abc-8def-0123456789a0", "018f4a3e-1c2d-7abc-8def-0123456789a1", "018f4a3e-1c2d-7abc-8def-0123456789a2"},
		Revision: 4,
	}}
	h := &Handlers{Match: fake}
	rec := serveInternal(t, h, PartyRosterPattern, http.MethodGet, "/internal/session/parties/"+testParty+"/roster", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("roster = %d %s", rec.Code, rec.Body)
	}

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !slices.Equal(keys, []string{"leader_id", "party_id", "players", "revision", "size"}) {
		t.Fatalf("body has %v, want exactly party_id, leader_id, players, size, revision", keys)
	}
	players, _ := out["players"].([]any)
	if len(players) != 3 || players[0] != "018f4a3e-1c2d-7abc-8def-0123456789a0" || players[2] != "018f4a3e-1c2d-7abc-8def-0123456789a2" {
		t.Fatalf("players = %v, want the store's order", out["players"])
	}
	if out["party_id"] != testParty || out["leader_id"] != "018f4a3e-1c2d-7abc-8def-0123456789a0" ||
		out["size"] != float64(3) || out["revision"] != float64(4) {
		t.Fatalf("body = %s", rec.Body)
	}
}

// TestPartyRosterRefusesWhatItCannotAnswer: 400 for an id that is not a UUID, 404 for a
// party that does not exist, 500 for the store, and 500 for a stored membership that
// contradicts itself — a leader who is not a member, or a player listed twice. Those two
// are reported rather than repaired, because either repair would put a player in a match
// on a guess.
func TestPartyRosterRefusesWhatItCannotAnswer(t *testing.T) {
	rosterPath := "/internal/session/parties/" + testParty + "/roster"
	brokenRoster := func(r *store.Roster) *fakeMatchStore { return &fakeMatchStore{roster: r} }

	tests := []struct {
		name  string
		path  string
		store *fakeMatchStore
		want  int
		code  string
	}{
		{"a malformed id", "/internal/session/parties/not-a-uuid/roster",
			brokenRoster(&store.Roster{PartyID: testParty, LeaderID: "a", Players: []string{"a"}, Revision: 1}),
			http.StatusBadRequest, "invalid_request"},
		{"an unknown party", rosterPath, &fakeMatchStore{err: store.ErrPartyNotFound},
			http.StatusNotFound, "not_found"},
		{"a store failure", rosterPath, &fakeMatchStore{err: errors.New("connection refused")},
			http.StatusInternalServerError, "internal_error"},
		{"a leader who is not a member", rosterPath,
			brokenRoster(&store.Roster{PartyID: testParty, LeaderID: "a", Players: []string{"b"}, Revision: 2}),
			http.StatusInternalServerError, "internal_error"},
		{"a player listed twice", rosterPath,
			brokenRoster(&store.Roster{PartyID: testParty, LeaderID: "a", Players: []string{"a", "a"}, Revision: 2}),
			http.StatusInternalServerError, "internal_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &Handlers{Match: tt.store}
			// The path's id is the only thing the malformed case changes, so the party id
			// in the store stays valid and the 400 has to come from the path.
			rec := serveInternal(t, h, PartyRosterPattern, http.MethodGet, tt.path, "")
			code, _ := errorOf(t, rec)
			if rec.Code != tt.want || code != tt.code {
				t.Fatalf("= %d %s, want %d %s", rec.Code, code, tt.want, tt.code)
			}
		})
	}
}
