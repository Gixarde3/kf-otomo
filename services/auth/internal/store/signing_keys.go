// Queries for the signing_key table. Only public halves live here — the private key
// stays in the operator's PEM file and never reaches Postgres.

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
)

// ErrLastActiveKey refuses to retire the only key the JWKS would publish.
var ErrLastActiveKey = errors.New("it is the only active key")

// SigningKey is one row of signing_key: the key ID published in the JWT header, and
// the Ed25519 public key that verifies tokens carrying it.
type SigningKey struct {
	Kid       string
	PublicKey []byte
}

// InsertSigningKey inserts a new active signing key. A duplicate kid is rejected by
// the table's primary key, which is what stops `genkey -kid X` from being run twice
// against one database.
func (d *DB) InsertSigningKey(ctx context.Context, kid string, publicKey []byte) error {
	_, err := d.Pool.Exec(ctx,
		`INSERT INTO signing_key (kid, public_key, active) VALUES ($1, $2, true)`,
		kid, publicKey)
	if err != nil {
		return fmt.Errorf("insert signing key %q: %w", kid, err)
	}
	return nil
}

// ListActiveSigningKeys returns every active key, ordered by kid.
//
// This is the query the JWKS is built from, so whatever it returns is what the
// service publishes for others to verify against. RetireSigningKey is what takes a key
// out of it.
func (d *DB) ListActiveSigningKeys(ctx context.Context) ([]SigningKey, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT kid, public_key FROM signing_key WHERE active = true ORDER BY kid`)
	if err != nil {
		return nil, fmt.Errorf("list active signing keys: %w", err)
	}
	defer rows.Close()

	var out []SigningKey
	for rows.Next() {
		var k SigningKey
		if err := rows.Scan(&k.Kid, &k.PublicKey); err != nil {
			return nil, fmt.Errorf("scan signing key: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active signing keys: %w", err)
	}
	return out, nil
}

// RetireSigningKey deactivates kid, so the next JWKS build leaves it out. It wraps
// ErrNotFound when no active row has that kid, and returns ErrLastActiveKey rather than
// leave nothing to publish: serve refuses to publish an empty JWKS, and no verifier
// could check a token.
//
// The active rows are locked first, so two retirements at once cannot each see the
// other's key as the one that remains.
func (d *DB) RetireSigningKey(ctx context.Context, kid string) error {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("retire signing key: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `SELECT kid FROM signing_key WHERE active = true ORDER BY kid FOR UPDATE`)
	if err != nil {
		return fmt.Errorf("retire signing key: lock: %w", err)
	}
	active, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("retire signing key: lock: %w", err)
	}
	if !slices.Contains(active, kid) {
		return fmt.Errorf("no active signing key %q: %w", kid, ErrNotFound)
	}
	if len(active) == 1 {
		return fmt.Errorf("signing key %q: %w", kid, ErrLastActiveKey)
	}
	if _, err := tx.Exec(ctx, `UPDATE signing_key SET active = false WHERE kid = $1`, kid); err != nil {
		return fmt.Errorf("retire signing key: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("retire signing key: commit: %w", err)
	}
	return nil
}

// FindActiveByPublicKey returns the kid registered for publicKey, or an error
// wrapping ErrNotFound when no active row matches.
//
// serve uses it to confirm the key file it was given is one this service actually
// publishes: a valid key file with no row would sign tokens that no verifier could
// resolve a kid for, which fails at every consumer rather than here.
func (d *DB) FindActiveByPublicKey(ctx context.Context, publicKey []byte) (string, error) {
	var kid string
	err := d.Pool.QueryRow(ctx,
		`SELECT kid FROM signing_key WHERE public_key = $1 AND active = true`,
		publicKey).Scan(&kid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("signing key not registered: %w", ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("find active signing key: %w", err)
	}
	return kid, nil
}
