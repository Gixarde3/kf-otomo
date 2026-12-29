package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/servicekey"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// stubRankStore answers the rank routes without Postgres, so a test can check which caller
// reaches which listener rather than what the store does (internal/store/rank_test.go owns
// that). The board is one named player on 25 points, which is enough to tell a rendered page
// from an empty one.
type stubRankStore struct{}

func (stubRankStore) ListRanks(context.Context, uuid.UUID) ([]store.Rank, error) {
	return nil, nil
}

func (stubRankStore) PlayerRanks(context.Context, uuid.UUID) ([]store.Rank, error) {
	return nil, nil
}

func (stubRankStore) GetRank(context.Context, uuid.UUID, string) (store.Rank, error) {
	return store.Rank{}, store.ErrRankNotFound
}

func (stubRankStore) AwardRankPoints(_ context.Context, in store.RankAward, table rank.Table) (store.RankAwardResult, error) {
	return store.RankAwardResult{
		Rank:    store.Rank{PlayerID: in.PlayerID, RuleType: in.RuleType, Points: in.Delta, Tier: table.TierFor(in.Delta)},
		Applied: true,
	}, nil
}

func (stubRankStore) RankBoard(context.Context, store.RankBoardQuery) ([]store.RankBoardEntry, error) {
	return []store.RankBoardEntry{
		{PlayerID: uuid.MustParse(testPartyID), Points: 25, DisplayName: "Tanuki", Discriminator: 4417},
	}, nil
}

func (stubRankStore) RankStanding(context.Context, uuid.UUID, string, bool, int) (store.RankStanding, error) {
	return store.RankStanding{Points: 25, Position: 3}, nil
}

// testRankAwardBody is what a matchmaker sends for one player after one match.
func testRankAwardBody() string {
	return `{"player_id":"` + testPartyID + `","rule_type":"ranked","delta":25,"key":"` + testAllocID + `"}`
}

// getBody GETs a URL with an optional bearer token and returns the status and the body, so a
// test can check what a route answered rather than only that it answered. call is the
// status-only helper the key matrices use.
func (h *harness) getBody(t *testing.T, url, key string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestRankWriterKeyIsNotAPlayerToken is the rank pair of the two-plane boundary, in both
// directions: the platform's key does not open a player route (it is not a player token, so
// the public listener answers 401), and a player token does not open the internal listener
// (no configured service key matches, so it answers 401 before any route runs). The routes
// themselves are in api's table and in internalRoutes, so the generic matrices there cover
// the rest.
func TestRankWriterKeyIsNotAPlayerToken(t *testing.T) {
	keys, texts := internalKeys(t)
	matchmakerKey := texts[servicekey.RoleMatchmaker]
	h := newHarness(t, func(d *Deps) {
		d.CallbackKeys = keys
		d.Handlers = &api.Handlers{Ranks: stubRankStore{}}
	})
	internal := "http://" + h.InternalAddr().String()

	// The writer's key on the player's own rank reads: refused as a token. The board is one
	// of them: it is a player route, and a key is not a player.
	for _, path := range []string{
		"/api/player/session/rank",
		"/api/player/session/rank/ranked",
		"/api/player/session/rank/board?rule_type=ranked",
	} {
		if got := call(t, h, http.MethodGet, h.publicURL+path, matchmakerKey, ""); got != http.StatusUnauthorized {
			t.Errorf("the matchmaker's key on GET %s = %d, want 401: a service key is not a player token", path, got)
		}
	}

	// A player's token on the writer: refused as a key.
	if got := call(t, h, http.MethodPost, internal+"/internal/session/rank/awards", h.playerToken(t), testRankAwardBody()); got != http.StatusUnauthorized {
		t.Errorf("a player token on the rank award = %d, want 401", got)
	}

	// And the writer's own key does reach it, so the 401s above are about the key and not
	// about the route being absent.
	if got := call(t, h, http.MethodPost, internal+"/internal/session/rank/awards", matchmakerKey, testRankAwardBody()); got != http.StatusOK {
		t.Errorf("the matchmaker's key on its own award route = %d, want 200", got)
	}
}

// TestRankBoardIsReadOnBothPlanes drives the board on both listeners with the credential each
// one admits. What differs is not the rows but the caller line: only the player reader has an
// identity to place, so only its answer carries `you`.
//
// The two defaults differ too, and are asserted here because they are the plane's policy
// rather than a parsing detail: a player sees named players only, and a service sees every
// player unless it asks otherwise.
func TestRankBoardIsReadOnBothPlanes(t *testing.T) {
	keys, byRole := internalKeys(t)
	matchmakerKey := byRole[servicekey.RoleMatchmaker]
	h := newHarness(t, func(d *Deps) {
		d.CallbackKeys = keys
		d.Handlers = &api.Handlers{Ranks: stubRankStore{}}
	})
	internal := "http://" + h.InternalAddr().String()
	query := "?rule_type=ranked"

	code, body := h.getBody(t, internal+"/internal/session/rank/board"+query, matchmakerKey)
	if code != http.StatusOK {
		t.Fatalf("the matchmaker's key on the internal board = %d %s, want 200", code, body)
	}
	if !strings.Contains(body, `"rows":[{"player_id":"`+testPartyID+`","points":25,"tier":`) {
		t.Errorf("the internal board answered %s, want the store's row", body)
	}
	if !strings.Contains(body, `"named_only":false`) {
		t.Errorf("the internal board answered %s, want named_only false: a service lists every player", body)
	}
	if strings.Contains(body, `"you"`) {
		t.Errorf("the internal board answered a caller line: %s", body)
	}

	code, body = h.getBody(t, h.publicURL+"/api/player/session/rank/board"+query, h.playerToken(t))
	if code != http.StatusOK {
		t.Fatalf("a player's token on the player board = %d %s, want 200", code, body)
	}
	if !strings.Contains(body, `"named_only":true`) {
		t.Errorf("the player board answered %s, want named_only true: the screen lists named players", body)
	}
	if !strings.Contains(body, `"you":{"position":3,"points":25,"tier":`) {
		t.Errorf("the player board answered %s, want the caller's own position", body)
	}

	// Each credential on the other plane's route.
	if got := call(t, h, http.MethodGet, internal+"/internal/session/rank/board"+query, h.playerToken(t), ""); got != http.StatusUnauthorized {
		t.Errorf("a player token on the internal board = %d, want 401", got)
	}
	if got := call(t, h, http.MethodGet, h.publicURL+"/api/player/session/rank/board"+query, matchmakerKey, ""); got != http.StatusUnauthorized {
		t.Errorf("the matchmaker's key on the player board = %d, want 401", got)
	}
}
