// Friend invitations: a code a player shares that makes the redeemer and the sharer
// friends at once. Both consented, one by sharing and one by redeeming, so there is no
// request to accept.
//
// Redeeming takes the same lock friend changes take, both profile rows lower id first
// (lockPlayers), and then the invite row. Every friend change between the same two players
// is therefore serialised with a redeem, and so are all redeems of one owner's code, which is
// how "max_redemptions: 1, two redeemers at once" ends with exactly one friendship. Rotating
// locks the owner's profile row, so a rotate and a redeem cannot interleave either.
package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

// ErrFriendInviteNotFound is a code that does not exist, was rotated away, has expired or has been
// redeemed as often as the policy allows. One error for all four, so a caller learns nothing
// about which.
var ErrFriendInviteNotFound = errors.New("store: no such friend invite")

// FriendInvite codes: FriendInviteCodeLength characters of an alphabet without 0, O, 1, I and L, 31
// symbols, about 59 bits. Short enough to type, too long to guess at a rate limited to a
// handful of attempts an hour. The alphabet is also the CHECK in migration 00012.
const (
	FriendInviteCodeLength   = 12
	friendInviteCodeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"
)

// FriendInvite is a player's current friend invitation (parties have their own Invite).
type FriendInvite struct {
	Code        string
	CreatedAt   time.Time
	Redemptions int
}

// NormalizeFriendInviteCode returns the canonical form of a typed code: upper-cased, with spaces
// and hyphens removed so "abcd-efgh-jkmn" works. ok is false when what remains cannot be a
// code, which the caller answers exactly like an unknown one.
func NormalizeFriendInviteCode(raw string) (string, bool) {
	code := strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(raw)))
	if len(code) != FriendInviteCodeLength {
		return "", false
	}
	for _, c := range code {
		if !strings.ContainsRune(friendInviteCodeAlphabet, c) {
			return "", false
		}
	}
	return code, true
}

// newFriendInviteCode draws a code from crypto/rand. Bytes at or above 248 (8 x 31) are discarded
// so every symbol is equally likely.
func newFriendInviteCode() (string, error) {
	out := make([]byte, 0, FriendInviteCodeLength)
	buf := make([]byte, 32)
	for len(out) < FriendInviteCodeLength {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("store: draw invite code: %w", err)
		}
		for _, b := range buf {
			if b >= 248 {
				continue
			}
			out = append(out, friendInviteCodeAlphabet[int(b)%len(friendInviteCodeAlphabet)])
			if len(out) == FriendInviteCodeLength {
				break
			}
		}
	}
	return string(out), nil
}

// ttlSeconds is the SQL argument for a ttl: 0 means the code never expires.
func ttlSeconds(ttl time.Duration) float64 { return ttl.Seconds() }

// lockOwner locks the profile row of player, the lock every invite change by its owner
// takes, and is ErrProfileNotFound when there is none.
func lockOwner(ctx context.Context, tx pgx.Tx, player string) error {
	var id string
	err := tx.QueryRow(ctx,
		`SELECT player_id::text FROM player_profile WHERE player_id = $1 FOR UPDATE`, player).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrProfileNotFound
	}
	if err != nil {
		return fmt.Errorf("store: lock profile: %w", err)
	}
	return nil
}

// insertFriendInvite gives player a new code, retrying on the astronomically unlikely collision.
func insertFriendInvite(ctx context.Context, tx pgx.Tx, player string) (FriendInvite, error) {
	for range 5 {
		code, err := newFriendInviteCode()
		if err != nil {
			return FriendInvite{}, err
		}
		var inv FriendInvite
		err = tx.QueryRow(ctx,
			`INSERT INTO friend_invite (owner_id, code) VALUES ($1, $2)
			 ON CONFLICT DO NOTHING RETURNING code, created_at, redemptions`, player, code).
			Scan(&inv.Code, &inv.CreatedAt, &inv.Redemptions)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return FriendInvite{}, fmt.Errorf("store: write invite: %w", err)
		}
		return inv, nil
	}
	return FriendInvite{}, errors.New("store: could not find an unused invite code")
}

// GetFriendInvite returns player's one invitation, creating it on the first read. A code older than
// ttl (0 for no expiry) is replaced, because an expired code shown to its owner is a dead end.
// A code that has reached its redemption cap is returned as it is, redemptions and all, so the
// owner can see it is used up and rotate it. It is ErrProfileNotFound when player has no
// profile.
func (d *DB) GetFriendInvite(ctx context.Context, player string, ttl time.Duration) (FriendInvite, error) {
	var inv FriendInvite
	// The common read: a live code. No transaction, no lock.
	err := d.Pool.QueryRow(ctx,
		`SELECT code, created_at, redemptions FROM friend_invite
		  WHERE owner_id = $1 AND ($2::float8 = 0 OR created_at + make_interval(secs => $2::float8) > now())`,
		player, ttlSeconds(ttl)).Scan(&inv.Code, &inv.CreatedAt, &inv.Redemptions)
	if err == nil {
		return inv, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return FriendInvite{}, fmt.Errorf("store: read invite: %w", err)
	}

	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if err := lockOwner(ctx, tx, player); err != nil {
			return err
		}
		// Whoever held the lock first may already have made one.
		err := tx.QueryRow(ctx,
			`SELECT code, created_at, redemptions FROM friend_invite
			  WHERE owner_id = $1 AND ($2::float8 = 0 OR created_at + make_interval(secs => $2::float8) > now())`,
			player, ttlSeconds(ttl)).Scan(&inv.Code, &inv.CreatedAt, &inv.Redemptions)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: read invite: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM friend_invite WHERE owner_id = $1`, player); err != nil {
			return fmt.Errorf("store: drop expired invite: %w", err)
		}
		inv, err = insertFriendInvite(ctx, tx, player)
		return err
	})
	return inv, err
}

// RotateFriendInvite revokes player's code and issues a new one. The old code stops working at
// once. It is ErrProfileNotFound when player has no profile.
func (d *DB) RotateFriendInvite(ctx context.Context, player string) (FriendInvite, error) {
	var inv FriendInvite
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if err := lockOwner(ctx, tx, player); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM friend_invite WHERE owner_id = $1`, player); err != nil {
			return fmt.Errorf("store: revoke invite: %w", err)
		}
		var err error
		inv, err = insertFriendInvite(ctx, tx, player)
		return err
	})
	return inv, err
}

// RedeemFriendInvite makes redeemer and the code's owner friends, accepted in both directions, and
// clears the request pending between them (a friendship is one row, so a pending request
// becomes the accepted friendship). It returns the owner as redeemer's friend entry and one
// friend.accepted notice for each of the two players.
//
// ttl and maxRedemptions are the policy (0 for none); maxFriends is the friend limit. The
// answers, in the order they are decided: ErrFriendInviteNotFound for an unknown or revoked code,
// ErrTargetIsYourself for your own, the friendship as it stands when they are already friends
// (so a retried redeem is a success, however many redemptions the code has left),
// ErrFriendInviteNotFound again for an expired or used-up code, ErrBlocked when either blocked the
// other, ErrFriendLimit when either is at the limit, and ErrProfileNotFound when redeemer has
// no profile.
func (d *DB) RedeemFriendInvite(ctx context.Context, redeemer, code string, ttl time.Duration, maxRedemptions, maxFriends int) (Friend, []Notice, error) {
	var owner string
	err := d.Pool.QueryRow(ctx, `SELECT owner_id::text FROM friend_invite WHERE code = $1`, code).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return Friend{}, nil, ErrFriendInviteNotFound
	}
	if err != nil {
		return Friend{}, nil, fmt.Errorf("store: find invite: %w", err)
	}
	if owner == redeemer {
		return Friend{}, nil, ErrTargetIsYourself
	}

	var (
		friend  Friend
		notices []Notice
	)
	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		me, them, err := lockPlayers(ctx, tx, redeemer, owner)
		if errors.Is(err, ErrPlayerNotFound) {
			return ErrFriendInviteNotFound
		}
		if err != nil {
			return err
		}
		// With both profiles locked, read the invite again: it may have been rotated, or
		// used up, while this call waited for the lock.
		var (
			redemptions int
			usable      bool
		)
		err = tx.QueryRow(ctx,
			`SELECT redemptions, ($3::float8 = 0 OR created_at + make_interval(secs => $3::float8) > now())
			        AND ($4::int = 0 OR redemptions < $4::int)
			   FROM friend_invite WHERE code = $1 AND owner_id = $2 FOR UPDATE`,
			code, owner, ttlSeconds(ttl), maxRedemptions).Scan(&redemptions, &usable)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFriendInviteNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock invite: %w", err)
		}

		state, _, exists, err := friendRow(ctx, tx, redeemer, owner)
		if err != nil {
			return err
		}
		if exists && state == FriendAccepted {
			friend, err = friendEntry(ctx, tx, redeemer, owner)
			return err
		}
		if !usable {
			return ErrFriendInviteNotFound
		}
		if blocked, err := blockedEither(ctx, tx, redeemer, owner); err != nil {
			return err
		} else if blocked {
			return ErrBlocked
		}
		if err := underLimit(ctx, tx, maxFriends, redeemer, owner); err != nil {
			return err
		}

		lo, hi := pair(redeemer, owner)
		if _, err := tx.Exec(ctx,
			`INSERT INTO friendship (player_lo, player_hi, state, requested_by) VALUES ($1, $2, 'accepted', $3)
			 ON CONFLICT (player_lo, player_hi) DO UPDATE SET state = 'accepted'`,
			lo, hi, owner); err != nil {
			return fmt.Errorf("store: write friendship: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE friend_invite SET redemptions = redemptions + 1 WHERE code = $1`, code); err != nil {
			return fmt.Errorf("store: count redemption: %w", err)
		}
		friend, err = friendEntry(ctx, tx, redeemer, owner)
		if err != nil {
			return err
		}
		notices = []Notice{
			friendNotice(owner, events.TypeFriendAccepted, me),
			friendNotice(redeemer, events.TypeFriendAccepted, them),
		}
		return nil
	})
	if err != nil {
		return Friend{}, nil, err
	}
	return friend, notices, nil
}

// friendEntry reads other as player's accepted friend, the way ListFriends returns one: the
// public name, since when, and the size of the party they are in.
func friendEntry(ctx context.Context, tx pgx.Tx, player, other string) (Friend, error) {
	lo, hi := pair(player, other)
	var f Friend
	err := tx.QueryRow(ctx,
		`SELECT p.player_id::text, p.display_name, p.discriminator, f.state, f.requested_by::text, f.created_at,
		        COALESCE(ps.size, 0), COALESCE(ps.max_size, 0)
		   FROM friendship f
		   JOIN player_profile p ON p.player_id = $3
		   LEFT JOIN LATERAL (
		        SELECT count(*)::int AS size, pa.max_size::int AS max_size
		          FROM party_member mine
		          JOIN party pa ON pa.party_id = mine.party_id
		          JOIN party_member m ON m.party_id = mine.party_id
		         WHERE mine.player_id = p.player_id
		         GROUP BY pa.max_size) ps ON true
		  WHERE f.player_lo = $1 AND f.player_hi = $2`, lo, hi, other).
		Scan(&f.PlayerID, &f.DisplayName, &f.Discriminator, &f.State, &f.RequestedBy, &f.Since,
			&f.PartySize, &f.PartyMax)
	if err != nil {
		return Friend{}, fmt.Errorf("store: read friend: %w", err)
	}
	return f, nil
}
