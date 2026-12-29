package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"uuid"
)

// followPlayers makes n players whose follow rows are removed when the test ends. player()
// predates this table and does not know about it, and a reused test database should not
// accumulate follows from earlier runs.
func followPlayers(t *testing.T, db *DB, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = player(t, db)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, id := range ids {
			_, _ = db.Pool.Exec(ctx,
				`DELETE FROM player_follow WHERE follower_id = $1 OR followee_id = $1`, id)
		}
	})
	return ids
}

// followRows counts the follow rows matching a condition, to prove what a change did to
// the table rather than only what a list returns.
func followRows(t *testing.T, db *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count follows: %v", err)
	}
	return n
}

func followIDs(list []Follow) []string {
	out := make([]string, len(list))
	for i, f := range list {
		out[i] = f.PlayerID
	}
	return out
}

// TestFollowListsBothDirections: a follow is one direction, so the two lists answer from
// different sides of the same pair, each entry carries the public name a client renders,
// and the list is most recent first.
func TestFollowListsBothDirections(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 3)
	me, fan, crush := ids[0], ids[1], ids[2]

	for _, to := range []string{fan, crush} {
		if _, err := db.Follow(t.Context(), me, to); err != nil {
			t.Fatalf("follow %s: %v", to[:8], err)
		}
	}
	// fan follows me back: the same pair, the other direction, as its own row.
	if _, err := db.Follow(t.Context(), fan, me); err != nil {
		t.Fatal(err)
	}
	if n := followRows(t, db,
		`SELECT count(*) FROM player_follow
		  WHERE (follower_id = $1 AND followee_id = $2) OR (follower_id = $2 AND followee_id = $1)`,
		me, fan); n != 2 {
		t.Fatalf("%d rows for one mutual follow, want 2", n)
	}

	// Oldest first is not the order: backdate one follow and check the newest leads.
	if _, err := db.Pool.Exec(t.Context(),
		`UPDATE player_follow SET created_at = now() - interval '1 hour'
		  WHERE follower_id = $1 AND followee_id = $2`, me, fan); err != nil {
		t.Fatal(err)
	}

	following, err := db.ListFollowing(t.Context(), me)
	if err != nil {
		t.Fatal(err)
	}
	if got := followIDs(following); !slices.Equal(got, []string{crush, fan}) {
		t.Errorf("following = %v, want [crush, fan] (most recent first)", got)
	}
	for _, f := range following {
		if f.DisplayName == "" || f.Discriminator != 1 || f.Since.IsZero() {
			t.Errorf("entry %+v has no name, discriminator or since", f)
		}
	}

	followers, err := db.ListFollowers(t.Context(), me)
	if err != nil {
		t.Fatal(err)
	}
	if got := followIDs(followers); !slices.Equal(got, []string{fan}) {
		t.Errorf("followers = %v, want [fan]", got)
	}
	if followers[0].DisplayName == "" || followers[0].Discriminator != 1 {
		t.Errorf("follower entry = %+v, want the public name", followers[0])
	}
}

// TestFollowIsIdempotent: following twice is one row, no error, and the same "since" both
// times, so a client that retries a tap is not told the follow is new again.
func TestFollowIsIdempotent(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 2)
	me, them := ids[0], ids[1]

	first, err := db.Follow(t.Context(), me, them)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.Follow(t.Context(), me, them)
	if err != nil {
		t.Fatalf("following twice = %v, want nil", err)
	}
	if !second.Since.Equal(first.Since) {
		t.Errorf("since = %v then %v, want the first write's", first.Since, second.Since)
	}
	if second.PlayerID != them || second.DisplayName == "" {
		t.Errorf("second answer = %+v, want the followee", second)
	}
	if n := followRows(t, db,
		`SELECT count(*) FROM player_follow WHERE follower_id = $1 AND followee_id = $2`, me, them); n != 1 {
		t.Errorf("%d rows after two follows, want 1", n)
	}
	list, err := db.ListFollowing(t.Context(), me)
	if err != nil || len(list) != 1 {
		t.Errorf("following = %v, %v; want one entry", followIDs(list), err)
	}
}

// TestUnfollowRemovesOneDirection: unfollowing deletes the caller's row and nothing else,
// and unfollowing again is not an error.
func TestFollowUnfollowRemovesOneDirection(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 2)
	me, them := ids[0], ids[1]
	if _, err := db.Follow(t.Context(), me, them); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), them, me); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := db.Unfollow(t.Context(), me, them); err != nil {
			t.Fatalf("unfollow = %v, want nil", err)
		}
	}
	if list, err := db.ListFollowing(t.Context(), me); err != nil || len(list) != 0 {
		t.Errorf("following = %v, %v; want empty", followIDs(list), err)
	}
	if list, err := db.ListFollowers(t.Context(), me); err != nil || !slices.Equal(followIDs(list), []string{them}) {
		t.Errorf("followers = %v, %v; want [them]: the other direction was removed too", followIDs(list), err)
	}
	if err := db.Unfollow(t.Context(), them, me); err != nil {
		t.Errorf("unfollow in the other direction = %v", err)
	}
	if n := followRows(t, db, `SELECT count(*) FROM player_follow WHERE follower_id = $1 OR followee_id = $1`, me); n != 0 {
		t.Errorf("%d rows left after unfollowing both ways", n)
	}
}

// TestFollowRefusesSelf is the store's half of "no player follows themselves"; the
// migration states the constraint as well.
func TestFollowRefusesSelf(t *testing.T) {
	db := testDB(t)
	me := followPlayers(t, db, 1)[0]

	if _, err := db.Follow(t.Context(), me, me); !errors.Is(err, ErrTargetIsYourself) {
		t.Errorf("self-follow = %v, want ErrTargetIsYourself", err)
	}
	if n := followRows(t, db, `SELECT count(*) FROM player_follow WHERE follower_id = $1`, me); n != 0 {
		t.Errorf("%d rows after a refused self-follow", n)
	}
}

// TestFollowRefusesAcrossABlock: a block stops a follow being created, whichever side
// blocked, and unblocking lets it through again.
func TestFollowRefusesAcrossABlock(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 2)
	me, them := ids[0], ids[1]

	if _, err := db.Block(t.Context(), them, me); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), me, them); !errors.Is(err, ErrBlocked) {
		t.Errorf("following a player who blocked me = %v, want ErrBlocked", err)
	}
	if _, err := db.Follow(t.Context(), them, me); !errors.Is(err, ErrBlocked) {
		t.Errorf("following from the blocking side = %v, want ErrBlocked", err)
	}
	if n := followRows(t, db, `SELECT count(*) FROM player_follow WHERE follower_id = $1 OR follower_id = $2`, me, them); n != 0 {
		t.Errorf("%d follow rows written across a block", n)
	}

	if err := db.Unblock(t.Context(), them, me); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), me, them); err != nil {
		t.Errorf("follow after the unblock = %v", err)
	}
}

// TestFollowListsHideABlockedPlayer: a blocked player is in neither list and in neither
// count, the rows survive, and unblocking brings the lists back as they were. That is the
// decision: hidden, not deleted.
func TestFollowListsHideABlockedPlayer(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 3)
	me, a, b := ids[0], ids[1], ids[2]

	if _, err := db.Follow(t.Context(), me, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), me, b); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), a, me); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Follow(t.Context(), b, me); err != nil {
		t.Fatal(err)
	}

	// I block a; b blocks me. Either direction hides, in both lists.
	if _, err := db.Block(t.Context(), me, a); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Block(t.Context(), b, me); err != nil {
		t.Fatal(err)
	}

	following, err := db.ListFollowing(t.Context(), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(following) != 0 {
		t.Errorf("following = %v, want empty: both players are blocked in one direction or the other", followIDs(following))
	}
	followers, err := db.ListFollowers(t.Context(), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(followers) != 0 {
		t.Errorf("followers = %v, want empty", followIDs(followers))
	}
	if f, g, err := db.FollowCounts(t.Context(), me); err != nil || f != 0 || g != 0 {
		t.Errorf("counts = %d/%d, %v; want 0/0 so they agree with the lists", f, g, err)
	}

	// Nothing was deleted: a block hides, it does not forget who the follower chose.
	if n := followRows(t, db, `SELECT count(*) FROM player_follow WHERE follower_id = $1 OR followee_id = $1`, me); n != 4 {
		t.Errorf("%d follow rows survived the blocks, want all 4", n)
	}

	if err := db.Unblock(t.Context(), me, a); err != nil {
		t.Fatal(err)
	}
	if err := db.Unblock(t.Context(), b, me); err != nil {
		t.Fatal(err)
	}
	following, err = db.ListFollowing(t.Context(), me)
	if err != nil || len(following) != 2 {
		t.Errorf("following after the unblocks = %v, %v; want both back", followIDs(following), err)
	}
	followers, err = db.ListFollowers(t.Context(), me)
	if err != nil || len(followers) != 2 {
		t.Errorf("followers after the unblocks = %v, %v; want both back", followIDs(followers), err)
	}
}

// TestFollowCountsAgreeWithTheLists: the count is the length of the list it counts, because
// both apply the same block filter.
func TestFollowCountsAgreeWithTheLists(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 4)
	me, a, b, c := ids[0], ids[1], ids[2], ids[3]

	for _, to := range []string{a, b} { // me follows two
		if _, err := db.Follow(t.Context(), me, to); err != nil {
			t.Fatal(err)
		}
	}
	for _, from := range []string{b, c} { // two follow me
		if _, err := db.Follow(t.Context(), from, me); err != nil {
			t.Fatal(err)
		}
	}

	followers, following, err := db.FollowCounts(t.Context(), me)
	if err != nil {
		t.Fatal(err)
	}
	if followers != 2 || following != 2 {
		t.Errorf("counts = %d followers, %d following; want 2 and 2", followers, following)
	}
	if list, err := db.ListFollowers(t.Context(), me); err != nil || len(list) != followers {
		t.Errorf("followers list has %d entries, the count says %d (%v)", len(list), followers, err)
	}
	if list, err := db.ListFollowing(t.Context(), me); err != nil || len(list) != following {
		t.Errorf("following list has %d entries, the count says %d (%v)", len(list), following, err)
	}
	// a is followed by me and follows nobody: one direction at zero, not an error.
	if f, g, err := db.FollowCounts(t.Context(), a); err != nil || f != 1 || g != 0 {
		t.Errorf("counts for a = %d/%d, %v; want 1 follower and 0 following", f, g, err)
	}
}

// TestFollowUnknownPlayer: an id with no profile is a 404, and which 404 depends on which
// side is missing: the caller has no profile, or the player being followed does not exist.
func TestFollowUnknownPlayer(t *testing.T) {
	db := testDB(t)
	me := followPlayers(t, db, 1)[0]
	ghost := uuid.New().String()

	if _, err := db.Follow(t.Context(), me, ghost); !errors.Is(err, ErrPlayerNotFound) {
		t.Errorf("following an unknown player = %v, want ErrPlayerNotFound", err)
	}
	if _, err := db.Follow(t.Context(), ghost, me); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("following from a player with no profile = %v, want ErrProfileNotFound", err)
	}
}

// TestConcurrentFollowsLeaveOneRow: the primary key is the idempotency rule, so eight
// taps at once leave one row and none of them fails.
func TestConcurrentFollowsLeaveOneRow(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 2)
	me, them := ids[0], ids[1]

	var wg sync.WaitGroup
	errs := make([]error, 8)
	start := make(chan struct{})
	for i := range errs {
		wg.Go(func() {
			<-start
			_, errs[i] = db.Follow(t.Context(), me, them)
		})
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent follow %d = %v", i, err)
		}
	}
	if n := followRows(t, db,
		`SELECT count(*) FROM player_follow WHERE follower_id = $1 AND followee_id = $2`, me, them); n != 1 {
		t.Errorf("%d rows after eight concurrent follows, want 1", n)
	}
}

// TestFollowSchemaStatesTheConstraint: the database, not the handler, refuses a self-follow
// and a duplicate, and the two ordering indexes are there for the two lists.
func TestFollowSchemaStatesTheConstraint(t *testing.T) {
	db := testDB(t)
	me := followPlayers(t, db, 1)[0]

	if _, err := db.Pool.Exec(t.Context(),
		`INSERT INTO player_follow (follower_id, followee_id) VALUES ($1, $1)`, me); err == nil {
		t.Error("the database accepted a self-follow")
	}

	them := followPlayers(t, db, 1)[0]
	if _, err := db.Pool.Exec(t.Context(),
		`INSERT INTO player_follow (follower_id, followee_id) VALUES ($1, $2)`, me, them); err != nil {
		t.Fatalf("insert follow: %v", err)
	}
	if _, err := db.Pool.Exec(t.Context(),
		`INSERT INTO player_follow (follower_id, followee_id) VALUES ($1, $2)`, me, them); err == nil {
		t.Error("the database accepted the same follow twice outside ON CONFLICT")
	}

	for _, index := range []string{"player_follow_followee_idx", "player_follow_follower_idx"} {
		var exists bool
		if err := db.Pool.QueryRow(t.Context(),
			`SELECT exists (SELECT 1 FROM pg_indexes WHERE tablename = 'player_follow' AND indexname = $1)`,
			index).Scan(&exists); err != nil {
			t.Fatalf("look up index %q: %v", index, err)
		}
		if !exists {
			t.Errorf("index %s is missing", index)
		}
	}
}

// TestFollowByIDChecksTheTarget: the by-id route hands the store an id that was never
// resolved from a tag, so the store itself must refuse one with no profile, write no row, and
// stay idempotent for one that exists.
func TestFollowByIDChecksTheTarget(t *testing.T) {
	db := testDB(t)
	ids := followPlayers(t, db, 2)
	me, them := ids[0], ids[1]
	ghost := uuid.New().String()

	if _, err := db.Follow(t.Context(), me, ghost); !errors.Is(err, ErrPlayerNotFound) {
		t.Fatalf("following an id with no profile = %v, want ErrPlayerNotFound", err)
	}
	if n := followRows(t, db, `SELECT count(*) FROM player_follow WHERE followee_id = $1`, ghost); n != 0 {
		t.Errorf("%d dangling follow rows for an unknown id", n)
	}
	first, err := db.Follow(t.Context(), me, them)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.Follow(t.Context(), me, them)
	if err != nil || !second.Since.Equal(first.Since) {
		t.Errorf("repeat follow = %+v, %v, want the first since %v", second, err, first.Since)
	}
}
