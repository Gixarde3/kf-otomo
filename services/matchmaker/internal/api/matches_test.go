package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

const (
	matchID  = "018f4a3e-1c2d-7abc-8def-0123456789cd"
	playerA  = "018f4a3e-1c2d-7abc-8def-0000000000a1"
	playerB  = "018f4a3e-1c2d-7abc-8def-0000000000b2"
	playerC  = "018f4a3e-1c2d-7abc-8def-0000000000c3"
	endedAtS = "2026-11-02T12:00:00Z"
)

// fakeStore answers the handlers' two calls and remembers what it was asked, so a test can tell a
// refusal by the handler (the store was not called) from one by the store.
type fakeStore struct {
	mu sync.Mutex

	registerResult store.RegisterResult
	registerErr    error
	registerCalls  int
	registeredID   string
	registeredSrc  string
	registered     []string

	endResult store.EndResult
	endErr    error
	endCalls  int
	endedID   string

	playersResult []string
	playersErr    error
	playersCalls  int
	playersID     string
}

func (f *fakeStore) Register(_ context.Context, id, source string, players []string) (store.RegisterResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registerCalls++
	f.registeredID, f.registeredSrc, f.registered = id, source, players
	if f.registerErr != nil {
		return store.RegisterResult{}, f.registerErr
	}
	return f.registerResult, nil
}

func (f *fakeStore) End(_ context.Context, id string) (store.EndResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endCalls++
	f.endedID = id
	if f.endErr != nil {
		return store.EndResult{}, f.endErr
	}
	return f.endResult, nil
}

func (f *fakeStore) Players(_ context.Context, id string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.playersCalls++
	f.playersID = id
	if f.playersErr != nil {
		return nil, f.playersErr
	}
	return f.playersResult, nil
}

// matchServer serves the handler table through a real ServeMux, so a test also proves the route
// pattern is the one the mux parses — including the {id} wildcard the ended route depends on.
func matchServer(t *testing.T, d Deps) *httptest.Server {
	t.Helper()
	handlers := Handlers(d)
	mux := http.NewServeMux()
	for _, rt := range Routes() {
		mux.Handle(rt.Pattern(), handlers[rt.Pattern()])
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// post sends body to path and returns the status and the decoded JSON.
func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
	}
	return resp.StatusCode, out
}

func registerBodyJSON(players ...string) string {
	ids, _ := json.Marshal(players)
	return `{"match_id":"` + matchID + `","source":"allocator","player_ids":` + string(ids) + `}`
}

// TestRegisterMatchAnswers201Then200: the first registration creates, a replay of the same roster
// changes nothing and says so with created=false, and both answer the roster as registered.
func TestRegisterMatchAnswers201Then200(t *testing.T) {
	fake := &fakeStore{}
	srv := matchServer(t, Deps{Matches: fake})

	fake.registerResult = store.RegisterResult{Created: true, Players: []string{playerA, playerB}}
	status, body := post(t, srv.URL+InternalPrefix+"/matches", registerBodyJSON(playerA, playerB))
	if status != http.StatusCreated {
		t.Fatalf("first registration: status %d, want 201 (%v)", status, body)
	}
	if body["created"] != true || body["match_id"] != matchID {
		t.Fatalf("first registration body = %v", body)
	}

	fake.registerResult = store.RegisterResult{Created: false, Players: []string{playerA, playerB}}
	status, body = post(t, srv.URL+InternalPrefix+"/matches", registerBodyJSON(playerA, playerB))
	if status != http.StatusOK {
		t.Fatalf("replay: status %d, want 200 (%v)", status, body)
	}
	if body["created"] != false {
		t.Fatalf("replay body = %v, want created=false", body)
	}
	if fake.registerCalls != 2 || fake.registeredID != matchID || fake.registeredSrc != "allocator" {
		t.Fatalf("store saw %d calls for %q/%q", fake.registerCalls, fake.registeredID, fake.registeredSrc)
	}
}

// TestRegisterMatchDeduplicatesTheRoster: a caller assembling a roster from two sources can send
// one player twice. That is one player in the claim, not two, and it is not an error.
func TestRegisterMatchDeduplicatesTheRoster(t *testing.T) {
	fake := &fakeStore{registerResult: store.RegisterResult{Created: true, Players: []string{playerA, playerB}}}
	srv := matchServer(t, Deps{Matches: fake})
	post(t, srv.URL+InternalPrefix+"/matches", registerBodyJSON(playerA, playerB, playerA, playerA))
	if len(fake.registered) != 2 || fake.registered[0] != playerA || fake.registered[1] != playerB {
		t.Fatalf("store was given %v, want each player once in order", fake.registered)
	}
}

// TestRegisterMatchRefusesMalformedBodies: every one of these is a 400 that must leave nothing
// behind, so the store is never called. The unknown-field case is the strictness test: a caller
// that sends `players` instead of `player_ids` is told, rather than registered with no roster.
func TestRegisterMatchRefusesMalformedBodies(t *testing.T) {
	cases := map[string]struct{ body, code string }{
		"not json":            {`{`, "invalid_body"},
		"unknown field":       {`{"match_id":"` + matchID + `","source":"a","player_ids":["` + playerA + `"],"players":["` + playerA + `"]}`, "invalid_body"},
		"two values":          {registerBodyJSON(playerA) + `{}`, "invalid_body"},
		"no match id":         {`{"source":"a","player_ids":["` + playerA + `"]}`, "invalid_match_id"},
		"not a uuid":          {`{"match_id":"nope","source":"a","player_ids":["` + playerA + `"]}`, "invalid_match_id"},
		"nil uuid":            {`{"match_id":"00000000-0000-0000-0000-000000000000","source":"a","player_ids":["` + playerA + `"]}`, "invalid_match_id"},
		"no source":           {`{"match_id":"` + matchID + `","player_ids":["` + playerA + `"]}`, "missing_source"},
		"no players":          {`{"match_id":"` + matchID + `","source":"a","player_ids":[]}`, "no_players"},
		"a player not a uuid": {registerBodyJSON(playerA, "nope"), "invalid_player_id"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeStore{}
			srv := matchServer(t, Deps{Matches: fake})
			status, body := post(t, srv.URL+InternalPrefix+"/matches", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 (%v)", status, body)
			}
			errBody, _ := body["error"].(map[string]any)
			if errBody["code"] != tc.code {
				t.Fatalf("code = %v, want %q", errBody["code"], tc.code)
			}
			if fake.registerCalls != 0 {
				t.Fatalf("a refused registration reached the store %d times", fake.registerCalls)
			}
		})
	}
}

// TestRegisterMatchRefusesADifferentRoster: 409, because the roster is what a payout is built
// from and a caller that could extend it after the match would be adding a player who was never
// in it.
func TestRegisterMatchRefusesADifferentRoster(t *testing.T) {
	fake := &fakeStore{registerErr: store.ErrRosterConflict}
	srv := matchServer(t, Deps{Matches: fake})
	status, body := post(t, srv.URL+InternalPrefix+"/matches", registerBodyJSON(playerA))
	if status != http.StatusConflict {
		t.Fatalf("status %d, want 409 (%v)", status, body)
	}
	errBody, _ := body["error"].(map[string]any)
	if errBody["code"] != "roster_conflict" {
		t.Fatalf("code = %v, want roster_conflict", errBody["code"])
	}
}

// TestEndedUnknownMatchIs404: an id the platform never registered has no roster, so there is
// nothing to claim and nothing to pay.
func TestEndedUnknownMatchIs404(t *testing.T) {
	fake := &fakeStore{endErr: store.ErrMatchNotFound}
	srv := matchServer(t, Deps{Matches: fake})
	status, body := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", "")
	if status != http.StatusNotFound {
		t.Fatalf("status %d, want 404 (%v)", status, body)
	}
	errBody, _ := body["error"].(map[string]any)
	if errBody["code"] != "not_found" {
		t.Fatalf("code = %v, want not_found", errBody["code"])
	}
}

// TestEndedRefusesAPathThatIsNotAUUID: the wildcard is free text, so the handler checks it rather
// than passing it to Postgres, where it would be a 500 instead of a 400.
func TestEndedRefusesAPathThatIsNotAUUID(t *testing.T) {
	fake := &fakeStore{}
	srv := matchServer(t, Deps{Matches: fake})
	status, body := post(t, srv.URL+InternalPrefix+"/matches/not-a-uuid/ended", "")
	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (%v)", status, body)
	}
	if fake.endCalls != 0 {
		t.Fatalf("a refused end reached the store %d times", fake.endCalls)
	}
}

// TestEndedUsesTheRegisteredRosterNotTheBody is the point of the route: a game server that sends a
// roster of its own changes nothing, because the claim is built from what the Allocator
// registered. The response says which roster was used, and it is the stored one.
func TestEndedUsesTheRegisteredRosterNotTheBody(t *testing.T) {
	fake := &fakeStore{endResult: store.EndResult{
		MatchID: matchID, Players: []string{playerA, playerB}, EndedAt: mustTime(t, endedAtS),
	}}
	srv := matchServer(t, Deps{Matches: fake})
	body := `{"player_ids":["` + playerC + `"]}`
	status, out := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", body)
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200 (%v)", status, out)
	}
	players, _ := out["player_ids"].([]any)
	if len(players) != 2 || players[0] != playerA || players[1] != playerB {
		t.Fatalf("roster = %v, want the registered [a b]", players)
	}
	if out["ended_at"] != endedAtS {
		t.Fatalf("ended_at = %v, want %s", out["ended_at"], endedAtS)
	}
	if fake.endCalls != 1 || fake.endedID != matchID {
		t.Fatalf("store saw %d ends for %q", fake.endCalls, fake.endedID)
	}
}

// TestEndedTwiceSaysItAlreadyEnded: the second end is a 200 with the same timestamp and roster and
// already_ended=true, and its claim is not pending — the match ended once.
func TestEndedTwiceSaysItAlreadyEnded(t *testing.T) {
	fake := &fakeStore{endResult: store.EndResult{
		MatchID: matchID, Players: []string{playerA}, EndedAt: mustTime(t, endedAtS),
	}}
	srv := matchServer(t, Deps{Matches: fake})

	_, first := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", "")
	if first["already_ended"] != false || first["claim"] != "pending" {
		t.Fatalf("first end = %v, want already_ended=false and a pending claim", first)
	}

	fake.endResult.AlreadyEnded = true
	fake.endResult.Claimed = true
	status, second := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", "")
	if status != http.StatusOK {
		t.Fatalf("second end: status %d (%v)", status, second)
	}
	if second["already_ended"] != true || second["claim"] != "recorded" {
		t.Fatalf("second end = %v, want already_ended=true and claim recorded", second)
	}
	if second["ended_at"] != first["ended_at"] {
		t.Fatalf("the second end moved the timestamp: %v then %v", first["ended_at"], second["ended_at"])
	}
}

// TestNoStoreIsAnInternalError: a server built without a match store is a programming error and
// answers 500 rather than admitting every call, the same way a missing key set does.
func TestNoStoreIsAnInternalError(t *testing.T) {
	srv := matchServer(t, Deps{})
	for name, req := range map[string]struct{ path, body string }{
		"register": {InternalPrefix + "/matches", registerBodyJSON(playerA)},
		"ended":    {InternalPrefix + "/matches/" + matchID + "/ended", ""},
	} {
		if status, body := post(t, srv.URL+req.path, req.body); status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500 (%v)", name, status, body)
		}
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
