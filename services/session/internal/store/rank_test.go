package store

import (
	"errors"
	"sync"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/rank"
)

// testLadder is the policy these tests award against: two thresholds, so a delta can cross
// one.
const testLadder = `{
  "rule_types": ["ranked", "casual"],
  "tiers": [
    {"key": "bronze", "min_points": 0},
    {"key": "silver", "min_points": 100},
    {"key": "gold",   "min_points": 250}
  ]
}`

func testTable(t *testing.T) rank.Table {
	t.Helper()
	table, err := rank.Parse([]byte(testLadder))
	if err != nil {
		t.Fatalf("parse the test ladder: %v", err)
	}
	return *table
}

// rankedPlayer inserts a profile — the store refuses an award to a player without one — and
// removes the rank rows and awards the test creates for it, so a reused test database does
// not carry them into another run.
func rankedPlayer(t *testing.T, db *DB) uuid.UUID {
	t.Helper()
	id := newPlayer(t, db, "rank-"+uuid.NewV7().String())
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_rank where player_id = $1", id.String())
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from player_rank_award where player_id = $1", id.String())
	})
	return id
}

func awardRowCount(t *testing.T, db *DB, player uuid.UUID) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(t.Context(),
		"select count(*) from player_rank_award where player_id = $1", player.String()).Scan(&n); err != nil {
		t.Fatalf("count awards: %v", err)
	}
	return n
}

// TestRankFirstWriteCreatesTheRow: a player with no rank reads as nothing from the store and
// zero points in the lowest tier from the API; the first award is what creates the row.
func TestRankFirstWriteCreatesTheRow(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	if _, err := db.GetRank(t.Context(), player, "ranked"); !errors.Is(err, ErrRankNotFound) {
		t.Fatalf("GetRank before any award = %v, want ErrRankNotFound", err)
	}
	rows, err := db.ListRanks(t.Context(), player)
	if err != nil {
		t.Fatalf("ListRanks before any award: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("ListRanks before any award = %+v, want none", rows)
	}

	out, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 120, Key: "match-1",
	}, table)
	if err != nil {
		t.Fatalf("AwardRankPoints: %v", err)
	}
	if !out.Applied {
		t.Error("the first award reported that it changed nothing")
	}
	if out.Rank.Points != 120 || out.Rank.Tier != "silver" {
		t.Errorf("after +120 the row is %d/%s, want 120/silver", out.Rank.Points, out.Rank.Tier)
	}

	stored, err := db.GetRank(t.Context(), player, "ranked")
	if err != nil {
		t.Fatalf("GetRank after the award: %v", err)
	}
	if stored.Points != 120 || stored.Tier != "silver" || stored.UpdatedAt.IsZero() {
		t.Errorf("stored row = %+v, want 120 points, silver, stamped", stored)
	}
}

// TestRankReplayAwardsNothing is the property a retried match result depends on: the same
// key twice is one award, and the second call says so rather than adding the delta again.
func TestRankReplayAwardsNothing(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)
	award := RankAward{PlayerID: player, RuleType: "ranked", Delta: 30, Key: "match-7"}

	first, err := db.AwardRankPoints(t.Context(), award, table)
	if err != nil {
		t.Fatalf("first award: %v", err)
	}
	if !first.Applied || first.Rank.Points != 30 {
		t.Fatalf("first award = %+v, want 30 points applied", first)
	}

	second, err := db.AwardRankPoints(t.Context(), award, table)
	if err != nil {
		t.Fatalf("replayed award: %v", err)
	}
	if second.Applied {
		t.Error("the replayed award reported that it changed something")
	}
	if second.Rank.Points != 30 {
		t.Errorf("points after the replay = %d, want 30", second.Rank.Points)
	}
	if n := awardRowCount(t, db, player); n != 1 {
		t.Errorf("%d award rows, want 1", n)
	}
}

// TestRankReplayAwardsNothingAfterALaterAward: the replay is answered from the row as it is
// now, not from the state the first call left, and it does not write the old total back.
func TestRankReplayAwardsNothingAfterALaterAward(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 30, Key: "match-a",
	}, table); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 40, Key: "match-b",
	}, table); err != nil {
		t.Fatal(err)
	}

	replay, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 30, Key: "match-a",
	}, table)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Applied || replay.Rank.Points != 70 {
		t.Errorf("replay of an older key = %+v, want 70 points and no change", replay)
	}
}

// TestRankDeltaCrossesAThreshold: the tier is recomputed in the same transaction as the
// points it follows, so a delta that crosses a step moves the player up or down it.
func TestRankDeltaCrossesAThreshold(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	for _, c := range []struct {
		key    string
		delta  int
		points int
		tier   string
	}{
		{"match-1", 90, 90, "bronze"},
		{"match-2", 20, 110, "silver"},  // crosses 100
		{"match-3", 150, 260, "gold"},   // crosses 250
		{"match-4", -200, 60, "bronze"}, // falls back under both
	} {
		out, err := db.AwardRankPoints(t.Context(), RankAward{
			PlayerID: player, RuleType: "ranked", Delta: c.delta, Key: c.key,
		}, table)
		if err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
		if out.Rank.Points != c.points || out.Rank.Tier != c.tier {
			t.Errorf("%s: %+d took the player to %d/%s, want %d/%s",
				c.key, c.delta, out.Rank.Points, out.Rank.Tier, c.points, c.tier)
		}
	}
}

// TestRankNegativeDeltaFloorsAtZero: a penalty larger than the player's total leaves them at
// zero. A ladder has a bottom, and a debt to it would mean the next win pays for an earlier
// loss rather than moving the player; the row also exists at zero, so the award of a player
// who has never scored is recorded like any other.
func TestRankNegativeDeltaFloorsAtZero(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 10, Key: "match-1",
	}, table); err != nil {
		t.Fatal(err)
	}
	out, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: -50, Key: "match-2",
	}, table)
	if err != nil {
		t.Fatal(err)
	}
	if out.Rank.Points != 0 || out.Rank.Tier != "bronze" {
		t.Errorf("10 - 50 = %d/%s, want 0/bronze", out.Rank.Points, out.Rank.Tier)
	}

	stored, err := db.GetRank(t.Context(), player, "ranked")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Points != 0 {
		t.Errorf("stored points = %d, want 0", stored.Points)
	}
}

// TestRankUnknownPlayerIsRefused: an award names a player, and a player Session does not know
// is a caller mistake. It is refused before anything is written, so the key is not burned and
// the award can be retried once the profile exists.
func TestRankUnknownPlayerIsRefused(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	stranger := uuid.NewV7()

	_, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: stranger, RuleType: "ranked", Delta: 10, Key: "match-1",
	}, table)
	if !errors.Is(err, ErrRankPlayerNotFound) {
		t.Fatalf("award to an unknown player = %v, want ErrRankPlayerNotFound", err)
	}
	if n := awardRowCount(t, db, stranger); n != 0 {
		t.Errorf("%d award rows for a refused award, want 0", n)
	}
	if _, err := db.GetRank(t.Context(), stranger, "ranked"); !errors.Is(err, ErrRankNotFound) {
		t.Errorf("a refused award left a rank row: %v", err)
	}
}

// TestRankRuleTypesAreIndependent: points are per (player, rule type), so a game that ranks
// two modes does not have one mode's results move the other's.
func TestRankRuleTypesAreIndependent(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "ranked", Delta: 200, Key: "match-1",
	}, table); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AwardRankPoints(t.Context(), RankAward{
		PlayerID: player, RuleType: "casual", Delta: 5, Key: "match-1",
	}, table); err != nil {
		t.Fatalf("the same key for another rule type: %v", err)
	}

	ranked, err := db.GetRank(t.Context(), player, "ranked")
	if err != nil {
		t.Fatal(err)
	}
	casual, err := db.GetRank(t.Context(), player, "casual")
	if err != nil {
		t.Fatal(err)
	}
	if ranked.Points != 200 || ranked.Tier != "silver" {
		t.Errorf("ranked = %d/%s, want 200/silver", ranked.Points, ranked.Tier)
	}
	if casual.Points != 5 || casual.Tier != "bronze" {
		t.Errorf("casual = %d/%s, want 5/bronze", casual.Points, casual.Tier)
	}

	rows, err := db.ListRanks(t.Context(), player)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].RuleType != "casual" || rows[1].RuleType != "ranked" {
		t.Errorf("ListRanks = %+v, want both rule types ordered by rule type", rows)
	}
}

// TestRankConcurrentAwardsApplyOnce is the race a retried match result creates: the same
// key, in parallel. Exactly one caller may apply it, and the total may move once.
func TestRankConcurrentAwardsApplyOnce(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)
	award := RankAward{PlayerID: player, RuleType: "ranked", Delta: 25, Key: "match-race"}

	const callers = 8
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		results = make([]RankAwardResult, callers)
		errs    = make([]error, callers)
	)
	for i := range callers {
		wg.Go(func() {
			<-start
			results[i], errs[i] = db.AwardRankPoints(t.Context(), award, table)
		})
	}
	close(start)
	wg.Wait()

	applied := 0
	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i].Applied {
			applied++
		}
		if results[i].Rank.Points != 25 {
			t.Errorf("caller %d saw %d points, want 25", i, results[i].Rank.Points)
		}
	}
	if applied != 1 {
		t.Errorf("%d of %d callers applied the award, want exactly 1", applied, callers)
	}

	stored, err := db.GetRank(t.Context(), player, "ranked")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Points != 25 {
		t.Errorf("points = %d after %d concurrent copies of one award, want 25", stored.Points, callers)
	}
	if n := awardRowCount(t, db, player); n != 1 {
		t.Errorf("%d award rows, want 1", n)
	}
}

// TestRankConcurrentDistinctAwardsAddUp is the other half of the lock: several matches that
// end at once for one player must sum, not overwrite. It starts from no row at all, which is
// the case a plain SELECT ... FOR UPDATE cannot serialise on its own.
func TestRankConcurrentDistinctAwardsAddUp(t *testing.T) {
	db := testDB(t)
	table := testTable(t)
	player := rankedPlayer(t, db)

	const callers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, callers)
	for i := range callers {
		wg.Go(func() {
			<-start
			_, errs[i] = db.AwardRankPoints(t.Context(), RankAward{
				PlayerID: player, RuleType: "ranked", Delta: 10, Key: "match-" + string(rune('a'+i)),
			}, table)
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}

	stored, err := db.GetRank(t.Context(), player, "ranked")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Points != 10*callers {
		t.Errorf("points = %d after %d distinct awards of 10, want %d", stored.Points, callers, 10*callers)
	}
}
