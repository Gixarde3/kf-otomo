// Loadouts: a player's equipped selection, stored whole (LO-2; the document's
// shape is internal/loadout/schema/loadout.v1.schema.json).
//
// Postgres is the source of truth. A write is a compare-and-set on the revision: the
// caller says which revision it last read, and the write lands only if that is still the
// current one. Two writers that read the same revision therefore cannot both succeed; the
// loser is told what the document is now so it can read, redo its change and try again.
// The store does not validate the document against the schema (that is the validator's
// job); it only requires a JSON object.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// ErrLoadoutNotFound: the player has no loadout stored for that schema version. For a
// read it means "nothing saved yet". For a write that named a revision it means the
// caller is working from a document that is not there.
var ErrLoadoutNotFound = errors.New("store: loadout not found")

// LoadoutConflictError is a write made against a revision that is no longer current, or a
// first save when a loadout already exists. Current is what is stored now, so the API can
// answer 409 with the current document and the client can start from it.
type LoadoutConflictError struct {
	Current Loadout
}

func (e *LoadoutConflictError) Error() string {
	return fmt.Sprintf("store: stale loadout revision; the loadout is at %d", e.Current.Revision)
}

// Loadout is one player_loadout row.
type Loadout struct {
	PlayerID      uuid.UUID
	SchemaVersion int
	// Document is the stored JSON. Postgres keeps jsonb in its own normal form, so key
	// order and whitespace can differ from what was submitted; the content is the same.
	// Its "revision" member always equals Revision.
	Document  json.RawMessage
	Revision  int
	UpdatedAt time.Time
}

// GetLoadout returns the player's loadout for one schema version, or ErrLoadoutNotFound.
func (d *DB) GetLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion int) (Loadout, error) {
	l := Loadout{PlayerID: playerID, SchemaVersion: schemaVersion}
	err := d.Pool.QueryRow(ctx,
		`SELECT document, revision, updated_at
		   FROM player_loadout
		  WHERE player_id = $1 AND schema_version = $2`,
		playerID.String(), schemaVersion).Scan(&l.Document, &l.Revision, &l.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Loadout{}, ErrLoadoutNotFound
	}
	if err != nil {
		return Loadout{}, fmt.Errorf("store: read loadout: %w", err)
	}
	return l, nil
}

// PutLoadout stores document as the player's loadout, provided expectedRevision is the
// revision currently stored. Pass 0 for a first save, meaning "I expect no loadout yet";
// the stored revision then becomes 1. Every later save passes the revision it read and
// stores one more.
//
// The comparison and the write are one UPDATE, so of several writers holding the same
// revision exactly one succeeds. The others get a *LoadoutConflictError carrying the
// loadout as it is now (read just after the failed write, so a third writer may already
// have moved it on). A save that names a revision for a loadout that does not exist gets
// ErrLoadoutNotFound.
//
// The "revision" member inside document is replaced with the stored revision, so a client
// cannot make the document claim a revision it was not given.
//
// Each save that lands is audited: one audit_log row, written in the same
// transaction as the write, so the log never names a change that was rolled back and a
// change never lacks its row. The actor is the player, since a player saves their own
// loadout; a staff edit would need to name its own actor. A refused write changes nothing
// and writes no row. The row records who, which schema version, the revision before and
// after, and nothing of the document itself: the log is read by staff and should not
// carry a copy of every player's loadout.
func (d *DB) PutLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion, expectedRevision int, document json.RawMessage) (Loadout, error) {
	if expectedRevision < 0 {
		return Loadout{}, fmt.Errorf("store: expected revision %d is negative", expectedRevision)
	}

	l := Loadout{PlayerID: playerID, SchemaVersion: schemaVersion}
	refused := false
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		if expectedRevision == 0 {
			// DO NOTHING on a clash, so a row someone else created first is not touched and
			// the insert returns no row.
			err = tx.QueryRow(ctx,
				`INSERT INTO player_loadout (player_id, schema_version, document, revision)
				 VALUES ($1, $2, jsonb_set($3::jsonb, '{revision}', '1'::jsonb), 1)
				 ON CONFLICT (player_id, schema_version) DO NOTHING
				 RETURNING document, revision, updated_at`,
				playerID.String(), schemaVersion, string(document)).Scan(&l.Document, &l.Revision, &l.UpdatedAt)
		} else {
			err = tx.QueryRow(ctx,
				`UPDATE player_loadout
				    SET document   = jsonb_set($3::jsonb, '{revision}', to_jsonb(revision + 1)),
				        revision   = revision + 1,
				        updated_at = now()
				  WHERE player_id = $1 AND schema_version = $2 AND revision = $4
				RETURNING document, revision, updated_at`,
				playerID.String(), schemaVersion, string(document), expectedRevision,
			).Scan(&l.Document, &l.Revision, &l.UpdatedAt)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// Nothing was written, so there is nothing to audit. Either the revision was
			// stale or a first save met an existing loadout (a conflict), or there is no
			// loadout to update (not found); that is sorted out below, after this
			// transaction has ended.
			refused = true
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: write loadout: %w", err)
		}

		name, err := loadoutActorName(ctx, tx, playerID)
		if err != nil {
			return err
		}
		return WriteAudit(ctx, tx, Entry{
			ActorID:   playerID.String(),
			ActorName: name,
			Action:    ActionLoadoutSave,
			Target:    playerID.String(),
			Details: map[string]any{
				"schema_version":    schemaVersion,
				"revision":          l.Revision,
				"previous_revision": expectedRevision,
			},
		})
	})
	if err != nil {
		return Loadout{}, err
	}
	if !refused {
		return l, nil
	}

	current, err := d.GetLoadout(ctx, playerID, schemaVersion)
	if err != nil {
		return Loadout{}, err
	}
	return Loadout{}, &LoadoutConflictError{Current: current}
}

// ActionLoadoutSave is the audit action of a saved loadout.
const ActionLoadoutSave = "loadout.save"

// anonymousActorName names the actor of an audit row for a player who has no profile yet.
// audit_log requires a name, and the row's actor_id still says who it was.
const anonymousActorName = "player"

// loadoutActorName is the display name to write beside the player's id in the audit log.
// The log is read long after a player may have renamed themselves, so the name is copied
// into the row; this reads the one in force at the time of the save.
func loadoutActorName(ctx context.Context, tx pgx.Tx, playerID uuid.UUID) (string, error) {
	var name string
	err := tx.QueryRow(ctx,
		`SELECT display_name FROM player_profile WHERE player_id = $1`,
		playerID.String()).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return anonymousActorName, nil
	}
	if err != nil {
		return "", fmt.Errorf("store: read profile for audit: %w", err)
	}
	return name, nil
}

// ActionLoadoutExpire is the audit action of a loadout removed because it outlived its
// lifetime.
const ActionLoadoutExpire = "loadout.expire"

// systemActorID and systemActorName are the actor of a change Session makes on its own
// account, with no player or staff member behind it.
const (
	systemActorID   = "system"
	systemActorName = "session"
)

// ExpireLoadout removes the player's loadout for one schema version if it was last saved
// at or before cutoff, and reports whether it did. It is how a loadout's lifetime ends: a
// player who returns after a game's lifetime has passed starts from nothing, and their
// first save is revision 1 again.
//
// The age test and the delete are one statement, so a save that lands a moment earlier
// keeps its loadout: only a row that is still old enough is removed. The removal is
// audited (loadout.expire, by the system, recording the revision and when it was last
// saved) in the same transaction, because it destroys what the audit trail of
// loadout.save rows describes and the trail should say where it ended.
func (d *DB) ExpireLoadout(ctx context.Context, playerID uuid.UUID, schemaVersion int, cutoff time.Time) (bool, error) {
	expired := false
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var revision int
		var lastSaved time.Time
		err := tx.QueryRow(ctx,
			`DELETE FROM player_loadout
			  WHERE player_id = $1 AND schema_version = $2 AND updated_at <= $3
			RETURNING revision, updated_at`,
			playerID.String(), schemaVersion, cutoff).Scan(&revision, &lastSaved)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // nothing there, or saved too recently: leave it alone
		}
		if err != nil {
			return fmt.Errorf("store: expire loadout: %w", err)
		}
		expired = true
		return WriteAudit(ctx, tx, Entry{
			ActorID:   systemActorID,
			ActorName: systemActorName,
			Action:    ActionLoadoutExpire,
			Target:    playerID.String(),
			Details: map[string]any{
				"schema_version": schemaVersion,
				"revision":       revision,
				"last_saved":     lastSaved.UTC().Format(time.RFC3339Nano),
			},
		})
	})
	if err != nil {
		return false, err
	}
	return expired, nil
}
