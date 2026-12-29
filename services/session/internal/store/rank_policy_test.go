package store

import (
	"slices"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
)

// policyType is the rule type these tests rank in. It is not "ranked" so that the rows other
// tests leave in a shared database cannot be on this board.
const policyType = "tuned"

// policyDoc tunes the rule type: players start at 200, can fall no lower than 100 and rise no
// higher than 1000. "tuned_b" overrides all four.
const policyDoc = `{
  "rule_types": ["tuned", "tuned_b"],
  "start_points": 200,
  "floor": 100,
  "ceiling": 1000,
  "outcomes": {"win": 50, "loss": -20},
  "rules": {"tuned_b": {"start_points": 0, "floor": 0, "ceiling": 40}},
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 250}
  ]
}`

func policyTable(t *testing.T) rank.Table {
	t.Helper()
	table, err := rank.Parse([]byte(policyDoc))
	if err != nil {
		t.Fatalf("parse the policy document: %v", err)
	}
	return *table
}

func award(t *testing.T, db *DB, table rank.Table, player uuid.UUID, ruleType string, delta int, key string) RankAwardResult {
	t.Helper()
	out, err := db.AwardRankPoints(t.Context(), RankAward{PlayerID: player, RuleType: ruleType, Delta: delta, Key: key}, table)
	if err != nil {
		t.Fatalf("award %d to %s in %s: %v", delta, player, ruleType, err)
	}
	return out
}

// TestFirstAwardStartsFromStartPoints: a player with no row holds start_points, so the first
// award adds to 200 and not to 0, and the stored row carries the tier of the result.
func TestFirstAwardStartsFromStartPoints(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	player := rankedPlayer(t, db)

	out := award(t, db, table, player, policyType, 30, "start-1")
	if !out.Applied || out.Rank.Points != 230 || out.Rank.Tier != "bronze" {
		t.Fatalf("first award +30 = %+v, want applied, 230 points, bronze", out)
	}
	out = award(t, db, table, player, policyType, 20, "start-2")
	if out.Rank.Points != 250 || out.Rank.Tier != "silver" {
		t.Errorf("second award +20 = %+v, want 250 points, silver", out.Rank)
	}
}

// TestAZeroFirstAwardWritesTheStart: a delta of 0 still creates the row, at the start.
func TestAZeroFirstAwardWritesTheStart(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	player := rankedPlayer(t, db)

	if out := award(t, db, table, player, policyType, 0, "zero-1"); out.Rank.Points != 200 {
		t.Errorf("first award of 0 = %d points, want the start, 200", out.Rank.Points)
	}
	stored, err := db.GetRank(t.Context(), player, policyType)
	if err != nil || stored.Points != 200 || stored.Tier != "bronze" {
		t.Errorf("stored row = %+v, %v, want 200 points in bronze", stored, err)
	}
}

// TestAwardsClampToFloorAndCeiling: the result is held inside [floor, ceiling], whichever
// way the delta would have taken it, and a replay of a clamped award changes nothing.
func TestAwardsClampToFloorAndCeiling(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	player := rankedPlayer(t, db)

	for i, step := range []struct {
		delta, want int
	}{
		{-500, 100},    // 200 - 500 would be -300: held at the floor, not at 0
		{-20, 100},     // already on the floor
		{50, 150},      // and it can leave it
		{99_999, 1000}, // held at the ceiling
		{50, 1000},     // already on the ceiling
		{-20, 980},
	} {
		out := award(t, db, table, player, policyType, step.delta, "clamp-"+string(rune('a'+i)))
		if out.Rank.Points != step.want {
			t.Fatalf("step %d: award %+d left %d points, want %d", i, step.delta, out.Rank.Points, step.want)
		}
	}

	replay := award(t, db, table, player, policyType, 99_999, "clamp-d")
	if replay.Applied || replay.Rank.Points != 980 {
		t.Errorf("replay of a clamped award = %+v, want not applied and the row as it stands, 980", replay)
	}
}

// TestAnOverrideAppliesPerRuleType: tuned_b starts at 0, floors at 0 and tops out at 40,
// while tuned keeps the top-level policy, for the same player.
func TestAnOverrideAppliesPerRuleType(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	player := rankedPlayer(t, db)

	if got := award(t, db, table, player, "tuned_b", 25, "ov-1").Rank.Points; got != 25 {
		t.Errorf("tuned_b first award +25 = %d, want 25: it starts at 0", got)
	}
	if got := award(t, db, table, player, "tuned_b", 25, "ov-2").Rank.Points; got != 40 {
		t.Errorf("tuned_b +25 more = %d, want 40: its ceiling", got)
	}
	if got := award(t, db, table, player, "tuned_b", -100, "ov-3").Rank.Points; got != 0 {
		t.Errorf("tuned_b -100 = %d, want 0: its floor", got)
	}
	if got := award(t, db, table, player, policyType, 25, "ov-4").Rank.Points; got != 225 {
		t.Errorf("tuned +25 = %d, want 225: the top-level start", got)
	}
}

// TestDefaultPolicyAwardsAsBefore: a table with no policy keys starts at 0, floors at 0 and
// has no ceiling.
func TestDefaultPolicyAwardsAsBefore(t *testing.T) {
	db := testDB(t)
	table := *rank.Defaults()
	player := rankedPlayer(t, db)

	if got := award(t, db, table, player, "ranked", -10, "def-1").Rank.Points; got != 0 {
		t.Errorf("first award -10 = %d, want 0", got)
	}
	if got := award(t, db, table, player, "ranked", 5_000_000, "def-2").Rank.Points; got != 5_000_000 {
		t.Errorf("award +5,000,000 = %d, want it unbounded", got)
	}
}

// buildPolicyBoard makes a board with every shape of row on it, built in the id order given by the
// order of creation (uuid.NewV7 is time-ordered), so that the unranked band alternates between
// players with and without a row:
//
//	index  player        row
//	0      above1        +300 -> 500
//	1      noRow1        none
//	2      atStart1      +0   -> 200
//	3      below1        -50  -> 150
//	4      noRow2        none
//	5      above2        +100 -> 300
//	6      atStart2      +0   -> 200
//	7      noRow3        none
//	8      below2        -60  -> 140
//	9      above3        +300 -> 500 (ties above1)
func buildPolicyBoard(t *testing.T, db *DB, table rank.Table, named bool) []uuid.UUID {
	t.Helper()
	deltas := []*int{p(300), nil, p(0), p(-50), nil, p(100), p(0), nil, p(-60), p(300)}
	var all []uuid.UUID
	for i, d := range deltas {
		id := boardPlayer(t, db, named)
		all = append(all, id)
		if d != nil {
			award(t, db, table, id, policyType, *d, "pb-"+string(rune('a'+i)))
		}
	}
	return all
}

func p(n int) *int { return &n }

// wholeBoard reads every row of the board by paging, so a test reads all of it whatever the
// database holds. The board lists every named player with no row at the start, player
// profiles outlive the tests that make them, and so its length grows with every run against
// a database: one page of any fixed size is enough only while the database is young.
func wholeBoard(t *testing.T, db *DB, q RankBoardQuery) []RankBoardEntry {
	t.Helper()
	const page = 500
	var all []RankBoardEntry
	for offset := 0; ; offset += page {
		q.Limit, q.Offset = page, offset
		rows := boardPage(t, db, q)
		all = append(all, rows...)
		if len(rows) < page {
			return all
		}
	}
}

// modelBoard is the board the contract describes, computed in Go from the points each player
// holds: more points first, ties by ascending player_id, no row holding start.
func modelBoard(t *testing.T, db *DB, players []uuid.UUID, start int) []uuid.UUID {
	t.Helper()
	points := map[uuid.UUID]int{}
	for _, id := range players {
		got := start
		if r, err := db.GetRank(t.Context(), id, policyType); err == nil {
			got = r.Points
		}
		points[id] = got
	}
	out := slices.Clone(players)
	slices.SortFunc(out, func(a, b uuid.UUID) int {
		if points[a] != points[b] {
			return points[b] - points[a]
		}
		return strings.Compare(a.String(), b.String())
	})
	return out
}

// onlyPlayers keeps the rows of a page that belong to players, in page order, so a test can
// compare its own players with the model whatever else is in the database.
func onlyPlayers(rows []RankBoardEntry, players []uuid.UUID) []RankBoardEntry {
	var out []RankBoardEntry
	for _, r := range rows {
		if slices.Contains(players, r.PlayerID) {
			out = append(out, r)
		}
	}
	return out
}

// TestBoardWithAStartPlacesEveryShapeOfRow is the ordering contract with start_points 200:
// rows above the start, then the players AT it — those with no row and those with a row
// exactly there, interleaved by player_id — then the rows below.
func TestBoardWithAStartPlacesEveryShapeOfRow(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	players := buildPolicyBoard(t, db, table, true)

	rows := wholeBoard(t, db, RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200})
	checkBoardOrder(t, rows)

	mine := onlyPlayers(rows, players)
	want := modelBoard(t, db, players, 200)
	if !slices.Equal(boardIDs(mine), want) {
		t.Fatalf("board = %v\nwant  %v", boardIDs(mine), want)
	}

	// The shape, spelled out: above1, above3 (500, tied, id order), above2 (300), the four
	// players at 200 in id order, below1 (150), below2 (140).
	wantShape := []uuid.UUID{players[0], players[9], players[5], players[1], players[2], players[4], players[6], players[7], players[3], players[8]}
	if !slices.Equal(boardIDs(mine), wantShape) {
		t.Errorf("board = %v, want the hand-written shape %v", boardIDs(mine), wantShape)
	}
	wantPoints := []int{500, 500, 300, 200, 200, 200, 200, 200, 150, 140}
	for i, row := range mine {
		if row.Points != wantPoints[i] {
			t.Errorf("row %d (%s) has %d points, want %d: a player with no row reads as the start", i, row.PlayerID, row.Points, wantPoints[i])
		}
	}
}

// TestBoardWithAStartPagesWithoutDroppingOrRepeating: pages of every size over a board whose
// window crosses the above/band/below boundaries concatenate into the whole board.
func TestBoardWithAStartPagesWithoutDroppingOrRepeating(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	buildPolicyBoard(t, db, table, true)

	q := RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200}
	whole := boardIDs(wholeBoard(t, db, q))
	for limit := 1; limit <= 7; limit++ {
		var got []uuid.UUID
		for offset := 0; offset < len(whole)+limit; offset += limit {
			q.Limit, q.Offset = limit, offset
			got = append(got, boardIDs(boardPage(t, db, q))...)
		}
		if !slices.Equal(got, whole) {
			t.Fatalf("limit %d: pages concatenate to %v, want the whole board %v", limit, got, whole)
		}
	}
}

// TestStandingWithAStartMatchesTheBoard: every player's standing is their index on the board
// plus one — rows above the start, at it with and without a row, and below it.
func TestStandingWithAStartMatchesTheBoard(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	players := buildPolicyBoard(t, db, table, true)

	whole := wholeBoard(t, db, RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200})
	for _, player := range players {
		at := slices.Index(boardIDs(whole), player)
		if at < 0 {
			t.Fatalf("%s is not on the board", player)
		}
		standing, err := db.RankStanding(t.Context(), player, policyType, true, 200)
		if err != nil {
			t.Fatalf("RankStanding(%s): %v", player, err)
		}
		if standing.Position != at+1 || standing.Points != whole[at].Points {
			t.Errorf("%s stands at %d on %d points, want %d on %d", player, standing.Position, standing.Points, at+1, whole[at].Points)
		}
	}
}

// TestBoardWithAStartHonoursNamedOnly: unnamed players are not on the named board and are on
// the other, at their points, and positions on the other board count them.
func TestBoardWithAStartHonoursNamedOnly(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	named := buildPolicyBoard(t, db, table, true)
	unnamed := buildPolicyBoard(t, db, table, false)

	onlyNamed := wholeBoard(t, db, RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200})
	if got := onlyPlayers(onlyNamed, unnamed); len(got) != 0 {
		t.Errorf("unnamed players on the named board: %v", boardIDs(got))
	}
	everyone := wholeBoard(t, db, RankBoardQuery{RuleType: policyType, StartPoints: 200})
	checkBoardOrder(t, everyone)
	both := append(slices.Clone(named), unnamed...)
	if got, want := boardIDs(onlyPlayers(everyone, both)), modelBoard(t, db, both, 200); !slices.Equal(got, want) {
		t.Fatalf("all-players board = %v, want %v", got, want)
	}
	for _, player := range both {
		standing, err := db.RankStanding(t.Context(), player, policyType, false, 200)
		if err != nil {
			t.Fatal(err)
		}
		if at := slices.Index(boardIDs(everyone), player); standing.Position != at+1 {
			t.Errorf("%s stands at %d, want %d", player, standing.Position, at+1)
		}
	}
}

// TestFollowingBoardWithAStart: the following scope numbers the full ladder with the start,
// so a followed player with no row sits among the others at the start and every position is
// the one the full board gives.
func TestFollowingBoardWithAStart(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	players := buildPolicyBoard(t, db, table, true)
	viewer := boardPlayer(t, db, true)

	followed := []uuid.UUID{players[8], players[7], players[2], players[5], players[1]} // below, no row, at start, above, no row
	followBoard(t, db, viewer, followed...)

	full := wholeBoard(t, db, RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200})
	rows := boardPage(t, db, RankBoardQuery{RuleType: policyType, Limit: 50, NamedOnly: true, Following: true, Viewer: viewer, StartPoints: 200})
	checkBoardOrder(t, rows)

	wantOrder := modelBoard(t, db, followed, 200)
	if !slices.Equal(boardIDs(rows), wantOrder) {
		t.Fatalf("following board = %v, want %v", boardIDs(rows), wantOrder)
	}
	for _, r := range rows {
		if at := slices.Index(boardIDs(full), r.PlayerID); r.Position != at+1 {
			t.Errorf("%s position = %d, want its full-ladder position %d", r.PlayerID, r.Position, at+1)
		}
	}
	if rows[len(rows)-1].PlayerID != players[8] || rows[len(rows)-1].Points != 140 {
		t.Errorf("last followed row = %+v, want the player below the start on 140", rows[len(rows)-1])
	}
}

// TestBoardWithNoRowsBelowTheStartHasNoBelowBand: a start with nothing under it skips the
// below set entirely, and still places everyone.
func TestBoardWithNoRowsBelowTheStartHasNoBelowBand(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	a := boardPlayer(t, db, true)
	b := boardPlayer(t, db, true)
	c := boardPlayer(t, db, true)
	award(t, db, table, b, policyType, 70, "nb-b") // 270, above the start

	rows := onlyPlayers(wholeBoard(t, db, RankBoardQuery{RuleType: policyType, NamedOnly: true, StartPoints: 200}), []uuid.UUID{a, b, c})
	if got, want := boardIDs(rows), []uuid.UUID{b, a, c}; !slices.Equal(got, want) {
		t.Errorf("board = %v, want the player above the start first, then the two with no row by id: %v", got, want)
	}
}

// TestAnOutcomeLimitStopsAtItAndLeavesThoseAboveAlone: below the limit an award moves as usual
// but never past it; at or above it nothing moves, in either direction.
func TestAnOutcomeLimitStopsAtItAndLeavesThoseAboveAlone(t *testing.T) {
	db := testDB(t)
	table := policyTable(t)
	player := rankedPlayer(t, db)
	limit := 260
	limited := func(delta int, key string) RankAwardResult {
		t.Helper()
		out, err := db.AwardRankPoints(t.Context(), RankAward{PlayerID: player, RuleType: policyType, Delta: delta, Key: key, UpTo: &limit}, table)
		if err != nil {
			t.Fatalf("AwardRankPoints(%s): %v", key, err)
		}
		return out
	}

	if out := limited(50, "lim-1"); out.Rank.Points != 250 {
		t.Fatalf("200 + 50 under a 260 limit = %d, want 250", out.Rank.Points)
	}
	if out := limited(50, "lim-2"); out.Rank.Points != 260 {
		t.Fatalf("250 + 50 under a 260 limit = %d, want 260 (stopped at the limit)", out.Rank.Points)
	}
	if out := limited(-20, "lim-3"); out.Rank.Points != 260 {
		t.Errorf("a limited loss at the limit moved the player to %d, want 260", out.Rank.Points)
	}
	award(t, db, table, player, policyType, 40, "unlimited-1")
	if out := limited(50, "lim-4"); out.Rank.Points != 300 {
		t.Errorf("a limited award above the limit moved the player to %d, want 300", out.Rank.Points)
	}
}

// TestAProtectedTierHoldsAPlayerWhoReachedIt: silver (250) is a floor tier; a player in it is
// not taken below 250 by a loss, and one below it falls as usual.
func TestAProtectedTierHoldsAPlayerWhoReachedIt(t *testing.T) {
	db := testDB(t)
	table, err := rank.Parse([]byte(strings.Replace(policyDoc, `{"key": "silver", "min_points": 250}`,
		`{"key": "silver", "min_points": 250, "floor": true}`, 1)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	player := rankedPlayer(t, db)
	if out := award(t, db, *table, player, policyType, -20, "pf-1"); out.Rank.Points != 180 {
		t.Fatalf("below the floor tier a loss = %d, want 180", out.Rank.Points)
	}
	award(t, db, *table, player, policyType, 80, "pf-2") // 260, in silver
	if out := award(t, db, *table, player, policyType, -50, "pf-3"); out.Rank.Points != 250 || out.Rank.Tier != "silver" {
		t.Errorf("a loss from 260 in a floor tier = %+v, want 250 in silver", out.Rank)
	}
}
