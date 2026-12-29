// A player's age and consent state (design/41-player-data-rights.md §3).
//
// The state is what a game has established about a player: unknown (the default, and what
// every player had before this table), minor, or verified_adult; and, for a minor, whether
// someone with the standing to do so has consented, who and when. Session stores it because
// it is profile data; chat and the economy read it on Session's internal listener and decide
// their own limits from it, each by its own configuration.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// The three age states.
const (
	AgeUnknown       = "unknown"
	AgeMinor         = "minor"
	AgeVerifiedAdult = "verified_adult"
)

// Who wrote a state.
const (
	SetByPlayer     = "player"
	SetByGameServer = "game_server"
	SetByStaff      = "staff"
)

// Who may grant consent.
const (
	ConsentGuardian   = "guardian"
	ConsentPlatform   = "platform"
	ConsentStaff      = "staff"
	ConsentGameServer = "game_server"
)

// ValidAgeState reports whether s is one of the three states.
func ValidAgeState(s string) bool {
	return s == AgeUnknown || s == AgeMinor || s == AgeVerifiedAdult
}

// ValidConsentBy reports whether s names a party that may grant consent.
func ValidConsentBy(s string) bool {
	switch s {
	case ConsentGuardian, ConsentPlatform, ConsentStaff, ConsentGameServer:
		return true
	}
	return false
}

// Age is one player's state. A player with no row reads as the zero state: unknown, no
// consent, SetBy and UpdatedAt empty.
type Age struct {
	PlayerID       uuid.UUID
	State          string
	SetBy          string
	ConsentGranted bool
	ConsentBy      string
	ConsentAt      *time.Time
	UpdatedAt      *time.Time
}

// Restricted is the one fact the consumers act on: a minor nobody has consented for.
func (a Age) Restricted() bool { return a.State == AgeMinor && !a.ConsentGranted }

// AgeChange is a write. Consent nil leaves consent as it is; a non-nil Consent with
// Granted false withdraws it.
type AgeChange struct {
	State   string
	SetBy   string
	Consent *ConsentChange
}

// ConsentChange grants or withdraws consent. By is required when Granted.
type ConsentChange struct {
	Granted bool
	By      string
}

// ErrInvalidAge is returned for a state, writer or consent party outside the lists above.
var ErrInvalidAge = errors.New("store: invalid age state")

// GetAge reads a player's state; a player with no row is unknown.
func (d *DB) GetAge(ctx context.Context, playerID uuid.UUID) (Age, error) {
	a := Age{PlayerID: playerID, State: AgeUnknown}
	var (
		consentBy *string
		updated   time.Time
	)
	err := d.Pool.QueryRow(ctx, `
		SELECT age_state, set_by, consent_granted, consent_by, consent_at, updated_at
		  FROM player_age WHERE player_id = $1::uuid`, playerID.String()).
		Scan(&a.State, &a.SetBy, &a.ConsentGranted, &consentBy, &a.ConsentAt, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return Age{}, fmt.Errorf("store: get age: %w", err)
	}
	if consentBy != nil {
		a.ConsentBy = *consentBy
	}
	a.UpdatedAt = &updated
	return a, nil
}

// SetAge writes a player's state and returns it as stored. Moving to any state other than
// minor clears consent, which only means something for a minor; a consent change on a
// player who is not (or not becoming) a minor is refused as ErrInvalidAge.
func (d *DB) SetAge(ctx context.Context, playerID uuid.UUID, c AgeChange) (Age, error) {
	return d.setAge(ctx, playerID, c, nil)
}

// SetAgeAudited is SetAge with a staff audit row written in the same transaction.
func (d *DB) SetAgeAudited(ctx context.Context, playerID uuid.UUID, c AgeChange, e Entry) (Age, error) {
	return d.setAge(ctx, playerID, c, &e)
}

func (d *DB) setAge(ctx context.Context, playerID uuid.UUID, c AgeChange, audit *Entry) (Age, error) {
	if !ValidAgeState(c.State) {
		return Age{}, ErrInvalidAge
	}
	switch c.SetBy {
	case SetByPlayer, SetByGameServer, SetByStaff:
	default:
		return Age{}, ErrInvalidAge
	}
	if c.Consent != nil {
		if c.State != AgeMinor {
			return Age{}, ErrInvalidAge
		}
		if c.Consent.Granted && !ValidConsentBy(c.Consent.By) {
			return Age{}, ErrInvalidAge
		}
	}

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return Age{}, fmt.Errorf("store: set age: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The current consent, kept when the change does not mention it and the player stays a minor.
	var (
		granted bool
		by      *string
		at      *time.Time
	)
	err = tx.QueryRow(ctx, `SELECT consent_granted, consent_by, consent_at FROM player_age
		WHERE player_id = $1::uuid FOR UPDATE`, playerID.String()).Scan(&granted, &by, &at)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Age{}, fmt.Errorf("store: set age: read: %w", err)
	}
	switch {
	case c.State != AgeMinor:
		granted, by, at = false, nil, nil
	case c.Consent != nil && c.Consent.Granted:
		now := time.Now().UTC()
		who := c.Consent.By
		granted, by, at = true, &who, &now
	case c.Consent != nil:
		granted, by, at = false, nil, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO player_age (player_id, age_state, set_by, consent_granted, consent_by, consent_at, updated_at)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, now())
		ON CONFLICT (player_id) DO UPDATE SET
		    age_state = EXCLUDED.age_state, set_by = EXCLUDED.set_by,
		    consent_granted = EXCLUDED.consent_granted, consent_by = EXCLUDED.consent_by,
		    consent_at = EXCLUDED.consent_at, updated_at = now()`,
		playerID.String(), c.State, c.SetBy, granted, by, at); err != nil {
		return Age{}, fmt.Errorf("store: set age: write: %w", err)
	}
	if audit != nil {
		if err := WriteAudit(ctx, tx, *audit); err != nil {
			return Age{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Age{}, fmt.Errorf("store: set age: commit: %w", err)
	}
	return d.GetAge(ctx, playerID)
}

// EraseAge deletes the player's state; it reports the rows removed (0 or 1).
func (d *DB) EraseAge(ctx context.Context, playerID uuid.UUID) (int64, error) {
	tag, err := d.Pool.Exec(ctx, `DELETE FROM player_age WHERE player_id = $1::uuid`, playerID.String())
	if err != nil {
		return 0, fmt.Errorf("store: erase age: %w", err)
	}
	return tag.RowsAffected(), nil
}
