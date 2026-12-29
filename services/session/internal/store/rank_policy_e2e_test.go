package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// These tests wire the real rank handlers to the real store, against Postgres, because the
// policy is spread over both: the handler resolves an outcome and reads no row as the start,
// the store clamps and orders. A fake store would agree with whatever the handler assumed.
// They live in the external test package because api imports store.

const e2eDoc = `{
  "rule_types": ["ranked", "casual"],
  "start_points": 200,
  "floor": 200,
  "ceiling": 7500,
  "outcomes": {"win": 50, "loss": -20, "draw": 0},
  "rules": {"casual": {"start_points": 0, "floor": 0, "ceiling": 100, "outcomes": {"win": 10}}},
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 300}
  ]
}`

type e2e struct {
	t      *testing.T
	db     *store.DB
	h      *api.Handlers
	mux    *http.ServeMux
	caller uuid.UUID
}

func newE2E(t *testing.T) *e2e {
	t.Helper()
	db := store.TestDB(t)
	table, err := rank.Parse([]byte(e2eDoc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	h := &api.Handlers{Ranks: db, RankRules: rank.Static{T: table}}

	e := &e2e{t: t, db: db, h: h, mux: http.NewServeMux()}
	for _, path := range []string{"/rank", "/rank/{rule_type}", "/rank/board"} {
		rt := api.Route{Method: http.MethodGet, Path: api.PlayerPrefix + path}
		e.mux.Handle(rt.Pattern(), h.For(rt))
	}
	e.caller = e.player(true)
	return e
}

// player makes a profile that is cleaned up with the test, with its rank rows.
func (e *e2e) player(named bool) uuid.UUID {
	e.t.Helper()
	id := store.NewPlayer(e.t, e.db, "e2e-"+uuid.NewV7().String())
	if named {
		if _, err := e.db.Pool.Exec(e.t.Context(),
			"update player_profile set name_changed_at = now() where player_id = $1", id.String()); err != nil {
			e.t.Fatal(err)
		}
	}
	e.t.Cleanup(func() {
		_, _ = e.db.Pool.Exec(context.Background(), "delete from player_rank where player_id = $1", id.String())
		_, _ = e.db.Pool.Exec(context.Background(), "delete from player_rank_award where player_id = $1", id.String())
	})
	return id
}

// get calls a player route as the caller.
func (e *e2e) get(path string) (int, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, api.PlayerPrefix+path, nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: e.caller.String()}))
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// award posts to the internal award route.
func (e *e2e) award(body string) (int, map[string]any) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/internal/session/rank/awards", strings.NewReader(body))
	rec := httptest.NewRecorder()
	e.h.AwardRankPoints(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		e.t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	// Lift an error's code up beside the success fields so the cases read one shape.
	if detail, ok := out["error"].(map[string]any); ok {
		out["code"] = detail["code"]
	}
	return rec.Code, out
}

func (e *e2e) internalGet(handler func(http.ResponseWriter, *http.Request), target string, pathValue string) (int, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if pathValue != "" {
		req.SetPathValue("player_id", pathValue)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func awardBody(player uuid.UUID, ruleType, field, key string) string {
	return `{"player_id":"` + player.String() + `","rule_type":"` + ruleType + `",` + field + `,"key":"` + key + `"}`
}

// TestEveryReadPathReportsTheStartForNoRow: a player nobody has awarded reads as
// start_points on every read, and in the tier those points fall in.
func TestEveryReadPathReportsTheStartForNoRow(t *testing.T) {
	e := newE2E(t)

	// GET /rank: ranked starts at 200, casual at 0, both with a null updated_at.
	code, body := e.get("/rank")
	if code != http.StatusOK {
		t.Fatalf("GET /rank = %d %s", code, body)
	}
	var list struct {
		Ranks []struct {
			RuleType  string  `json:"rule_type"`
			Points    int     `json:"points"`
			Tier      string  `json:"tier"`
			UpdatedAt *string `json:"updated_at"`
		} `json:"ranks"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Ranks) != 2 || list.Ranks[0].RuleType != "ranked" || list.Ranks[0].Points != 200 || list.Ranks[0].Tier != "bronze" ||
		list.Ranks[1].RuleType != "casual" || list.Ranks[1].Points != 0 || list.Ranks[0].UpdatedAt != nil || list.Ranks[1].UpdatedAt != nil {
		t.Errorf("GET /rank = %s, want ranked at 200 and casual at 0, no updated_at", body)
	}

	// GET /rank/{rule_type}.
	code, body = e.get("/rank/ranked")
	var one struct {
		Points int    `json:"points"`
		Tier   string `json:"tier"`
	}
	if err := json.Unmarshal(body, &one); err != nil || code != http.StatusOK || one.Points != 200 || one.Tier != "bronze" {
		t.Errorf("GET /rank/ranked = %d %s, want 200 points in bronze", code, body)
	}

	// The internal per-player read.
	code, body = e.internalGet(e.h.RankPlayer, "/internal/session/rank/players/"+e.caller.String(), e.caller.String())
	var internal struct {
		Ranks []struct {
			RuleType string `json:"rule_type"`
			Points   int    `json:"points"`
		} `json:"ranks"`
	}
	if err := json.Unmarshal(body, &internal); err != nil || code != http.StatusOK || len(internal.Ranks) != 2 ||
		internal.Ranks[0].Points != 200 || internal.Ranks[1].Points != 0 {
		t.Errorf("internal player read = %d %s, want ranked 200 and casual 0", code, body)
	}

	// RankStanding, directly: a start of 200 for a named player with no row.
	standing, err := e.db.RankStanding(t.Context(), e.caller, "ranked", true, 200)
	if err != nil || standing.Points != 200 {
		t.Errorf("RankStanding = %+v, %v, want 200 points", standing, err)
	}
}

type boardOut struct {
	Rows []struct {
		PlayerID string `json:"player_id"`
		Points   int    `json:"points"`
		Tier     string `json:"tier"`
		Position int    `json:"position"`
	} `json:"rows"`
	You struct {
		Position int    `json:"position"`
		Points   int    `json:"points"`
		Tier     string `json:"tier"`
	} `json:"you"`
}

// boardPageSize is the largest page the board route serves (maxBoardLimit in internal/api).
const boardPageSize = 200

// locate finds the caller on the ranked board by paging from the top until they appear, the
// way a client with no idea how long the board is has to, and returns their row, the `you`
// the same board reports, and the 0-based index the row was found at. The board lists every
// named player with no row at the start, and player profiles outlive the tests that make
// them, so the board's length is whatever this database has accumulated: a test that reads
// one fixed-size page, or any page chosen in advance, reads the caller only while the
// database is young. A profile created by a test running in another package between the two
// reads can move the caller by one, so the pair is read again until they agree.
func (e *e2e) locate(rule string) (row struct {
	PlayerID string `json:"player_id"`
	Points   int    `json:"points"`
	Tier     string `json:"tier"`
	Position int    `json:"position"`
}, you boardOut, at int) {
	e.t.Helper()
	for attempt := 0; attempt < 5; attempt++ {
		at = -1
		for offset := 0; at < 0; offset += boardPageSize {
			code, body := e.get(fmt.Sprintf("/rank/board?rule_type=%s&limit=%d&offset=%d", rule, boardPageSize, offset))
			var page boardOut
			if err := json.Unmarshal(body, &page); err != nil || code != http.StatusOK {
				e.t.Fatalf("board = %d %s", code, body)
			}
			for i, r := range page.Rows {
				if r.PlayerID == e.caller.String() {
					row, at, you = r, offset+i, page
				}
			}
			if len(page.Rows) < boardPageSize {
				break
			}
		}
		if at < 0 {
			e.t.Fatalf("the caller is not on the %s board, which a named player always is", rule)
		}
		if row.Position == at+1 && you.You.Position == at+1 {
			return row, you, at
		}
	}
	e.t.Fatalf("the caller's row says position %d, `you` says %d, found at index %d, and they did not settle", row.Position, you.You.Position, at)
	return
}

// TestBoardReportsTheStartForNoRowAndYou: on the board the player with no row is listed at
// the start, and `you` is the start whether the caller is on the page, off it, or not listed
// at all.
//
// It does not assume where on the board anyone is. Rows and profiles left in the shared
// database by other tests or an earlier run all sit on this board, so the caller is looked
// for page by page and the assertions are about the caller's row, its position, and its
// order against the one player who must be above it.
func TestBoardReportsTheStartForNoRowAndYou(t *testing.T) {
	e := newE2E(t)

	// Another player above the start, one below it (a loss cannot take a player below the
	// floor, which is the start here; casual has its own), so ranked has above + at-start.
	above := e.player(true)
	if code, out := e.award(awardBody(above, "ranked", `"outcome":"win"`, "e2e-above")); code != http.StatusOK || out["points"] != float64(250) {
		t.Fatalf("award win = %d %v, want 250", code, out)
	}

	row, whole, at := e.locate("ranked")
	if row.Points != 200 || row.Tier != "bronze" {
		t.Errorf("caller's row = %+v, want the start, 200, in bronze", row)
	}
	if whole.You.Points != 200 || whole.You.Tier != "bronze" || whole.You.Position != at+1 {
		t.Errorf("you = %+v, want 200 in bronze at %d", whole.You, at+1)
	}

	// The player with 250 is on the board and ahead of the caller.
	caller := e.caller
	e.caller = above
	aboveRow, _, aboveAt := e.locate("ranked")
	e.caller = caller
	if aboveRow.Points != 250 {
		t.Errorf("awarded player's row = %+v, want 250", aboveRow)
	}
	if aboveAt >= at {
		t.Errorf("the player on 250 is at index %d, not above the caller at %d", aboveAt, at)
	}

	// Off the page: limit 1 shows only the top row, which is not the caller (the player on
	// 250 outranks them), so `you` comes from RankStanding.
	code, body := e.get("/rank/board?rule_type=ranked&limit=1")
	var small boardOut
	if err := json.Unmarshal(body, &small); err != nil || code != http.StatusOK {
		t.Fatalf("board = %d %s", code, body)
	}
	if len(small.Rows) != 1 || small.Rows[0].PlayerID == e.caller.String() {
		t.Fatalf("the top row = %+v, want one row that is not the caller", small.Rows)
	}
	if small.You.Points != 200 || small.You.Tier != "bronze" || small.You.Position < 2 {
		t.Errorf("off-page you = %+v, want 200 in bronze below the top row", small.You)
	}

	// Not listed: an unnamed caller on the named board still reads the start, position 0.
	e.caller = e.player(false)
	_, body = e.get("/rank/board?rule_type=ranked&limit=1")
	var unlisted boardOut
	if err := json.Unmarshal(body, &unlisted); err != nil {
		t.Fatal(err)
	}
	if unlisted.You.Position != 0 || unlisted.You.Points != 200 || unlisted.You.Tier != "bronze" {
		t.Errorf("unlisted you = %+v, want position 0 and the start, 200, in bronze", unlisted.You)
	}

	// A rule type with its own start reads its own: casual starts at 0.
	_, body = e.get("/rank/board?rule_type=casual&limit=1&named_only=false")
	var casual boardOut
	if err := json.Unmarshal(body, &casual); err != nil {
		t.Fatal(err)
	}
	if casual.You.Points != 0 || casual.You.Position == 0 {
		t.Errorf("casual you = %+v, want 0 points and a position", casual.You)
	}
}

// TestAwardByOutcome: an outcome is resolved by the policy, applied from the start, clamped
// and echoed; the response is otherwise the row, and a replay is not applied twice.
func TestAwardByOutcome(t *testing.T) {
	e := newE2E(t)
	player := e.player(true)

	code, out := e.award(awardBody(player, "ranked", `"outcome":"win"`, "o-1"))
	if code != http.StatusOK || out["points"] != float64(250) || out["tier"] != "bronze" || out["applied"] != true || out["outcome"] != "win" {
		t.Fatalf("first win = %d %v, want 250 points, bronze, applied, outcome echoed", code, out)
	}
	if _, out = e.award(awardBody(player, "ranked", `"outcome":"win"`, "o-2")); out["points"] != float64(300) || out["tier"] != "silver" {
		t.Errorf("second win = %v, want 300 in silver", out)
	}
	if _, out = e.award(awardBody(player, "ranked", `"outcome":"win"`, "o-1")); out["applied"] != false || out["points"] != float64(300) {
		t.Errorf("replayed win = %v, want not applied, 300", out)
	}
	if _, out = e.award(awardBody(player, "ranked", `"outcome":"draw"`, "o-3")); out["points"] != float64(300) || out["outcome"] != "draw" {
		t.Errorf("draw = %v, want 300 unchanged and echoed", out)
	}

	// The floor is 200: losses cannot take the player below it.
	var last map[string]any
	for i := 0; i < 8; i++ {
		_, last = e.award(awardBody(player, "ranked", `"outcome":"loss"`, "o-loss-"+string(rune('a'+i))))
	}
	if last["points"] != float64(200) {
		t.Errorf("after eight losses = %v, want held at the floor, 200", last)
	}

	// The ceiling: a huge delta lands on 7500; no outcome echo for a delta award.
	if code, out = e.award(awardBody(player, "ranked", `"delta":900000`, "o-big")); code != http.StatusOK || out["points"] != float64(7500) {
		t.Errorf("delta 900000 = %d %v, want clamped to 7500", code, out)
	}
	if _, has := out["outcome"]; has {
		t.Errorf("a delta award echoed an outcome: %v", out)
	}

	// casual overrides everything: it starts at 0, tops out at 100, and its win is 10.
	for i := 0; i < 12; i++ {
		_, last = e.award(awardBody(player, "casual", `"outcome":"win"`, "o-c-"+string(rune('a'+i))))
	}
	if last["points"] != float64(100) {
		t.Errorf("casual after twelve wins = %v, want its own ceiling, 100", last)
	}
	// casual does not inherit ranked's loss: the override replaced the outcomes.
	code, out = e.award(awardBody(player, "casual", `"outcome":"loss"`, "o-c-loss"))
	if code != http.StatusBadRequest || out["code"] != "unknown_outcome" {
		t.Errorf("casual loss = %d %v, want 400 unknown_outcome: the override replaced the map", code, out)
	}
}

func TestAwardRefusals(t *testing.T) {
	e := newE2E(t)
	player := e.player(true)
	for name, tc := range map[string]struct {
		body string
		code string
	}{
		"both":              {awardBody(player, "ranked", `"delta":5,"outcome":"win"`, "r-1"), "validation_failed"},
		"delta null":        {awardBody(player, "ranked", `"delta":null`, "r-2"), "validation_failed"},
		"neither, no field": {`{"player_id":"` + player.String() + `","rule_type":"ranked","key":"r-3"}`, "validation_failed"},
		"undeclared":        {awardBody(player, "ranked", `"outcome":"forfeit"`, "r-4"), "unknown_outcome"},
		"unknown rule type": {awardBody(player, "hardcore", `"outcome":"win"`, "r-5"), "unknown_rule_type"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := e.award(tc.body)
			if code != http.StatusBadRequest || out["code"] != tc.code {
				t.Errorf("= %d %v, want 400 %s", code, out, tc.code)
			}
		})
	}
	// None of the refusals left a row.
	if _, err := e.db.GetRank(t.Context(), player, "ranked"); err == nil {
		t.Error("a refused award wrote a rank row")
	}
}
