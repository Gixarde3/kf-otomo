// Queries behind GET and DELETE /auth/sessions: a player's live refresh families, and
// revoking one or all of them (01-auth §6, R20 to R22).

package store

import (
	"context"
	"fmt"
	"time"
)

// Session is one live refresh family as a player sees it. It holds no token, hash,
// address or User-Agent.
type Session struct {
	FamilyID   string
	CreatedAt  time.Time // the login
	LastUsedAt time.Time // the latest rotation, or the login when there was none
	ExpiresAt  time.Time // the live token's expiry
}

// ListSessions returns accountID's live families, newest login first. A family is live
// while it holds one row that is neither revoked nor expired at now; the rest are gone
// from the player's point of view, and listing one would offer an action that does
// nothing.
func (d *DB) ListSessions(ctx context.Context, accountID string, now time.Time) ([]Session, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT family_id::text,
		        min(created_at),
		        max(greatest(created_at, coalesce(rotated_at, created_at))),
		        max(expires_at) FILTER (WHERE NOT revoked AND expires_at > $2)
		 FROM refresh_token
		 WHERE account_id = $1
		 GROUP BY family_id
		 HAVING bool_or(NOT revoked AND expires_at > $2)
		 ORDER BY min(created_at) DESC, family_id`,
		accountID, now)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.FamilyID, &s.CreatedAt, &s.LastUsedAt, &s.ExpiresAt); err != nil {
			return nil, fmt.Errorf("list sessions: scan: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	return out, nil
}

// RevokeSession revokes familyID when it belongs to accountID, and does nothing
// otherwise: the caller answers the same either way (R21). The revoked rows keep a null
// rotated_at, so a later refresh of one revokes at once and gets no grace (R16).
func (d *DB) RevokeSession(ctx context.Context, accountID, familyID string) error {
	if _, err := d.Pool.Exec(ctx,
		`UPDATE refresh_token SET revoked = true
		 WHERE account_id = $1 AND family_id = $2 AND NOT revoked`,
		accountID, familyID); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// RevokeAllSessions revokes every live family of accountID, the caller's own included
// (R22).
func (d *DB) RevokeAllSessions(ctx context.Context, accountID string) error {
	if _, err := d.Pool.Exec(ctx,
		`UPDATE refresh_token SET revoked = true WHERE account_id = $1 AND NOT revoked`,
		accountID); err != nil {
		return fmt.Errorf("revoke all sessions: %w", err)
	}
	return nil
}
