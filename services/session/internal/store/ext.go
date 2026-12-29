// Ext: the player's instance-declared extension fields — the `ext` column on
// player_profile, whose shape is the Config document `ext.session.player` (internal/ext).
//
// This file owns the bytes and the claim that makes a replayed write harmless. It does not
// validate: whether a value follows the published schema is the schema's question and
// internal/ext answers it at the writer, before this is called. The column's two CHECKs are
// the backstop for a writer that skips both.
//
// A write is a whole value (replace) or a shallow merge into the value there is (merge).
// Merge exists because the caller that knows a fact is often not the caller that knows the
// others — the Matchmaker knows a match's result, a future route knows a streak — and a
// replace by each would make them overwrite one another. It is shallow on purpose: the
// document's fields are scalars and short arrays, and a deep merge needs a rule for what
// happens to an array, which the platform has no business deciding. To remove a field, send
// a replace: a shallow merge cannot express "delete".
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"uuid"
)

var (
	// ErrExtPlayerNotFound: the player the caller named has no profile, so there is nobody
	// to write for. It is the check a foreign key to player_profile would make, made here
	// so the caller is told what it got wrong rather than being handed a constraint
	// violation.
	ErrExtPlayerNotFound = errors.New("store: no profile for the player named")

	// ErrExtTooLarge: the value is over the column's cap. internal/ext refuses it first, so
	// this is only ever reached by a writer that skipped validation; it is a 400 for the
	// same reason, not a 500.
	ErrExtTooLarge = errors.New("store: the ext value is larger than the column allows")
)

// ExtWrite is one write to apply. Key is the caller's name for it (a match id, or whatever
// names the fact on the game's side); two calls with the same key for the same player are
// one write. Merge makes Ext a shallow merge into the value there is instead of a
// replacement.
type ExtWrite struct {
	PlayerID uuid.UUID
	Ext      []byte
	Key      string
	Merge    bool
}

// ExtResult is the player's ext after the write, and whether this call changed it. Applied
// is false for a replay of a key already claimed, which is not an error: it is what makes a
// retried match result safe, and the answer still carries the value in force so the caller
// can see what its earlier call stored.
type ExtResult struct {
	Ext     []byte
	Applied bool
}

// WriteExt applies in to the player's profile row.
//
// The order inside the transaction matters, and it is the award's order. The profile row is
// locked first, which is also the read a merge merges into, so a concurrent writer cannot
// slip between the read and the write and a player with no profile is a named error rather
// than a silently wasted claim. The key is claimed second: a replay conflicts on the
// claim's primary key, inserts nothing, and the answer is the value as it stands. The claim
// and the write commit together, so a write that fails partway leaves neither a claimed key
// nor a changed value.
//
// A replay that carries a different value does not change anything either: the key is the
// caller's statement that this is the write already applied, so the stored value is the
// answer and Applied is false. A caller that means a second, different write sends a second
// key — which is exactly what a match id gives it.
func (d *DB) WriteExt(ctx context.Context, in ExtWrite) (ExtResult, error) {
	var out ExtResult
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var current []byte
		err := tx.QueryRow(ctx,
			`SELECT ext FROM player_profile WHERE player_id = $1 FOR UPDATE`,
			in.PlayerID.String()).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrExtPlayerNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock the written player: %w", err)
		}

		var claimed bool
		err = tx.QueryRow(ctx,
			`INSERT INTO player_ext_write (write_key, player_id)
			 VALUES ($1, $2)
			 ON CONFLICT (write_key, player_id) DO NOTHING
			 RETURNING true`,
			in.Key, in.PlayerID.String()).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			// The key was already applied. The value it wrote is there, because the two are
			// one transaction.
			out = ExtResult{Ext: current, Applied: false}
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: claim the ext write: %w", err)
		}

		var next []byte
		var writeErr error
		if in.Merge {
			// jsonb || is a shallow merge: a key in the right-hand object replaces the same
			// key on the left, and every other key is kept.
			writeErr = tx.QueryRow(ctx,
				`UPDATE player_profile
				    SET ext = ext || $2::jsonb, updated_at = now()
				  WHERE player_id = $1
				RETURNING ext`,
				in.PlayerID.String(), string(in.Ext)).Scan(&next)
		} else {
			writeErr = tx.QueryRow(ctx,
				`UPDATE player_profile
				    SET ext = $2::jsonb, updated_at = now()
				  WHERE player_id = $1
				RETURNING ext`,
				in.PlayerID.String(), string(in.Ext)).Scan(&next)
		}
		if isExtTooLarge(writeErr) {
			return ErrExtTooLarge
		}
		if writeErr != nil {
			return fmt.Errorf("store: write ext: %w", writeErr)
		}
		out = ExtResult{Ext: next, Applied: true}
		return nil
	})
	if err != nil {
		return ExtResult{}, err
	}
	return out, nil
}

// isExtTooLarge reports whether err is the column's size CHECK. The object CHECK is not
// mapped: a value that is not an object means validation was skipped, which is a bug in a
// caller rather than something the caller can fix by sending less.
func isExtTooLarge(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514" && pgErr.ConstraintName == "player_profile_ext_size"
}
