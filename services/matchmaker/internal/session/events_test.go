package session

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"
)

// fakeSession records, in order, every state move and event a party's end produces, and answers
// a state move with stateStatus (204 unless a test says otherwise).
type fakeSession struct {
	mu          sync.Mutex
	calls       []string // "state from>to" or "event type player"
	events      []map[string]any
	moves       []map[string]any
	stateStatus int
	stateBody   string
}

func (f *fakeSession) serve(t *testing.T, partyID string, players []string) *Client {
	t.Helper()
	srv, _ := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/roster"):
			writeRoster(w, partyID, players...)
		case strings.HasSuffix(r.URL.Path, "/state"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.moves = append(f.moves, body)
			f.calls = append(f.calls, "state "+body["from"].(string)+">"+body["to"].(string))
			status := f.stateStatus
			if status == 0 {
				status = http.StatusNoContent
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(f.stateBody))
		case r.URL.Path == eventsPath:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.events = append(f.events, body)
			f.calls = append(f.calls, "event "+body["type"].(string))
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	return New(srv.URL, testKey, time.Second)
}

// MatchReturned moves the party matched → forming and then sends each member one
// match.returned (§7.2): `{match_id, party_id, revision, reason}`, the revision being the roster's.
func TestMatchReturnedTellsEveryMember(t *testing.T) {
	partyID, matchID := uuid.New().String(), uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	f := &fakeSession{}

	if err := f.serve(t, partyID, players).MatchReturned(context.Background(), matchID, partyID, "server_dead"); err != nil {
		t.Fatalf("MatchReturned: %v", err)
	}
	if strings.Join(f.calls, ",") != "state matched>forming,event match.returned,event match.returned" {
		t.Fatalf("calls = %v, want the move back to forming before one event per member", f.calls)
	}
	for i, e := range f.events {
		payload, _ := e["payload"].(map[string]any)
		if e["player_id"] != players[i] || e["type"] != "match.returned" {
			t.Errorf("event %d = %v, want match.returned to %s", i, e, players[i])
		}
		if payload["match_id"] != matchID || payload["party_id"] != partyID ||
			payload["reason"] != "server_dead" || payload["revision"] != float64(3) {
			t.Errorf("payload %d = %v", i, payload)
		}
	}
}

// A timeout moves the party queued → forming before its members are told (R15).
func TestMatchFailedReturnsThePartyToForming(t *testing.T) {
	partyID := uuid.New().String()
	f := &fakeSession{}
	if err := f.serve(t, partyID, []string{uuid.New().String()}).MatchFailed(context.Background(), partyID, "timeout"); err != nil {
		t.Fatalf("MatchFailed: %v", err)
	}
	if strings.Join(f.calls, ",") != "state queued>forming,event match.failed" {
		t.Fatalf("calls = %v", f.calls)
	}
}

// A party Session already has somewhere else is not a failure: the move is conditional, and the
// members are still told.
func TestReturningAPartyThatAlreadyMovedIsNotAFailure(t *testing.T) {
	partyID := uuid.New().String()
	f := &fakeSession{stateStatus: http.StatusConflict,
		stateBody: `{"error":{"code":"state_conflict","message":"x","details":{"current":"forming"}}}`}
	if err := f.serve(t, partyID, []string{uuid.New().String()}).MatchReturned(context.Background(), uuid.New().String(), partyID, "ended"); err != nil {
		t.Fatalf("MatchReturned: %v", err)
	}
	if len(f.events) != 1 {
		t.Fatalf("events = %d, want the member told anyway", len(f.events))
	}
}

// A Session that cannot be reached for the move is reported, and the members are still told.
func TestAFailedMoveIsReportedAndTheMembersAreStillTold(t *testing.T) {
	partyID := uuid.New().String()
	f := &fakeSession{stateStatus: http.StatusServiceUnavailable}
	if err := f.serve(t, partyID, []string{uuid.New().String()}).MatchFailed(context.Background(), partyID, "timeout"); err == nil {
		t.Fatal("a move Session could not make was not reported")
	}
	if len(f.events) != 1 {
		t.Fatalf("events = %d, want the member told anyway", len(f.events))
	}
}

// MatchFound sends each member one match.found, `{match_id, party_id, revision}`, and no
// credential or placement: those are read from GET /api/player/match and the ticket route.
func TestMatchFoundTellsEveryMember(t *testing.T) {
	partyID, matchID := uuid.New().String(), uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	f := &fakeSession{}
	if err := f.serve(t, partyID, players).MatchFound(context.Background(), matchID, partyID); err != nil {
		t.Fatalf("MatchFound: %v", err)
	}
	if strings.Join(f.calls, ",") != "event match.found,event match.found" {
		t.Fatalf("calls = %v, want one event per member and no state move", f.calls)
	}
	for i, e := range f.events {
		payload, _ := e["payload"].(map[string]any)
		if e["player_id"] != players[i] || e["type"] != TypeMatchFound {
			t.Errorf("event %d = %v, want match.found to %s", i, e, players[i])
		}
		if len(payload) != 3 || payload["match_id"] != matchID || payload["party_id"] != partyID ||
			payload["revision"] != float64(3) {
			t.Errorf("payload %d = %v, want exactly match_id, party_id and revision", i, payload)
		}
	}
}

// Once its match is written a party moves queued → matched with the match id and the placement,
// and nothing else is sent: match.found is not this call's.
func TestPartyMatchedMovesThePartyToMatched(t *testing.T) {
	partyID, matchID := uuid.New().String(), uuid.New().String()
	f := &fakeSession{}
	c := f.serve(t, partyID, nil)
	if err := c.PartyMatched(context.Background(), matchID, partyID, json.RawMessage(`{"transport":"otomo-udp"}`)); err != nil {
		t.Fatalf("PartyMatched: %v", err)
	}
	if strings.Join(f.calls, ",") != "state queued>matched" || f.moves[0]["match_id"] != matchID {
		t.Fatalf("calls = %v, moves = %v", f.calls, f.moves)
	}

	f.stateStatus, f.stateBody = http.StatusConflict, `{"error":{"code":"state_conflict","message":"x","details":{"current":"forming"}}}`
	if err := c.PartyMatched(context.Background(), matchID, partyID, json.RawMessage(`{}`)); err != nil {
		t.Errorf("a party no longer queued: err = %v, want nil", err)
	}
}
