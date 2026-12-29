package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
	"uuid"
)

// A move is POSTed to the party's state route with this service's key, carrying exactly the
// fields the move needs; Session's 204 is success.
func TestTransitionPostsTheMove(t *testing.T) {
	partyID, matchID := uuid.New().String(), uuid.New().String()
	var path, auth string
	var body map[string]any
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	})
	revision := 7
	err := New(srv.URL, testKey, time.Second).Transition(context.Background(), partyID, Transition{
		From: StateQueued, To: StateMatched, Revision: &revision, MatchID: matchID,
		Placement: json.RawMessage(`{"transport":"otomo-udp"}`),
	})
	if err != nil {
		t.Fatalf("Transition: %v", err)
	}
	if calls.Load() != 1 || path != "/internal/session/parties/"+partyID+"/state" || auth != "Bearer "+testKey {
		t.Fatalf("request = %s with %q after %d calls", path, auth, calls.Load())
	}
	placement, _ := body["placement"].(map[string]any)
	if body["from"] != "queued" || body["to"] != "matched" || body["revision"] != float64(7) ||
		body["match_id"] != matchID || placement["transport"] != "otomo-udp" {
		t.Fatalf("body = %v", body)
	}

	// A move with no match leaves the match fields out entirely: Session refuses a match_id
	// on any move but the one to matched.
	if err := New(srv.URL, testKey, time.Second).Transition(context.Background(), partyID,
		Transition{From: StateQueued, To: StateForming}); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"match_id", "placement", "revision"} {
		if _, ok := body[field]; ok {
			t.Errorf("a move to forming with no revision sent %s: %v", field, body)
		}
	}
}

// Session's two conflicts are classes of their own, with what Session said is current, and a
// missing party is the same class the roster read uses.
func TestTransitionClassifiesSessionsAnswers(t *testing.T) {
	cases := []struct {
		status int
		body   string
		check  func(error) bool
	}{
		{http.StatusConflict, `{"error":{"code":"state_conflict","message":"x","details":{"current":"launching"}}}`, func(err error) bool {
			var c *StateConflictError
			return errors.As(err, &c) && c.Current == "launching" && errors.Is(err, ErrStateConflict)
		}},
		{http.StatusConflict, `{"error":{"code":"revision_mismatch","message":"x","details":{"current_revision":9}}}`, func(err error) bool {
			var m *RevisionMismatchError
			return errors.As(err, &m) && m.Current == 9 && errors.Is(err, ErrRevisionMismatch)
		}},
		{http.StatusNotFound, `{"error":{"code":"not_found","message":"x"}}`, func(err error) bool { return errors.Is(err, ErrPartyNotFound) }},
		{http.StatusServiceUnavailable, ``, func(err error) bool { return errors.Is(err, ErrUnavailable) }},
		{http.StatusForbidden, `{"error":{"code":"forbidden","message":"x"}}`, func(err error) bool { return errors.Is(err, ErrRefused) }},
	}
	for _, c := range cases {
		srv, _ := rosterServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		err := New(srv.URL, testKey, time.Second).Transition(context.Background(), uuid.New().String(),
			Transition{From: StateForming, To: StateQueued})
		if !c.check(err) {
			t.Errorf("%d %s: err = %v", c.status, c.body, err)
		}
	}
}
