// Profiles: a player's public identity (SE-2; design/04-session-minimal.md
// SES-B1 and SES-B2).
//
// A profile is created once, on the first POST /me/init, with a provisional name and a
// random discriminator. Names are unique on (lower(display_name), discriminator), so both
// creating a profile and renaming one can collide with another player. Each collision is
// a unique violation that is retried with a new discriminator, a bounded number of times.
package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"uuid"
)

// discriminatorAttempts bounds the retries on a name collision. A name held by thousands
// of players could in theory keep colliding; after this many tries the caller is told the
// name is unavailable rather than looping.
const discriminatorAttempts = 10

// The largest discriminator. The column's CHECK is 1 to 9999, shown as four digits.
const maxDiscriminator = 9999

var (
	// ErrProfileNotFound: the player has no profile yet. They must call POST /me/init.
	ErrProfileNotFound = errors.New("store: profile not found")

	// ErrNameUnavailable: every discriminator tried for the name was taken.
	ErrNameUnavailable = errors.New("store: no free discriminator for that name")

	// ErrNameTaken: names.unique is on and another player already holds the bare name.
	ErrNameTaken = errors.New("store: display name is held by another player")
)

// RenameTooSoonError is a rename inside the cooldown. RetryAt is when the next rename is
// allowed, taken from the database clock so every Session instance agrees on it.
type RenameTooSoonError struct {
	RetryAt time.Time
}

func (e *RenameTooSoonError) Error() string {
	return fmt.Sprintf("store: rename not allowed until %s", e.RetryAt.Format(time.RFC3339))
}

// Profile is one player_profile row.
type Profile struct {
	PlayerID      uuid.UUID
	DisplayName   string
	Discriminator int
	// CreatedAt is when POST /me/init made the row. GetProfile and InitProfile fill it; a
	// Profile returned by RenameProfile or a list row does not carry it.
	CreatedAt time.Time
	// NameChangedAt is the last rename, or nil when the player still has the name
	// POST /me/init gave them.
	NameChangedAt *time.Time
	// Ext is the player's instance-declared extension fields (design/28-extensions.md):
	// the `ext` column as its JSON text, `{}` when nothing has been written. It is stored
	// rather than typed because its shape is the instance's, not otomo's (internal/ext).
	Ext []byte
	// Renamed is set only by RenameProfile and RenameProfileUnique: true when the rename
	// changed the row, false when the name asked for was already the player's and nothing
	// was written. It tells the caller whether a profile.renamed event is owed.
	Renamed bool
}

// randomDiscriminator picks a discriminator uniformly from the allowed range. It is not
// secret, so math/rand is enough. It is a variable so a test can force a collision.
var randomDiscriminator = func() int {
	return 1 + rand.IntN(maxDiscriminator)
}

// InitProfile returns the player's profile, creating it first if they have none. It is
// safe to call any number of times, from any number of requests at once.
//
// The insert is ON CONFLICT (player_id) DO NOTHING, so of several concurrent first calls
// exactly one inserts. The others wait for that insert to commit, insert nothing, and
// read the row it wrote. A unique violation can then only be the name index: another
// player already holds that name with that discriminator, and the insert is retried with
// a fresh provisional name and discriminator.
//
// created reports whether this call made the row.
func (d *DB) InitProfile(ctx context.Context, playerID uuid.UUID, provisional func() string) (p Profile, created bool, err error) {
	for range discriminatorAttempts {
		name, disc := provisional(), randomDiscriminator()

		var createdAt time.Time
		err := d.Pool.QueryRow(ctx,
			`INSERT INTO player_profile (player_id, display_name, discriminator)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (player_id) DO NOTHING
			 RETURNING created_at`,
			playerID.String(), name, disc).Scan(&createdAt)
		switch {
		case err == nil:
			return Profile{PlayerID: playerID, DisplayName: name, Discriminator: disc, CreatedAt: createdAt, Ext: []byte("{}")}, true, nil
		case errors.Is(err, pgx.ErrNoRows):
			// The player already had a profile, or a concurrent call just made it.
			p, err := d.GetProfile(ctx, playerID)
			return p, false, err
		case isUniqueViolation(err):
			continue
		default:
			return Profile{}, false, fmt.Errorf("store: insert profile: %w", err)
		}
	}
	return Profile{}, false, ErrNameUnavailable
}

// GetProfile reads the player's profile, or returns ErrProfileNotFound.
func (d *DB) GetProfile(ctx context.Context, playerID uuid.UUID) (Profile, error) {
	p := Profile{PlayerID: playerID}
	var disc int16
	err := d.Pool.QueryRow(ctx,
		`SELECT display_name, discriminator, created_at, name_changed_at, ext
		   FROM player_profile WHERE player_id = $1`,
		playerID.String()).Scan(&p.DisplayName, &disc, &p.CreatedAt, &p.NameChangedAt, &p.Ext)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, ErrProfileNotFound
	}
	if err != nil {
		return Profile{}, fmt.Errorf("store: read profile: %w", err)
	}
	p.Discriminator = int(disc)
	return p, nil
}

// RenameProfile gives the player a new display name, which the caller has already
// checked against the name rules.
//
// The row is locked first, so two renames by one player cannot both pass the cooldown
// check. The player keeps their discriminator when the new name is free with it, and gets
// a random one otherwise. Each attempt runs in a savepoint, because a unique violation
// aborts the transaction it happens in.
//
// A name identical to the current one changes nothing and does not start the cooldown.
// A change of case only ("tanuki" to "Tanuki") is a real rename.
func (d *DB) RenameProfile(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration) (Profile, error) {
	return d.rename(ctx, playerID, name, cooldown, false)
}

// nameKeySQL is the comparison key for a bare display name: Unicode NFC, then lower case. It
// is computed by Postgres on both sides of every comparison, and the expression index
// player_name_key_idx (migration 00013) is built on the same text, so the key cannot drift
// between the stored name and the one being checked. lower() is Postgres' simple case mapping
// (no full folding: "ß" and "SS" differ), like the reserved list's strings.EqualFold.
const nameKeySQL = `lower(normalize(%s, NFC))`

// nameLockClass is the first key of the two-key advisory lock below. It namespaces the lock so
// it cannot meet another feature's single-key advisory locks.
const nameLockClass = 0x6e616d65 // "name"

// RenameProfileUnique is RenameProfile for a `names.unique` policy: it refuses with
// ErrNameTaken when another player already holds the bare name, compared as nameKeySQL does
// (so "Tanuki", "tanuki" and a decomposed-accent spelling are one name).
//
// Race safety. A unique index cannot be conditional on a policy flag, so the rename
// transaction serialises on the name: after the player's own row is locked and the cooldown is
// checked, it takes pg_advisory_xact_lock(nameLockClass, hashtext(key)) and only then looks
// for another holder. Two renames to the same key queue on the lock; the second one starts its
// existence query (a fresh READ COMMITTED snapshot) after the first has committed, so it sees
// the first's row and is refused. The lock is released at commit or rollback. A hash collision
// only makes two different names wait for each other. Renames to different names never wait,
// and the lock is not taken at all when the policy is off.
//
// A rename that keeps the caller's own name, or changes only its case or normalisation form,
// is not a clash: the check excludes the caller's own row.
func (d *DB) RenameProfileUnique(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration) (Profile, error) {
	return d.rename(ctx, playerID, name, cooldown, true)
}

// NameCheck is what GET /names/check learns about a name that already passed the name rules.
type NameCheck struct {
	// Same: the name is the caller's current one, so a rename to it changes nothing and is
	// always allowed.
	Same bool
	// RetryAt is when the cooldown ends, nil when the caller may rename now.
	RetryAt *time.Time
	// Taken: unique was asked for and another player holds the bare name.
	Taken bool
}

// CheckName reads, without locking or writing, what a rename of playerID to name would meet:
// the same checks RenameProfileUnique (or RenameProfile, when unique is false) makes, in the
// same order. It is advisory: a name free now can be taken before the rename, and the rename
// is what decides.
func (d *DB) CheckName(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration, unique bool) (NameCheck, error) {
	var cur string
	var retryAt *time.Time
	err := d.Pool.QueryRow(ctx,
		`SELECT display_name,
		        CASE WHEN name_changed_at + make_interval(secs => $2) > now()
		             THEN name_changed_at + make_interval(secs => $2) END
		   FROM player_profile WHERE player_id = $1`,
		playerID.String(), cooldown.Seconds()).Scan(&cur, &retryAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return NameCheck{}, ErrProfileNotFound
	}
	if err != nil {
		return NameCheck{}, fmt.Errorf("store: read profile for name check: %w", err)
	}
	if name == cur {
		return NameCheck{Same: true}, nil
	}
	out := NameCheck{RetryAt: retryAt}
	if retryAt != nil || !unique {
		return out, nil
	}
	out.Taken, err = nameHeld(ctx, d.Pool, name, playerID)
	if err != nil {
		return NameCheck{}, err
	}
	return out, nil
}

// nameHeld reports whether a player other than except holds the bare name (by nameKeySQL).
func nameHeld(ctx context.Context, q querier, name string, except uuid.UUID) (bool, error) {
	var held bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM player_profile
		                 WHERE `+fmt.Sprintf(nameKeySQL, "display_name")+` = `+fmt.Sprintf(nameKeySQL, "$1::text")+`
		                   AND player_id <> $2)`,
		name, except.String()).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("store: look up display name: %w", err)
	}
	return held, nil
}

// rename is RenameProfile and RenameProfileUnique: one transaction, with the bare-name lock and
// check added when unique is set.
func (d *DB) rename(ctx context.Context, playerID uuid.UUID, name string, cooldown time.Duration, unique bool) (Profile, error) {
	var out Profile
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		cur := Profile{PlayerID: playerID}
		var disc int16
		var retryAt *time.Time
		err := tx.QueryRow(ctx,
			`SELECT display_name, discriminator, name_changed_at,
			        CASE WHEN name_changed_at + make_interval(secs => $2) > now()
			             THEN name_changed_at + make_interval(secs => $2) END,
			        ext
			   FROM player_profile WHERE player_id = $1
			    FOR UPDATE`,
			playerID.String(), cooldown.Seconds()).Scan(&cur.DisplayName, &disc, &cur.NameChangedAt, &retryAt, &cur.Ext)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProfileNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock profile: %w", err)
		}
		cur.Discriminator = int(disc)

		if name == cur.DisplayName {
			out = cur
			return nil
		}
		if retryAt != nil {
			return &RenameTooSoonError{RetryAt: *retryAt}
		}

		if unique {
			if _, err := tx.Exec(ctx,
				`SELECT pg_advisory_xact_lock($1, hashtext(`+fmt.Sprintf(nameKeySQL, "$2::text")+`))`,
				int32(nameLockClass), name); err != nil {
				return fmt.Errorf("store: lock display name: %w", err)
			}
			held, err := nameHeld(ctx, tx, name, playerID)
			if err != nil {
				return err
			}
			if held {
				return ErrNameTaken
			}
		}

		next := cur.Discriminator
		for range discriminatorAttempts {
			var changedAt time.Time
			err := savepoint(ctx, tx, func(sp pgx.Tx) error {
				return sp.QueryRow(ctx,
					`UPDATE player_profile
					    SET display_name = $2, discriminator = $3,
					        name_changed_at = now(), updated_at = now()
					  WHERE player_id = $1
					RETURNING name_changed_at`,
					playerID.String(), name, next).Scan(&changedAt)
			})
			if isUniqueViolation(err) {
				next = randomDiscriminator()
				continue
			}
			if err != nil {
				return fmt.Errorf("store: rename profile: %w", err)
			}
			out = Profile{PlayerID: playerID, DisplayName: name, Discriminator: next, NameChangedAt: &changedAt, Ext: cur.Ext, Renamed: true}
			return nil
		}
		return ErrNameUnavailable
	})
	if err != nil {
		return Profile{}, err
	}
	return out, nil
}

// savepoint runs fn in a nested transaction (a SAVEPOINT), so a statement that fails
// inside it can be rolled back without aborting tx.
func savepoint(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(sp); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}

// isUniqueViolation reports whether err is Postgres' unique_violation (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
