package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// get sends one GET and returns the status, the raw body and the decoded JSON.
func get(t *testing.T, url string) (int, string, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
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
	return resp.StatusCode, string(raw), out
}

// TestMatchPlayersAnswersTheRoster: the route answers the players a formed match holds, in the
// order the store gives them, keyed by the id in the path. That list is what chat compares a
// player against, so a route that answered the wrong match (or a stale one) would be a channel
// open to the wrong people.
func TestMatchPlayersAnswersTheRoster(t *testing.T) {
	fake := &fakeStore{playersResult: []string{playerA, playerB, playerC}}
	srv := matchServer(t, Deps{Matches: fake})

	status, _, body := get(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/players")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200 (%v)", status, body)
	}
	if body["match_id"] != matchID {
		t.Fatalf("match_id = %v, want %s", body["match_id"], matchID)
	}
	players, _ := body["player_ids"].([]any)
	if len(players) != 3 || players[0] != playerA || players[1] != playerB || players[2] != playerC {
		t.Fatalf("player_ids = %v, want [%s %s %s]", body["player_ids"], playerA, playerB, playerC)
	}
	if fake.playersCalls != 1 || fake.playersID != matchID {
		t.Fatalf("store saw %d calls for %q, want 1 for %s", fake.playersCalls, fake.playersID, matchID)
	}
}

// TestMatchPlayersAnswersAnEmptyMatch: a match that exists with nobody in it is a 200 with an
// empty list, not a 404 and not JSON null. Chat distinguishes the two: an empty roster refuses
// the caller (403, they are not in it), a missing match is a different answer again, and a body
// of `null` would make a reader's range panic rather than refuse.
func TestMatchPlayersAnswersAnEmptyMatch(t *testing.T) {
	fake := &fakeStore{playersResult: nil}
	srv := matchServer(t, Deps{Matches: fake})

	status, raw, _ := get(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/players")
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", status, raw)
	}
	if want := `"player_ids":[]`; !strings.Contains(raw, want) {
		t.Fatalf("body %s does not carry %s", raw, want)
	}
}

// TestMatchPlayersUnknownMatchIs404: an id this service never formed has no roster to answer, and
// saying so is what keeps "no such match" out of the 200-with-nobody answer above.
func TestMatchPlayersUnknownMatchIs404(t *testing.T) {
	fake := &fakeStore{playersErr: store.ErrMatchNotFound}
	srv := matchServer(t, Deps{Matches: fake})

	status, _, body := get(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/players")
	if status != http.StatusNotFound {
		t.Fatalf("status %d, want 404 (%v)", status, body)
	}
	errBody, _ := body["error"].(map[string]any)
	if errBody["code"] != "match_not_found" {
		t.Fatalf("code = %v, want match_not_found", errBody["code"])
	}
}

// TestMatchPlayersRefusesANonUUID: the id is a path segment, so a malformed one is refused before
// the store is asked anything.
func TestMatchPlayersRefusesANonUUID(t *testing.T) {
	for name, id := range map[string]string{
		"not a uuid": "nope",
		"nil uuid":   "00000000-0000-0000-0000-000000000000",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeStore{}
			srv := matchServer(t, Deps{Matches: fake})
			status, _, body := get(t, srv.URL+InternalPrefix+"/matches/"+id+"/players")
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400 (%v)", status, body)
			}
			errBody, _ := body["error"].(map[string]any)
			if errBody["code"] != "invalid_match_id" {
				t.Fatalf("code = %v, want invalid_match_id", errBody["code"])
			}
			if fake.playersCalls != 0 {
				t.Fatalf("a refused read reached the store %d times", fake.playersCalls)
			}
		})
	}
}

// TestMatchPlayersWithoutAStoreIs500: a server built with no match store is a programming error;
// it answers 500 rather than an empty roster, which would read as "nobody was in this match" and
// refuse every member of it.
func TestMatchPlayersWithoutAStoreIs500(t *testing.T) {
	srv := matchServer(t, Deps{})
	status, _, body := get(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/players")
	if status != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500 (%v)", status, body)
	}
}
