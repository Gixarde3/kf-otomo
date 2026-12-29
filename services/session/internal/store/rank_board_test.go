package store

import (
	"errors"
	"slices"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
)

// boardPlayer inserts a profile and, when named, marks it as one the player has named
// themselves — the state the board lists by default. The cleanup that removes the profile and
// the rank rows is rankedPlayer's.
func boardPlayer(t *testing.T, db *DB, named bool) uuid.UUID {
	t.Helper()
	id := rankedPlayer(t, db)
	if named {
		if _, err := db.Pool.Exec(t.Context(),
			"update player_profile set name_changed_at = now() where player_id = $1", id.String()); err != nil {
			t.Fatalf("name player %s: %v", id, err)
		}
	}
	return id
}

// awardPoints puts points on a player through the award path the board reads after, so the
// rows a board test sees are the ones a match would have left.
func awardPoints(t *testing.T, db *DB, table rank.Table, player uuid.UUID, delta int, key string) {
	t.Helper()
	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: delta, Key: key,
	}, table); err != nil {
		t.Fatalf("award %d to %s: %v", delta, player, err)
	}
}

// boardPage reads a page and fails the test rather than returning an error, because every
// caller here is asserting on the page itself.
func boardPage(t *testing.T, db *DB, q RankBoardQuery) []RankBoardEntry {
	t.Helper()
	if q.RuleType == "" {
		q.RuleType = "ranked"
	}
	rows, err := db.RankBoard(t.Context(), q)
	if err != nil {
		t.Fatalf("RankBoard(%+v): %v", q, err)
	}
	return rows
}

// checkBoardOrder is the invariant the board is defined by, checked over a whole page: points
// never increase, and two players on the same points are in ascending player_id order. Every
// test here asserts it, because a page that renders is not a page that is ordered.
func checkBoardOrder(t *testing.T, rows []RankBoardEntry) {
	t.Helper()
	for i := 1; i < len(rows); i++ {
		prev, cur := rows[i-1], rows[i]
		switch {
		case cur.Points > prev.Points:
			t.Fatalf("row %d has %d points after row %d's %d: the board is not in descending order", i, cur.Points, i-1, prev.Points)
		case cur.Points == prev.Points && cur.PlayerID.String() <= prev.PlayerID.String():
			t.Fatalf("rows %d and %d are tied on %d points but not in ascending player_id order: %s then %s",
				i-1, i, cur.Points, prev.PlayerID, cur.PlayerID)
		}
	}
}

// boardIDs returns just the ids, which is what most of these tests compare.
func boardIDs(rows []RankBoardEntry) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.PlayerID)
	}
	return out
}

// TestRankBoardOrdersByPointsThenPlayerID is the ordering contract, and the tie-break is the
// half of it that a leaderboard gets wrong: three players on the same score must come back in
// ascending player_id order, every time, or the same page cannot be paged.
func TestRankBoardOrdersByPointsThenPlayerID(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	// Three players tied on 400, which is the case the tie-break exists for, and one player
	// above and one below it so the descending half is checked too.
	tied := []uuid.UUID{
		boardPlayer(t, db, true),
		boardPlayer(t, db, true),
		boardPlayer(t, db, true),
	}
	for i, player := range tied {
		awardPoints(t, db, table, player, 400, "board-tie-"+string(rune('a'+i)))
	}
	top := boardPlayer(t, db, true)
	awardPoints(t, db, table, top, 900, "board-top")
	bottom := boardPlayer(t, db, true)
	awardPoints(t, db, table, bottom, 50, "board-bottom")

	rows := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000, NamedOnly: true})
	checkBoardOrder(t, rows)

	// The three tied players' ids, in the order the board puts them: ascending.
	wantTied := slices.Clone(tied)
	slices.SortFunc(wantTied, func(a, b uuid.UUID) int {
		if a.String() < b.String() {
			return -1
		}
		return 1
	})
	if !slices.Equal(tied, wantTied) {
		// uuid.NewV7 is time-ordered, so this only fails if the rows were inserted out of
		// order; noting it keeps the assertion below honest about what it proves.
		t.Logf("the tied players' insertion order differs from their id order, which is the point of the tie-break: %v vs %v", tied, wantTied)
	}

	// Their positions in the returned board, and the rows immediately around them.
	pos := make(map[uuid.UUID]int, len(rows))
	for i, row := range rows {
		pos[row.PlayerID] = i
	}
	if _, ok := pos[top]; !ok {
		t.Fatalf("the 900-point player is not on the board: %+v", rows)
	}
	if got := rows[pos[top]].Points; got != 900 {
		t.Errorf("the first player has %d points, want 900", got)
	}
	for i, player := range wantTied {
		at, ok := pos[player]
		if !ok {
			t.Fatalf("tied player %d is not on the board", i)
		}
		if rows[at].Points != 400 {
			t.Errorf("tied player %d has %d points, want 400", i, rows[at].Points)
		}
		if i > 0 {
			prev := pos[wantTied[i-1]]
			if at != prev+1 {
				t.Errorf("tied players %d and %d are at positions %d and %d: the tied players are not adjacent", i-1, i, prev, at)
			}
		}
	}
	if got := rows[pos[bottom]].Points; got != 50 {
		t.Errorf("the last scored player has %d points, want 50", got)
	}
}

// TestRankBoardPagesDoNotDropOrDuplicate is why the order has to be total: two pages of the
// same board, read one after the other, must concatenate into exactly the board — no player
// on both pages, none missing between them.
func TestRankBoardPagesDoNotDropOrDuplicate(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	// Five players, two of them on the same score so a page boundary can fall inside a tie.
	for i, points := range []int{500, 300, 300, 200, 100} {
		player := boardPlayer(t, db, true)
		awardPoints(t, db, table, player, points, "board-page-"+string(rune('a'+i)))
	}

	whole := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000})
	if len(whole) < 5 {
		t.Fatalf("the board holds %d players, want at least the 5 this test made", len(whole))
	}
	if len(whole) == 1000 {
		t.Skip("the test database holds a thousand players; paging is only checked against a board that fits in one read")
	}
	checkBoardOrder(t, whole)

	var paged []RankBoardEntry
	for offset := 0; ; offset += 2 {
		page := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 2, Offset: offset})
		if len(page) == 0 {
			break
		}
		checkBoardOrder(t, page)
		paged = append(paged, page...)
	}

	if !slices.Equal(boardIDs(paged), boardIDs(whole)) {
		t.Fatalf("paging in twos answered %d rows and a different order from the whole board's %d:\n paged %v\n whole %v",
			len(paged), len(whole), boardIDs(paged), boardIDs(whole))
	}
}

// TestRankBoardListsNamedPlayersWithoutPoints is the tail of the board: a player who has
// chosen a name is listed even with nothing awarded — at zero points, which is the lowest tier
// — while a player who has not chosen one is not, unless the caller asks for every player.
func TestRankBoardListsNamedPlayersWithoutPoints(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	scored := boardPlayer(t, db, true)
	awardPoints(t, db, table, scored, 700, "board-scored")
	// Named, never awarded: the zero-point tail the board must still list.
	silent := boardPlayer(t, db, true)
	// A profile POST /me/init made, which the player has not renamed.
	placeholder := boardPlayer(t, db, false)

	named := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000, NamedOnly: true})
	checkBoardOrder(t, named)

	at := slices.Index(boardIDs(named), silent)
	if at < 0 {
		t.Fatalf("a named player with no awards is not on the board: %v", boardIDs(named))
	}
	if got := named[at].Points; got != 0 {
		t.Errorf("a named player with no awards has %d points, want 0", got)
	}
	if named[at].DisplayName == "" {
		t.Error("the board answered a named player without the name the screen shows")
	}
	if slices.Contains(boardIDs(named), placeholder) {
		t.Errorf("a player who has not chosen a name is listed with named_only: %v", boardIDs(named))
	}
	if scoredAt := slices.Index(boardIDs(named), scored); scoredAt < 0 || scoredAt > at {
		t.Errorf("the scored player is at %d and the unscored one at %d: points must come before the zero-point tail", scoredAt, at)
	}

	everyone := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000, NamedOnly: false})
	checkBoardOrder(t, everyone)
	at = slices.Index(boardIDs(everyone), placeholder)
	if at < 0 {
		t.Fatalf("a player who has not chosen a name is missing from the board read with named_only false: %v", boardIDs(everyone))
	}
	if got := everyone[at].Points; got != 0 {
		t.Errorf("the unnamed player has %d points, want 0", got)
	}
}

// TestRankStandingCountsTheRowsAhead checks the position against the board it belongs to: the
// standing of every player this test made is their index in the whole board plus one,
// including a player in the middle of a tie and a player at the bottom of the zero-point tail.
func TestRankStandingCountsTheRowsAhead(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	var players []uuid.UUID
	for i, points := range []int{400, 400, 250, 100} {
		player := boardPlayer(t, db, true)
		awardPoints(t, db, table, player, points, "board-standing-"+string(rune('a'+i)))
		players = append(players, player)
	}
	unscored := boardPlayer(t, db, true) // the bottom of the board
	players = append(players, unscored)

	whole := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000, NamedOnly: true})
	for _, player := range players {
		at := slices.Index(boardIDs(whole), player)
		if at < 0 {
			t.Fatalf("%s is not on the board", player)
		}
		standing, err := db.RankStanding(t.Context(), player, "ranked", true, 0)
		if err != nil {
			t.Fatalf("RankStanding(%s): %v", player, err)
		}
		if standing.Position != at+1 {
			t.Errorf("%s stands at %d, want %d: the board puts them at index %d", player, standing.Position, at+1, at)
		}
		if standing.Points != whole[at].Points {
			t.Errorf("%s's standing says %d points and the board says %d", player, standing.Points, whole[at].Points)
		}
	}
}

// TestRankStandingRefusesAPlayerOffTheBoard: a player the board does not list has no position,
// and saying so is different from saying zero — the caller can then render "you are not
// ranked" instead of highlighting the last row for them.
func TestRankStandingRefusesAPlayerOffTheBoard(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	unnamed := boardPlayer(t, db, false)
	awardPoints(t, db, table, unnamed, 500, "board-unnamed")
	named := boardPlayer(t, db, true)
	awardPoints(t, db, table, named, 10, "board-named")

	// Listed when the caller asks for every player, not when it asks for named ones.
	standing, err := db.RankStanding(t.Context(), unnamed, "ranked", false, 0)
	if err != nil {
		t.Fatalf("RankStanding for an unnamed player, named_only false: %v", err)
	}
	if standing.Points != 500 || standing.Position < 1 {
		t.Errorf("unnamed standing = %+v, want 500 points and a position", standing)
	}
	if _, err := db.RankStanding(t.Context(), unnamed, "ranked", true, 0); !errors.Is(err, ErrRankBoardNotListed) {
		t.Errorf("RankStanding for an unnamed player, named_only true = %v, want ErrRankBoardNotListed", err)
	}

	// A player Session holds no profile for, and a rule type nobody has points in.
	if _, err := db.RankStanding(t.Context(), uuid.NewV7(), "ranked", false, 0); !errors.Is(err, ErrRankBoardNotListed) {
		t.Errorf("RankStanding for a stranger = %v, want ErrRankBoardNotListed", err)
	}
}

// followBoard makes viewer follow each of others and removes those rows when the test ends.
func followBoard(t *testing.T, db *DB, viewer uuid.UUID, others ...uuid.UUID) {
	t.Helper()
	for _, o := range others {
		if _, err := db.Follow(t.Context(), viewer.String(), o.String()); err != nil {
			t.Fatalf("follow %s: %v", o, err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(),
			"delete from player_follow where follower_id = $1 or followee_id = $1", viewer.String())
		_, _ = db.Pool.Exec(cleanupCtx(),
			"delete from block where blocker = $1 or blocked = $1", viewer.String())
	})
}

// fullPositions maps each player on the full board to its 1-based position, read the way the
// unfiltered board is, so the following read is checked against an independent computation.
func fullPositions(t *testing.T, db *DB, namedOnly bool) map[uuid.UUID]int {
	t.Helper()
	pos := map[uuid.UUID]int{}
	for off := 0; ; off += 1000 {
		rows := boardPage(t, db, RankBoardQuery{RuleType: "ranked", Limit: 1000, Offset: off, NamedOnly: namedOnly})
		for i, r := range rows {
			pos[r.PlayerID] = off + i + 1
		}
		if len(rows) < 1000 {
			return pos
		}
	}
}

// TestRankBoardFollowingListsOnlyFollowedWithGlobalPositions: the filtered board holds only
// the viewer's follows, in board order, each carrying its place on the FULL ladder (so the
// positions have gaps), and paging applies to the filtered set.
func TestRankBoardFollowingListsOnlyFollowedWithGlobalPositions(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	viewer := boardPlayer(t, db, true)
	a := boardPlayer(t, db, true) // followed, 700
	b := boardPlayer(t, db, true) // followed, 300
	c := boardPlayer(t, db, true) // followed, 0 points (zero band)
	nobody1 := boardPlayer(t, db, true)
	nobody2 := boardPlayer(t, db, true)
	awardPoints(t, db, table, a, 700, "fb-a")
	awardPoints(t, db, table, b, 300, "fb-b")
	awardPoints(t, db, table, nobody1, 500, "fb-n1") // between a and b, not followed
	awardPoints(t, db, table, nobody2, 900, "fb-n2")
	followBoard(t, db, viewer, a, b, c)

	full := fullPositions(t, db, true)
	q := RankBoardQuery{RuleType: "ranked", Limit: 50, NamedOnly: true, Following: true, Viewer: viewer}
	rows := boardPage(t, db, q)
	checkBoardOrder(t, rows)
	if got, want := boardIDs(rows), []uuid.UUID{a, b, c}; !slices.Equal(got, want) {
		t.Fatalf("following board = %v, want %v", got, want)
	}
	for _, r := range rows {
		if r.Position != full[r.PlayerID] {
			t.Errorf("%s position = %d, want its full-ladder position %d", r.PlayerID, r.Position, full[r.PlayerID])
		}
	}
	if rows[1].Position-rows[0].Position < 2 {
		t.Errorf("positions %d and %d have no gap although an unfollowed player sits between", rows[0].Position, rows[1].Position)
	}

	// Paging is over the filtered set.
	q.Limit, q.Offset = 1, 1
	if got := boardPage(t, db, q); len(got) != 1 || got[0].PlayerID != b || got[0].Position != full[b] {
		t.Errorf("page offset 1 = %+v, want only %s at position %d", got, b, full[b])
	}
	q.Offset = 3
	if got := boardPage(t, db, q); len(got) != 0 {
		t.Errorf("page past the filtered set = %+v, want empty", got)
	}
}

// TestRankBoardFollowingHonoursNamedOnlyAndBlocks: an unnamed followee drops out under
// named_only and appears otherwise (positions then count the unnamed too); a blocked
// followee is excluded, in either direction.
func TestRankBoardFollowingHonoursNamedOnlyAndBlocks(t *testing.T) {
	db := testDB(t)
	table := testTable(t)

	viewer := boardPlayer(t, db, true)
	named := boardPlayer(t, db, true)
	unnamed := boardPlayer(t, db, false)
	blockedByMe := boardPlayer(t, db, true)
	blocksMe := boardPlayer(t, db, true)
	for i, p := range []uuid.UUID{named, unnamed, blockedByMe, blocksMe} {
		awardPoints(t, db, table, p, 100+i, "fb-nb-"+string(rune('a'+i)))
	}
	followBoard(t, db, viewer, named, unnamed, blockedByMe, blocksMe)
	if _, err := db.Block(t.Context(), viewer.String(), blockedByMe.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Block(t.Context(), blocksMe.String(), viewer.String()); err != nil {
		t.Fatal(err)
	}

	q := RankBoardQuery{RuleType: "ranked", Limit: 50, NamedOnly: true, Following: true, Viewer: viewer}
	if got := boardIDs(boardPage(t, db, q)); !slices.Equal(got, []uuid.UUID{named}) {
		t.Errorf("named_only following board = %v, want only %s", got, named)
	}
	q.NamedOnly = false
	rows := boardPage(t, db, q)
	if got := boardIDs(rows); !slices.Equal(got, []uuid.UUID{named, unnamed}) && !slices.Equal(got, []uuid.UUID{unnamed, named}) {
		t.Errorf("all-players following board = %v, want %s and %s", got, named, unnamed)
	}
	all := fullPositions(t, db, false)
	for _, r := range rows {
		if r.Position != all[r.PlayerID] {
			t.Errorf("%s position = %d, want %d on the unfiltered-by-name ladder", r.PlayerID, r.Position, all[r.PlayerID])
		}
	}
}

func TestRankBoardFollowingNeedsAViewer(t *testing.T) {
	db := testDB(t)
	if _, err := db.RankBoard(t.Context(), RankBoardQuery{RuleType: "ranked", Limit: 5, Following: true}); err == nil {
		t.Error("a following board without a viewer was served")
	}
}

// TestPlayerRanksTellsNobodyFromNotPlayed: a profile with no rows is an empty list, an id with
// no profile is ErrRankPlayerNotFound, and a player with points gets their rows.
func TestPlayerRanksTellsNobodyFromNotPlayed(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	p := boardPlayer(t, db, false)

	rows, err := db.PlayerRanks(t.Context(), p)
	if err != nil || len(rows) != 0 {
		t.Fatalf("PlayerRanks for a player who has not played = %v, %v, want none", rows, err)
	}
	awardPoints(t, db, table, p, 40, "pr-1")
	rows, err = db.PlayerRanks(t.Context(), p)
	if err != nil || len(rows) != 1 || rows[0].RuleType != "ranked" || rows[0].Points != 40 {
		t.Errorf("PlayerRanks after an award = %+v, %v, want ranked on 40", rows, err)
	}
	if _, err := db.PlayerRanks(t.Context(), uuid.New()); !errors.Is(err, ErrRankPlayerNotFound) {
		t.Errorf("PlayerRanks for an unknown id = %v, want ErrRankPlayerNotFound", err)
	}
}
