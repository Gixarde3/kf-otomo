package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// The Postgres FederationStore: the same *PG, over the federation_* tables (migration 00003).

const memberCols = `id, label, url, created_at, created_by, removed_at, removed_by`

func scanMember(row pgx.Row) (Member, error) {
	var m Member
	err := row.Scan(&m.ID, &m.Label, &m.URL, &m.CreatedAt, &m.CreatedBy, &m.RemovedAt, &m.RemovedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	return m, err
}

func (p *PG) CreateMember(ctx context.Context, m Member) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO federation_member (id, label, url, created_at, created_by) VALUES ($1, $2, $3, $4, $5)`,
		m.ID, m.Label, m.URL, m.CreatedAt, m.CreatedBy)
	if uniqueViolation(err) {
		return ErrExists
	}
	return err
}

func (p *PG) GetMember(ctx context.Context, id string) (Member, error) {
	return scanMember(p.Pool.QueryRow(ctx, `SELECT `+memberCols+` FROM federation_member WHERE id = $1`, id))
}

func (p *PG) ListMembers(ctx context.Context) ([]Member, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+memberCols+` FROM federation_member ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (p *PG) RemoveMember(ctx context.Context, id, actor string, at time.Time) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		m, err := scanMember(tx.QueryRow(ctx, `SELECT `+memberCols+` FROM federation_member WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if !m.Active() {
			return ErrRemoved
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_member SET removed_at = $2, removed_by = $3 WHERE id = $1`, id, at, actor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_cert SET revoked_at = $2 WHERE member_id = $1 AND revoked_at IS NULL`, id, at); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE federation_token SET used_at = $2 WHERE member_id = $1 AND used_at IS NULL`, id, at)
		return err
	})
}

func (p *PG) CreateMemberToken(ctx context.Context, t MemberToken) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		m, err := scanMember(tx.QueryRow(ctx, `SELECT `+memberCols+` FROM federation_member WHERE id = $1 FOR SHARE`, t.Member))
		if err != nil {
			return err
		}
		if !m.Active() {
			return ErrRemoved
		}
		_, err = tx.Exec(ctx, `INSERT INTO federation_token (id, member_id, secret_sha256, created_at, created_by, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, t.ID, t.Member, t.SecretHash, t.CreatedAt, t.CreatedBy, t.ExpiresAt)
		if uniqueViolation(err) {
			return ErrExists
		}
		return err
	})
}

func (p *PG) EnrolMember(ctx context.Context, id, secret string, now time.Time, issue MemberIssueFunc) (MemberCert, error) {
	var out MemberCert
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		var (
			member string
			hash   []byte
			usedAt *time.Time
			exp    time.Time
		)
		// FOR UPDATE: two enrolments racing on one token serialise here, and the second sees used_at.
		err := tx.QueryRow(ctx, `SELECT member_id, secret_sha256, used_at, expires_at FROM federation_token WHERE id = $1 FOR UPDATE`, id).
			Scan(&member, &hash, &usedAt, &exp)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenUnknown
		}
		if err != nil {
			return err
		}
		if !token.SecretMatches(secret, hash) {
			return ErrTokenUnknown
		}
		if usedAt != nil {
			return ErrTokenUsed
		}
		if !now.Before(exp) {
			return ErrTokenExpired
		}
		m, err := scanMember(tx.QueryRow(ctx, `SELECT `+memberCols+` FROM federation_member WHERE id = $1 FOR SHARE`, member))
		if err != nil {
			return err
		}
		if !m.Active() {
			return ErrRemoved
		}
		c, err := issue(m)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_token SET used_at = $2 WHERE id = $1`, id, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE federation_cert SET revoked_at = $2 WHERE member_id = $1 AND revoked_at IS NULL`, m.ID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO federation_cert (serial, member_id, issued_at, not_before, not_after) VALUES ($1, $2, $3, $4, $5)`,
			c.Serial, c.Member, c.IssuedAt, c.NotBefore, c.NotAfter); err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func (p *PG) ListMemberCerts(ctx context.Context) ([]MemberCert, error) {
	rows, err := p.Pool.Query(ctx, `SELECT serial, member_id, issued_at, not_before, not_after, revoked_at FROM federation_cert ORDER BY serial`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberCert
	for rows.Next() {
		var c MemberCert
		if err := rows.Scan(&c.Serial, &c.Member, &c.IssuedAt, &c.NotBefore, &c.NotAfter, &c.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
