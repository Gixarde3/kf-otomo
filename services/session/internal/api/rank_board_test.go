package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/rank"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// boardPlayer is a second player on the board, distinct from the caller.
var boardPlayer = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789c1")

// doBoard calls the player route with the player's identity in the request, the way the
// guard above it would leave it, and returns the recorder. path may carry the "GET " prefix
// handlers use, which is dropped.
func doBoard(t *testing.T, h *Handlers, path string) *httptest.ResponseRecorder {
	t.Helper()
	if _, target, ok := strings.Cut(path, " "); ok {
		path = target
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: rankPlayer.String()}))
	rec := httptest.NewRecorder()
	h.getRankBoard(rec, req)
	return rec
}

// doInternalBoard calls the internal route, which has no caller identity: a service key names
// a service, not a player.
func doInternalBoard(t *testing.T, h *Handlers, path string) *httptest.ResponseRecorder {
	t.Helper()
	if _, target, ok := strings.Cut(path, " "); ok {
		path = target
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.RankBoard(rec, req)
	return rec
}

func decodeBoard(t *testing.T, rec *httptest.ResponseRecorder) rankBoardBody {
	t.Helper()
	var out rankBoardBody
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

// TestRankBoardReadsThePageAndFindsTheCallerOnIt: the page the store answers is rendered with
// the ladder's tier and the caller's own line comes from it — position is the page's offset
// plus the row — so a caller on the page costs no second read of the store.
func TestRankBoardReadsThePageAndFindsTheCallerOnIt(t *testing.T) {
	f := &fakeRanks{board: []store.RankBoardEntry{
		{PlayerID: boardPlayer, Points: 320, DisplayName: "Tanuki", Discriminator: 4417},
		{PlayerID: rankPlayer, Points: 150, DisplayName: "Kitsune", Discriminator: 12},
	}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked&limit=2&offset=20")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rank/board = %d %s, want 200", rec.Code, rec.Body.String())
	}
	out := decodeBoard(t, rec)

	if len(out.Rows) != 2 {
		t.Fatalf("%d rows, want 2: %+v", len(out.Rows), out.Rows)
	}
	if out.Rows[0].PlayerID != boardPlayer.String() || out.Rows[0].Points != 320 || out.Rows[0].Tier != "silver" {
		t.Errorf("first row = %+v, want the store's 320-point player in silver", out.Rows[0])
	}
	if out.Rows[0].DisplayName != "Tanuki" || out.Rows[0].Discriminator != 4417 {
		t.Errorf("first row = %+v, want the name and discriminator the store answered", out.Rows[0])
	}
	if out.RuleType != "ranked" || out.Limit != 2 || out.Offset != 20 || !out.NamedOnly {
		t.Errorf("the page states %+v, want ranked, limit 2, offset 20, named_only true", out)
	}
	if out.You == nil {
		t.Fatal("the player route answered no caller line")
	}
	if out.You.Position != 22 || out.You.Points != 150 || out.You.Tier != "silver" {
		t.Errorf("you = %+v, want position 22 (offset 20 + the second row) on 150 points in silver", *out.You)
	}
	if f.standingCalls != 0 {
		t.Errorf("%d standings were read for a caller who was on the page, want 0", f.standingCalls)
	}
}

// TestRankBoardFindsTheCallerOutsideThePage is the case the screen depends on: the page is
// somebody else's, and the caller's own line and position still come back. The position is
// the store's count of the rows ahead, not the page's offset.
func TestRankBoardFindsTheCallerOutsideThePage(t *testing.T) {
	f := &fakeRanks{
		board: []store.RankBoardEntry{
			{PlayerID: boardPlayer, Points: 320, DisplayName: "Tanuki", Discriminator: 4417},
		},
		standing: store.RankStanding{Points: 90, Position: 7},
	}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	out := decodeBoard(t, doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked&limit=1"))
	if out.You == nil {
		t.Fatal("the player route answered no caller line")
	}
	if out.You.Position != 7 || out.You.Points != 90 || out.You.Tier != "bronze" {
		t.Errorf("you = %+v, want position 7 on 90 points in bronze", *out.You)
	}
	if f.standingCalls != 1 || f.standingPlayer != rankPlayer {
		t.Errorf("the store was asked for %d standings (last for %s), want 1 for the caller %s",
			f.standingCalls, f.standingPlayer, rankPlayer)
	}
	if len(out.Rows) != 1 || out.Rows[0].PlayerID != boardPlayer.String() {
		t.Errorf("rows = %+v, want the page unchanged", out.Rows)
	}
}

// TestRankBoardUnlistedCallerHasNoPosition: a caller the board does not carry — unnamed while
// named players are listed, or with no profile — is not an error. The screen has to render
// them unhighlighted, so the answer says position 0 and stops claiming a place, rather than
// failing the whole page for everyone looking at it.
func TestRankBoardUnlistedCallerHasNoPosition(t *testing.T) {
	f := &fakeRanks{
		board:       []store.RankBoardEntry{{PlayerID: boardPlayer, Points: 320, DisplayName: "Tanuki", Discriminator: 4417}},
		standingErr: store.ErrRankBoardNotListed,
	}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked")
	if rec.Code != http.StatusOK {
		t.Fatalf("a caller who is not on the board answered %d %s, want 200", rec.Code, rec.Body.String())
	}
	out := decodeBoard(t, rec)
	if out.You == nil || out.You.Position != 0 {
		t.Fatalf("you = %+v, want a zero position", out.You)
	}
	if out.You.Points != 0 || out.You.Tier != "bronze" {
		t.Errorf("you = %+v, want 0 points in the lowest tier", *out.You)
	}
	if len(out.Rows) != 1 {
		t.Errorf("rows = %+v, want the board itself still answered", out.Rows)
	}
}

// TestRankBoardRefusesAnUnknownRuleType: the board is one battle rule type's players, and a
// rule type the policy does not name is the same refusal the award path gives — 400
// unknown_rule_type — on both planes, before the store is touched.
func TestRankBoardRefusesAnUnknownRuleType(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(*testing.T, *Handlers, string) *httptest.ResponseRecorder
		path string
	}{
		{"player route", doBoard, PlayerPrefix + "/rank/board?rule_type=hardcore"},
		{"internal route", doInternalBoard, RankBoardPattern + "?rule_type=hardcore"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{board: []store.RankBoardEntry{}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

			rec := tt.call(t, h, tt.path)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "unknown_rule_type") {
				t.Errorf("body = %s, want the unknown_rule_type code the award path uses", rec.Body.String())
			}
			if f.boardCalls != 0 {
				t.Errorf("%d board reads for a refused rule type, want 0", f.boardCalls)
			}
		})
	}
}

// TestRankBoardNamedOnlyDefaultsByPlane pins the one difference between the two routes: the
// player's ranking screen lists players who have chosen a name, and a service lists
// everyone unless it asks otherwise. The parameter overrides either default.
func TestRankBoardNamedOnlyDefaultsByPlane(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(*testing.T, *Handlers, string) *httptest.ResponseRecorder
		path string
		want bool
	}{
		{"player route default", doBoard, PlayerPrefix + "/rank/board?rule_type=ranked", true},
		{"player route opt-in", doBoard, PlayerPrefix + "/rank/board?rule_type=ranked&named_only=false", false},
		{"player route explicit", doBoard, PlayerPrefix + "/rank/board?rule_type=ranked&named_only=true", true},
		{"internal route default", doInternalBoard, RankBoardPattern + "?rule_type=ranked", false},
		{"internal route opt-in", doInternalBoard, RankBoardPattern + "?rule_type=ranked&named_only=true", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{board: []store.RankBoardEntry{}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

			if rec := tt.call(t, h, tt.path); rec.Code != http.StatusOK {
				t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if f.boardQuery.NamedOnly != tt.want {
				t.Errorf("the store was asked for named_only=%v, want %v", f.boardQuery.NamedOnly, tt.want)
			}
		})
	}
}

// TestRankBoardChecksAndClampsPaging: limit is clamped to the largest page rather than
// refused, because every caller that asks for more wants the largest page; a limit of zero, a
// negative offset and a named_only that is neither true nor false are caller mistakes and are
// refused before the store is read. A missing rule_type is refused too — a board is per rule
// type, and there is no sensible one to default to.
func TestRankBoardChecksAndClampsPaging(t *testing.T) {
	t.Run("a limit above the maximum is clamped", func(t *testing.T) {
		f := &fakeRanks{board: []store.RankBoardEntry{}}
		h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

		rec := doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked&limit=100000")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if f.boardQuery.Limit != maxBoardLimit {
			t.Errorf("the store was asked for limit %d, want it clamped to %d", f.boardQuery.Limit, maxBoardLimit)
		}
		if got := decodeBoard(t, rec).Limit; got != maxBoardLimit {
			t.Errorf("the answer states limit %d, want %d: the page says what it served", got, maxBoardLimit)
		}
	})

	for _, tt := range []struct {
		name  string
		query string
		code  string
	}{
		{"no rule type", "", "validation_failed"},
		{"blank rule type", "?rule_type=%20", "validation_failed"},
		{"zero limit", "?rule_type=ranked&limit=0", "validation_failed"},
		{"unparsable limit", "?rule_type=ranked&limit=lots", "validation_failed"},
		{"negative offset", "?rule_type=ranked&offset=-1", "validation_failed"},
		{"unparsable offset", "?rule_type=ranked&offset=next", "validation_failed"},
		{"unparsable named_only", "?rule_type=ranked&named_only=maybe", "validation_failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{board: []store.RankBoardEntry{}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

			rec := doBoard(t, h, PlayerPrefix+"/rank/board"+tt.query)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s, want 400", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.code) {
				t.Errorf("body = %s, want the %s code", rec.Body.String(), tt.code)
			}
			if f.boardCalls != 0 {
				t.Errorf("%d board reads for a refused query, want 0", f.boardCalls)
			}
		})
	}
}

// TestRankBoardFailsClosedWithoutAStore: an unwired store is a 500 on the board's routes, the
// way it is on every other rank route, rather than an empty board that reads as "nobody is
// ranked".
func TestRankBoardFailsClosedWithoutAStore(t *testing.T) {
	h := &Handlers{RankRules: rank.Static{T: handlerTable(t)}}

	if rec := doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked"); rec.Code != http.StatusInternalServerError {
		t.Errorf("the player board with no store = %d, want 500", rec.Code)
	}
	if rec := doInternalBoard(t, h, RankBoardPattern+"?rule_type=ranked"); rec.Code != http.StatusInternalServerError {
		t.Errorf("the internal board with no store = %d, want 500", rec.Code)
	}
}

// TestRankBoardRowsCarryPosition: every row has its 1-based position, offset+i+1 on the full
// board, on both routes.
func TestRankBoardRowsCarryPosition(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(*testing.T, *Handlers, string) *httptest.ResponseRecorder
		path string
	}{
		{"player route", doBoard, PlayerPrefix + "/rank/board?rule_type=ranked&offset=20&limit=2"},
		{"internal route", doInternalBoard, RankBoardPattern + "?rule_type=ranked&offset=20&limit=2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{board: []store.RankBoardEntry{
				{PlayerID: boardPlayer, Points: 320, DisplayName: "Tanuki", Discriminator: 4417},
				{PlayerID: rankPlayer, Points: 150, DisplayName: "Kitsune", Discriminator: 12},
			}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}
			rec := tt.call(t, h, tt.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d %s", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), `"position":21`) || !strings.Contains(rec.Body.String(), `"scope":"all"`) {
				t.Errorf("body = %s, want position 21 and scope all", rec.Body)
			}
			out := decodeBoard(t, rec)
			if out.Rows[0].Position != 21 || out.Rows[1].Position != 22 || out.Scope != "all" {
				t.Errorf("rows = %+v scope %q, want positions 21, 22", out.Rows, out.Scope)
			}
			if f.boardQuery.Following {
				t.Error("the default scope asked the store for the following board")
			}
		})
	}
}

// TestRankBoardScopeFollowing: the store is asked for the caller's follows, row positions are
// the store's global ones (not the page index), and `you` is still the caller's full-ladder
// standing even though the caller is not among the followed rows.
func TestRankBoardScopeFollowing(t *testing.T) {
	f := &fakeRanks{
		board:    []store.RankBoardEntry{{PlayerID: boardPlayer, Points: 320, DisplayName: "Tanuki", Discriminator: 4417, Position: 37}},
		standing: store.RankStanding{Points: 90, Position: 112},
	}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}

	rec := doBoard(t, h, PlayerPrefix+"/rank/board?rule_type=ranked&scope=following&limit=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	out := decodeBoard(t, rec)
	if out.Scope != "following" || len(out.Rows) != 1 || out.Rows[0].Position != 37 {
		t.Errorf("body = %+v, want scope following and the row at global position 37", out)
	}
	if !f.boardQuery.Following || f.boardQuery.Viewer != rankPlayer {
		t.Errorf("store query = %+v, want following as the caller", f.boardQuery)
	}
	if out.You == nil || out.You.Position != 112 || out.You.Points != 90 {
		t.Errorf("you = %+v, want the caller's full-ladder standing 112 on 90", out.You)
	}
}

// TestRankBoardScopeValidation: a bad scope is 400 on both planes, and scope=following is
// refused on the internal route without touching the store.
func TestRankBoardScopeValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(*testing.T, *Handlers, string) *httptest.ResponseRecorder
		path string
	}{
		{"player bad scope", doBoard, PlayerPrefix + "/rank/board?rule_type=ranked&scope=friends"},
		{"internal bad scope", doInternalBoard, RankBoardPattern + "?rule_type=ranked&scope=friends"},
		{"internal following", doInternalBoard, RankBoardPattern + "?rule_type=ranked&scope=following"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRanks{board: []store.RankBoardEntry{}}
			h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}
			rec := tt.call(t, h, tt.path)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "validation_failed") {
				t.Errorf("status = %d %s, want 400 validation_failed", rec.Code, rec.Body)
			}
			if f.boardCalls != 0 {
				t.Errorf("%d store reads for a refused scope", f.boardCalls)
			}
		})
	}
	// scope=all is explicit-OK on the internal route.
	f := &fakeRanks{board: []store.RankBoardEntry{}}
	h := &Handlers{Ranks: f, RankRules: rank.Static{T: handlerTable(t)}}
	if rec := doInternalBoard(t, h, RankBoardPattern+"?rule_type=ranked&scope=all"); rec.Code != http.StatusOK {
		t.Errorf("internal scope=all = %d %s", rec.Code, rec.Body)
	}
}
