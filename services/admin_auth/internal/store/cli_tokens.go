// Agent hand-off tokens: the cli_token rows that make a minted CLI token listable and
// revocable. The token itself is a signed JWT and is never stored; its jti is the row id.

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrTooManyCLITokens is returned by CreateCLIToken when the owner already holds the
// maximum number of live tokens.
var ErrTooManyCLITokens = errors.New("too many live cli tokens")

// CLIToken is one cli_token row, with the owner's name for an admin-wide listing.
type CLIToken struct {
	ID        string
	UserID    string
	UserName  string
	Agent     string
	Role      string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
	CreatedIP *string
	// ServiceAccountID is set when an exchange of a service-account secret issued the
	// token; such a token is also checked against that account on every use.
	ServiceAccountID string
}

// Status is the token's state at now: active, expired or revoked. Revoked wins over
// expired, so a token revoked before it ran out reads as what someone did to it.
func (t CLIToken) Status(now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case !now.Before(t.ExpiresAt):
		return "expired"
	default:
		return "active"
	}
}

// NewCLIToken is what CreateCLIToken inserts.
type NewCLIToken struct {
	UserID    string
	Agent     string
	Role      string
	ExpiresAt time.Time
	IP        string
	MaxLive   int // the most unrevoked, unexpired tokens the owner may hold; 0 = no cap
}

// CreateCLIToken inserts a row and audits cli_token.created in one transaction and
// returns the row. The live-token cap is checked under a row lock on the owner, so two
// concurrent mints cannot both squeeze under it.
func (d *DB) CreateCLIToken(ctx context.Context, in NewCLIToken, actor Entry) (CLIToken, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return CLIToken{}, fmt.Errorf("create cli token: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT 1 FROM staff_user WHERE id = $1::uuid FOR UPDATE`, in.UserID); err != nil {
		return CLIToken{}, fmt.Errorf("create cli token: lock owner: %w", err)
	}
	if in.MaxLive > 0 {
		var live int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM cli_token
			 WHERE user_id = $1::uuid AND revoked_at IS NULL AND expires_at > now()
			   AND service_account_id IS NULL`,
			in.UserID).Scan(&live); err != nil {
			return CLIToken{}, fmt.Errorf("create cli token: count: %w", err)
		}
		if live >= in.MaxLive {
			return CLIToken{}, ErrTooManyCLITokens
		}
	}

	var ip *string
	if in.IP != "" {
		ip = &in.IP
	}
	var t CLIToken
	err = tx.QueryRow(ctx,
		`INSERT INTO cli_token (user_id, agent, role, expires_at, created_ip)
		 VALUES ($1::uuid, $2, $3, $4, $5)
		 RETURNING id::text, user_id::text, agent, role, created_at, expires_at, revoked_at, created_ip`,
		in.UserID, in.Agent, in.Role, in.ExpiresAt, ip,
	).Scan(&t.ID, &t.UserID, &t.Agent, &t.Role, &t.CreatedAt, &t.ExpiresAt, &t.RevokedAt, &t.CreatedIP)
	if err != nil {
		return CLIToken{}, fmt.Errorf("create cli token: insert: %w", err)
	}
	if err := insertAuditDetails(ctx, tx, actor, "cli_token.created", t.ID, map[string]any{
		"agent": t.Agent, "role": t.Role, "expires_at": t.ExpiresAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return CLIToken{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CLIToken{}, fmt.Errorf("create cli token: commit: %w", err)
	}
	t.UserName = actor.Name
	return t, nil
}

const cliTokenColumns = `t.id::text, t.user_id::text, u.name, t.agent, t.role, t.created_at, t.expires_at, t.revoked_at, t.created_ip, COALESCE(t.service_account_id::text, '')`

func scanCLIToken(row pgx.Row) (CLIToken, error) {
	var t CLIToken
	err := row.Scan(&t.ID, &t.UserID, &t.UserName, &t.Agent, &t.Role, &t.CreatedAt, &t.ExpiresAt, &t.RevokedAt, &t.CreatedIP, &t.ServiceAccountID)
	return t, err
}

// CLITokenByID returns one row, or an error wrapping ErrNotFound. A malformed id is
// not found rather than a database error.
func (d *DB) CLITokenByID(ctx context.Context, id string) (CLIToken, error) {
	if !looksLikeUUID(id) {
		return CLIToken{}, fmt.Errorf("cli token by id: %w", ErrNotFound)
	}
	t, err := scanCLIToken(d.Pool.QueryRow(ctx,
		`SELECT `+cliTokenColumns+` FROM cli_token t JOIN staff_user u ON u.id = t.user_id
		 WHERE t.id = $1::uuid`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return CLIToken{}, fmt.Errorf("cli token by id: %w", ErrNotFound)
	}
	if err != nil {
		return CLIToken{}, fmt.Errorf("cli token by id: %w", err)
	}
	return t, nil
}

// ListCLITokens returns tokens newest first: the owner's when userID is set, every
// user's otherwise. Rows that expired or were revoked more than keepFor ago are left
// out, so the list is what is live plus recent history.
func (d *DB) ListCLITokens(ctx context.Context, userID string, keepFor time.Duration, limit int) ([]CLIToken, error) {
	cutoff := time.Now().Add(-keepFor)
	var (
		rows pgx.Rows
		err  error
	)
	base := `SELECT ` + cliTokenColumns + ` FROM cli_token t JOIN staff_user u ON u.id = t.user_id
		 WHERE COALESCE(t.revoked_at, t.expires_at) > $1 AND t.service_account_id IS NULL`
	if userID != "" {
		rows, err = d.Pool.Query(ctx, base+` AND t.user_id = $2::uuid ORDER BY t.created_at DESC LIMIT $3`, cutoff, userID, limit)
	} else {
		rows, err = d.Pool.Query(ctx, base+` ORDER BY t.created_at DESC LIMIT $2`, cutoff, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list cli tokens: %w", err)
	}
	defer rows.Close()
	out := []CLIToken{}
	for rows.Next() {
		t, err := scanCLIToken(rows)
		if err != nil {
			return nil, fmt.Errorf("list cli tokens: scan: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list cli tokens: %w", err)
	}
	return out, nil
}

// RevokeCLIToken stamps revoked_at on a live or expired token and audits
// cli_token.revoked in one transaction. Revoking an already revoked token is a no-op
// that reports false, so a retried DELETE is idempotent; an unknown id is ErrNotFound.
func (d *DB) RevokeCLIToken(ctx context.Context, id string, actor Entry) (bool, error) {
	if !looksLikeUUID(id) {
		return false, fmt.Errorf("revoke cli token: %w", ErrNotFound)
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("revoke cli token: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var agent string
	var revoked *time.Time
	err = tx.QueryRow(ctx, `SELECT agent, revoked_at FROM cli_token WHERE id = $1::uuid FOR UPDATE`, id).Scan(&agent, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("revoke cli token: %w", ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("revoke cli token: %w", err)
	}
	if revoked != nil {
		return false, nil
	}
	var by *string
	if actor.ID != "" {
		by = &actor.ID
	}
	if _, err := tx.Exec(ctx, `UPDATE cli_token SET revoked_at = now(), revoked_by = $2::uuid WHERE id = $1::uuid`, id, by); err != nil {
		return false, fmt.Errorf("revoke cli token: update: %w", err)
	}
	if err := insertAuditDetails(ctx, tx, actor, "cli_token.revoked", id, map[string]any{"agent": agent}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("revoke cli token: commit: %w", err)
	}
	return true, nil
}

// looksLikeUUID reports whether s has the 8-4-4-4-12 hex shape, so a path segment that
// cannot be a row id never reaches a ::uuid cast that would fail as a server error.
func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}
