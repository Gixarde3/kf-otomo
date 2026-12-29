package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// doRankPlayer calls the internal per-player read. There is no caller identity: a service key
// names a service, and the player is in the path.
func doRankPlayer(t *testing.T, h *Handlers, id string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/internal/session/rank/players/"+id, nil)
	req.SetPathValue("player_id", id)
	rec := httptest.NewRecorder()
	h.RankPlayer(rec, req)
	return rec
}

// TestRankPlayerShowsEveryRuleType: the ladder's rule types in its order, a missing row as
// zero points in the lowest tier with no updated_at key at all, and the tier derived from the
// ladder in force (the stored "gold" is ignored).
func TestRankPlayerShowsEveryRuleType(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	f := &fakeRanks{rows: map[string]store.Rank{
		"casual": {PlayerID: boardPlayer, RuleType: "casual", Points: 150, Tier: "gold", UpdatedAt: at},
	}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRankPlayer(t, h, boardPlayer.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body)
	}
	var raw struct {
		PlayerID string           `json:"player_id"`
		Ranks    []map[string]any `json:"ranks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw.PlayerID != boardPlayer.String() || len(raw.Ranks) != 2 {
		t.Fatalf("body = %s, want the player and the ladder's 2 rule types", rec.Body)
	}
	ranked, casual := raw.Ranks[0], raw.Ranks[1]
	if ranked["rule_type"] != "ranked" || ranked["points"] != float64(0) || ranked["tier"] != "bronze" {
		t.Errorf("ranked = %v, want zero points in the lowest tier", ranked)
	}
	if _, has := ranked["updated_at"]; has {
		t.Errorf("ranked = %v, want no updated_at key for a rule type with no row", ranked)
	}
	if casual["rule_type"] != "casual" || casual["points"] != float64(150) || casual["tier"] != "silver" {
		t.Errorf("casual = %v, want 150 points in silver (derived, not the stored gold)", casual)
	}
	if casual["updated_at"] != at.Format(time.RFC3339) {
		t.Errorf("casual updated_at = %v, want %s", casual["updated_at"], at.Format(time.RFC3339))
	}
}

// TestRankPlayerRetiersAfterALadderChange: a published ladder re-tiers on the next read.
func TestRankPlayerRetiersAfterALadderChange(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{
		"ranked": {PlayerID: boardPlayer, RuleType: "ranked", Points: 150, Tier: "silver", UpdatedAt: time.Unix(1, 0).UTC()},
	}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}
	if got := decodePlayerTier(t, doRankPlayer(t, h, boardPlayer.String())); got != "silver" {
		t.Fatalf("tier = %q, want silver", got)
	}
	next, err := rank.Parse([]byte(`{"rule_types":["ranked"],"tiers":[{"key":"bronze","min_points":0},{"key":"gold","min_points":120}]}`))
	if err != nil {
		t.Fatal(err)
	}
	h.RankRules = rank.Static{T: next}
	if got := decodePlayerTier(t, doRankPlayer(t, h, boardPlayer.String())); got != "gold" {
		t.Errorf("tier after the ladder changed = %q, want gold", got)
	}
}

func decodePlayerTier(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out rankPlayerBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Ranks) == 0 {
		t.Fatalf("decode %q: %v", rec.Body, err)
	}
	return out.Ranks[0].Tier
}

func TestRankPlayerRefusals(t *testing.T) {
	h := &Handlers{Ranks: &fakeRanks{noProfile: true}, RankRules: rank.Static{T: handlerTable(t)}}
	rec := doRankPlayer(t, h, uuid.New().String())
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "player_not_found") {
		t.Errorf("unknown player = %d %s, want 404 player_not_found", rec.Code, rec.Body)
	}
	for _, id := range []string{"not-a-uuid", uuid.Nil().String()} {
		rec = doRankPlayer(t, h, id)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_player_id") {
			t.Errorf("%q = %d %s, want 400 invalid_player_id", id, rec.Code, rec.Body)
		}
	}
}
