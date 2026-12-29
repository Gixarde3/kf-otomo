package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const handlerLadder = `{
  "rule_types": ["ranked", "casual"],
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 100}
  ]
}`

func handlerTable(t *testing.T) *rank.Table {
	t.Helper()
	table, err := rank.Parse([]byte(handlerLadder))
	if err != nil {
		t.Fatalf("parse the test ladder: %v", err)
	}
	return table
}

// fakeRanks is the store the rank handlers see: rows by rule type, and a record of the
// award it was asked to apply. board is the page a board read answers, standing the place a
// player has on it, and boardQuery / standingCalls record what the handlers asked for — the
// page and the caller's position are separate reads, so which one ran is part of what a test
// asserts.
type fakeRanks struct {
	rows    map[string]store.Rank
	awarded []store.RankAward
	player  uuid.UUID
	applied bool
	err     error
	// noProfile makes PlayerRanks answer store.ErrRankPlayerNotFound.
	noProfile bool

	board          []store.RankBoardEntry
	boardQuery     store.RankBoardQuery
	boardCalls     int
	standing       store.RankStanding
	standingErr    error
	standingPlayer uuid.UUID
	standingCalls  int
	standingStart  int
}

func (f *fakeRanks) ListRanks(_ context.Context, player uuid.UUID) ([]store.Rank, error) {
	f.player = player
	if f.err != nil {
		return nil, f.err
	}
	out := make([]store.Rank, 0, len(f.rows))
	for _, r := range f.rows {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeRanks) PlayerRanks(ctx context.Context, player uuid.UUID) ([]store.Rank, error) {
	if f.noProfile {
		return nil, store.ErrRankPlayerNotFound
	}
	return f.ListRanks(ctx, player)
}

func (f *fakeRanks) GetRank(_ context.Context, player uuid.UUID, ruleType string) (store.Rank, error) {
	f.player = player
	if f.err != nil {
		return store.Rank{}, f.err
	}
	r, ok := f.rows[ruleType]
	if !ok {
		return store.Rank{}, store.ErrRankNotFound
	}
	return r, nil
}

func (f *fakeRanks) AwardRankPoints(_ context.Context, in store.RankAward, table rank.Table) (store.RankAwardResult, error) {
	f.awarded = append(f.awarded, in)
	if f.err != nil {
		return store.RankAwardResult{}, f.err
	}
	r := store.Rank{PlayerID: in.PlayerID, RuleType: in.RuleType, Points: in.Delta, Tier: table.TierFor(in.Delta)}
	f.rows[in.RuleType] = r
	return store.RankAwardResult{Rank: r, Applied: f.applied}, nil
}

func (f *fakeRanks) RankBoard(_ context.Context, q store.RankBoardQuery) ([]store.RankBoardEntry, error) {
	f.boardCalls++
	f.boardQuery = q
	if f.err != nil {
		return nil, f.err
	}
	return f.board, nil
}

func (f *fakeRanks) RankStanding(_ context.Context, player uuid.UUID, ruleType string, namedOnly bool, start int) (store.RankStanding, error) {
	f.standingCalls++
	f.standingPlayer = player
	f.standingStart = start
	if f.err != nil {
		return store.RankStanding{}, f.err
	}
	if f.standingErr != nil {
		return store.RankStanding{}, f.standingErr
	}
	return f.standing, nil
}

var rankPlayer = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789b0")

// doRank calls a handler with the player's identity in the request, the way the guard above
// it would leave it, and returns the recorder.
func doRank(t *testing.T, h *Handlers, method, path, pathValue, body string) *httptest.ResponseRecorder {
	t.Helper()
	if _, target, ok := strings.Cut(path, " "); ok {
		path = target
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: rankPlayer.String()}))
	if pathValue != "" {
		req.SetPathValue("rule_type", pathValue)
	}
	rec := httptest.NewRecorder()
	switch {
	case method == http.MethodGet && pathValue == "":
		h.getRank(rec, req)
	case method == http.MethodGet:
		h.getOneRank(rec, req)
	default:
		h.AwardRankPoints(rec, req)
	}
	return rec
}

func decodeRanks(t *testing.T, rec *httptest.ResponseRecorder) rankList {
	t.Helper()
	var out rankList
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// TestRankReadShowsEveryRuleType is the player's read: one entry per rule type the policy
// names, zero points in the lowest tier and a null updated_at for one they have never been
// awarded in, and their points and derived tier for one they have.
func TestRankReadShowsEveryRuleType(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	f := &fakeRanks{rows: map[string]store.Rank{
		"ranked": {PlayerID: rankPlayer, RuleType: "ranked", Points: 150, Tier: "gold", UpdatedAt: at},
	}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodGet, PlayerPrefix+"/rank", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rank = %d %s, want 200", rec.Code, rec.Body.String())
	}
	out := decodeRanks(t, rec)

	if len(out.Ranks) != 2 {
		t.Fatalf("GET /rank returned %d rule types, want the policy's 2: %+v", len(out.Ranks), out.Ranks)
	}
	ranked, casual := out.Ranks[0], out.Ranks[1]
	if ranked.RuleType != "ranked" || ranked.Points != 150 || ranked.Tier != "silver" {
		// silver, not the row's stored gold: the answer is the ladder in force, so a
		// published change re-tiers a player on their next read.
		t.Errorf("ranked = %+v, want 150 points and the ladder's silver", ranked)
	}
	if ranked.UpdatedAt == nil || !ranked.UpdatedAt.Equal(at) {
		t.Errorf("ranked.updated_at = %v, want %s", ranked.UpdatedAt, at)
	}
	if casual.RuleType != "casual" || casual.Points != 0 || casual.Tier != "bronze" || casual.UpdatedAt != nil {
		t.Errorf("casual = %+v, want 0 points, bronze, no updated_at", casual)
	}
	if f.player != rankPlayer {
		t.Errorf("the handler read %s, want the token's subject %s", f.player, rankPlayer)
	}
}

// TestRankReadKeepsARuleTypeThePolicyDropped: the points are the player's. A ladder that no
// longer names their rule type lists it after the policy's own rather than hiding it.
func TestRankReadKeepsARuleTypeThePolicyDropped(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	f := &fakeRanks{rows: map[string]store.Rank{
		"legacy": {PlayerID: rankPlayer, RuleType: "legacy", Points: 40, Tier: "bronze", UpdatedAt: at},
	}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	out := decodeRanks(t, doRank(t, h, http.MethodGet, PlayerPrefix+"/rank", "", ""))
	if len(out.Ranks) != 3 {
		t.Fatalf("%d rule types, want the policy's 2 plus legacy: %+v", len(out.Ranks), out.Ranks)
	}
	last := out.Ranks[2]
	if last.RuleType != "legacy" || last.Points != 40 || last.Tier != "bronze" {
		t.Errorf("the dropped rule type reads %+v, want legacy at 40 points", last)
	}
}

// TestRankOneRuleTypeReadsZeroWithoutARow is the "no row is not an error" rule for a single
// read: a player who has never played reads zero points in the lowest tier, with no
// updated_at to claim an award that did not happen.
func TestRankOneRuleTypeReadsZeroWithoutARow(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodGet, PlayerPrefix+"/rank/ranked", "ranked", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rank/ranked = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var view rankView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.RuleType != "ranked" || view.Points != 0 || view.Tier != "bronze" || view.UpdatedAt != nil {
		t.Errorf("view = %+v, want ranked at 0/bronze with no updated_at", view)
	}
}

// TestRankUnknownRuleTypeIsRefused: a rule type the policy does not name is not a battle
// this game ranks, and a read of it is a 404 rather than a made-up zero.
func TestRankUnknownRuleTypeIsRefused(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodGet, PlayerPrefix+"/rank/hardcore", "hardcore", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /rank/hardcore = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "unknown_rule_type") {
		t.Errorf("body = %s, want the unknown_rule_type code", rec.Body.String())
	}
}

// TestRankAwardRejectsAMalformedBody: every field the writer needs is checked before the
// store is touched, because a 400 tells the caller not to retry and must leave nothing
// behind.
func TestRankAwardRejectsAMalformedBody(t *testing.T) {
	tests := []struct {
		name string
		body string
		code string
	}{
		{"player id is not a uuid", `{"player_id":"nope","rule_type":"ranked","delta":5,"key":"m1"}`, "invalid_player_id"},
		{"no key", `{"player_id":"` + rankPlayer.String() + `","rule_type":"ranked","delta":5,"key":"  "}`, "missing_key"},
		{"key too long", `{"player_id":"` + rankPlayer.String() + `","rule_type":"ranked","delta":5,"key":"` + strings.Repeat("k", 201) + `"}`, "invalid_key"},
		{"delta out of range", `{"player_id":"` + rankPlayer.String() + `","rule_type":"ranked","delta":1000001,"key":"m1"}`, "invalid_delta"},
		{"unknown rule type", `{"player_id":"` + rankPlayer.String() + `","rule_type":"hardcore","delta":5,"key":"m1"}`, "unknown_rule_type"},
		{"unknown field", `{"player_id":"` + rankPlayer.String() + `","rule_type":"ranked","delta":5,"key":"m1","tier":"gold"}`, "invalid_body"},
		{"not json", `[`, "invalid_body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{rows: map[string]store.Rank{}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

			rec := doRank(t, h, http.MethodPost, RankAwardPattern, "", tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.code) {
				t.Errorf("body = %s, want the %s code", rec.Body.String(), tt.code)
			}
			if len(f.awarded) != 0 {
				t.Errorf("%d awards reached the store from a refused body, want 0", len(f.awarded))
			}
		})
	}
}

// TestRankAwardAppliesAndAnswersTheRow is the write's success path: the body's player, rule
// type, delta and key reach the store exactly as sent, and the answer carries the row and
// whether this call changed it.
func TestRankAwardAppliesAndAnswersTheRow(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}, applied: true}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodPost, RankAwardPattern, "",
		`{"player_id":"`+rankPlayer.String()+`","rule_type":"ranked","delta":120,"key":"match-9"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("award = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if len(f.awarded) != 1 || f.awarded[0] != (store.RankAward{
		PlayerID: rankPlayer, RuleType: "ranked", Delta: 120, Key: "match-9",
	}) {
		t.Fatalf("the store saw %+v", f.awarded)
	}

	var out rankAwardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Points != 120 || out.Tier != "silver" || !out.Applied {
		t.Errorf("response = %+v, want 120/silver applied", out)
	}
}

// TestRankAwardReplayIsASuccess: a retried key is not an error. It answers 200 with the row
// and applied false, so a caller retrying a roster learns the award is in force and did not
// count twice.
func TestRankAwardReplayIsASuccess(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}, applied: false}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodPost, RankAwardPattern, "",
		`{"player_id":"`+rankPlayer.String()+`","rule_type":"ranked","delta":120,"key":"match-9"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("replayed award = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var out rankAwardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Applied {
		t.Error("the replayed award reported applied true")
	}
}

// TestRankAwardUnknownPlayerIsRefused: a player with no profile is the caller's mistake, so
// it is a 404 the caller must not retry, not a 500 that a retry loop would spin on.
func TestRankAwardUnknownPlayerIsRefused(t *testing.T) {
	f := &fakeRanks{rows: map[string]store.Rank{}, err: store.ErrRankPlayerNotFound}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doRank(t, h, http.MethodPost, RankAwardPattern, "",
		`{"player_id":"`+rankPlayer.String()+`","rule_type":"ranked","delta":120,"key":"match-9"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("award to an unknown player = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "player_not_found") {
		t.Errorf("body = %s, want player_not_found", rec.Body.String())
	}
}
