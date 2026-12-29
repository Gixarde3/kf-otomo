// Follows: the asymmetric social relation, additive to the friendship model in
// friends.go and independent of it.
//
// A follow is one direction — a row from follower to followee — so "X follows Y" and "Y
// follows X" are two rows and either may exist alone. There is no state and no consent:
// following is a write the follower makes on their own, which is why there is no request,
// no accept, no decline and no limit. Unfollowing deletes the row, in one direction only.
//
// Blocks win over follows. A block in either direction stops a follow from being created
// (ErrBlocked, checked in the same transaction as the write, under both players' profile
// locks, so a block that commits concurrently cannot be overtaken) and hides the other
// player from both lists and both counts. It does not delete the follow rows: a block is a
// visibility rule over a relation the follower chose, and undoing it should put the list
// back the way it was rather than silently forget who they followed. The predicate is
// blockedEither's, stated once here in the set form the lists can use.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Follow is one entry in a follow list: the other player, with the public name a client
// renders, and Since, when the follow was made.
type Follow struct {
	PlayerID      string
	DisplayName   string
	Discriminator int
	Since         time.Time
}

// blockedEitherSQL is blockedEither (friends.go) in the form a list query can use. A list
// cannot ask one pair at a time, but the rule must not be restated a second time: this is
// the same two-way test, and the queries below splice it in with the column holding the
// other player's id. $1 is the viewer in every query that uses it.
func blockedEitherSQL(other string) string {
	return fmt.Sprintf(`NOT EXISTS (
	           SELECT 1 FROM block b
	            WHERE (b.blocker = $1 AND b.blocked = %[1]s)
	               OR (b.blocker = %[1]s AND b.blocked = $1))`, other)
}

// Follow makes follower follow followee, and is idempotent: following someone already
// followed inserts nothing, answers the same row and is not an error. It is
// ErrTargetIsYourself for a self-follow, ErrBlocked when either has blocked the other,
// ErrProfileNotFound when follower has no profile and ErrPlayerNotFound when followee has
// none.
func (d *DB) Follow(ctx context.Context, follower, followee string) (Follow, error) {
	if follower == followee {
		return Follow{}, ErrTargetIsYourself
	}
	var them Follow
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		_, other, err := lockPlayers(ctx, tx, follower, followee)
		if err != nil {
			return err
		}
		them = Follow{PlayerID: other.PlayerID, DisplayName: other.DisplayName, Discriminator: other.Discriminator}
		// The same lock order as every friend change, so a block and a follow that race
		// for the same pair cannot both commit their check.
		blocked, err := blockedEither(ctx, tx, follower, followee)
		if err != nil {
			return err
		}
		if blocked {
			return ErrBlocked
		}
		// The primary key is the idempotency rule: a second follow inserts nothing. The
		// created_at is then read back, so a client that repeats the tap is told the same
		// "since" as the first time rather than a new one.
		if _, err := tx.Exec(ctx,
			`INSERT INTO player_follow (follower_id, followee_id) VALUES ($1, $2)
			 ON CONFLICT (follower_id, followee_id) DO NOTHING`, follower, followee); err != nil {
			return fmt.Errorf("store: write follow: %w", err)
		}
		if err := tx.QueryRow(ctx,
			`SELECT created_at FROM player_follow WHERE follower_id = $1 AND followee_id = $2`,
			follower, followee).Scan(&them.Since); err != nil {
			return fmt.Errorf("store: read follow: %w", err)
		}
		return nil
	})
	if err != nil {
		return Follow{}, err
	}
	return them, nil
}

// Unfollow removes follower's follow of followee, and is idempotent: unfollowing someone
// not followed deletes nothing and is not an error. It needs no profile for either
// player, because it creates nothing; a stale id is a no-op. It cannot touch a follow in
// the other direction: follower and followee are not interchangeable.
func (d *DB) Unfollow(ctx context.Context, follower, followee string) error {
	if _, err := d.Pool.Exec(ctx,
		`DELETE FROM player_follow WHERE follower_id = $1 AND followee_id = $2`, follower, followee); err != nil {
		return fmt.Errorf("store: delete follow: %w", err)
	}
	return nil
}

// ListFollowing returns the players player follows, with their public names, most
// recently followed first. A player either side has blocked is left out — see the package
// comment on why it is hidden rather than deleted.
func (d *DB) ListFollowing(ctx context.Context, player string) ([]Follow, error) {
	return d.queryFollows(ctx,
		`SELECT p.player_id::text, p.display_name, p.discriminator, f.created_at
		   FROM player_follow f
		   JOIN player_profile p ON p.player_id = f.followee_id
		  WHERE f.follower_id = $1
		    AND `+blockedEitherSQL("f.followee_id")+`
		  ORDER BY f.created_at DESC, p.player_id`, player)
}

// ListFollowers returns the players who follow player, with their public names, most
// recent follow first, and with the same block filter: a blocked player is not listed as
// a follower either.
func (d *DB) ListFollowers(ctx context.Context, player string) ([]Follow, error) {
	return d.queryFollows(ctx,
		`SELECT p.player_id::text, p.display_name, p.discriminator, f.created_at
		   FROM player_follow f
		   JOIN player_profile p ON p.player_id = f.follower_id
		  WHERE f.followee_id = $1
		    AND `+blockedEitherSQL("f.follower_id")+`
		  ORDER BY f.created_at DESC, p.player_id`, player)
}

// queryFollows runs one of the two list queries, which differ only in direction.
func (d *DB) queryFollows(ctx context.Context, query, player string) ([]Follow, error) {
	rows, err := d.Pool.Query(ctx, query, player)
	if err != nil {
		return nil, fmt.Errorf("store: list follows: %w", err)
	}
	defer rows.Close()
	out := []Follow{}
	for rows.Next() {
		var f Follow
		if err := rows.Scan(&f.PlayerID, &f.DisplayName, &f.Discriminator, &f.Since); err != nil {
			return nil, fmt.Errorf("store: read follow: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FollowCounts is how many players follow player, and how many player follows. Both counts
// apply the block filter the lists apply, so a count agrees with the list it counts: a
// client is never told there are entries it will not be shown.
func (d *DB) FollowCounts(ctx context.Context, player string) (followers, following int, err error) {
	err = d.Pool.QueryRow(ctx,
		`SELECT (SELECT count(*)::int
		           FROM player_follow f
		           JOIN player_profile p ON p.player_id = f.follower_id
		          WHERE f.followee_id = $1
		            AND `+blockedEitherSQL("f.follower_id")+`),
		        (SELECT count(*)::int
		           FROM player_follow f
		           JOIN player_profile p ON p.player_id = f.followee_id
		          WHERE f.follower_id = $1
		            AND `+blockedEitherSQL("f.followee_id")+`)`,
		player).Scan(&followers, &following)
	if err != nil {
		return 0, 0, fmt.Errorf("store: count follows: %w", err)
	}
	return followers, following, nil
}
