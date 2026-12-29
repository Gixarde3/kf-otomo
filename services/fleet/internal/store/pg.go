package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// readyProbeInterval is how long a readiness verdict is reused before Postgres is pinged again.
const readyProbeInterval = 10 * time.Second

// PG is the Postgres Store. Every statement is parameterised.
type PG struct {
	Pool *pgxpool.Pool

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPG parses url, builds a pool of at most maxConns and pings once.
func NewPG(ctx context.Context, url string, maxConns int32) (*PG, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse FLEET_DATABASE_URL: %w", err)
	}
	pc.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &PG{Pool: pool, lastAt: time.Now()}, nil
}

// Close releases the pool.
func (p *PG) Close() { p.Pool.Close() }

// Migrated reports whether the schema exists.
func (p *PG) Migrated(ctx context.Context) error {
	var name *string
	if err := p.Pool.QueryRow(ctx, `SELECT to_regclass('public.region_node')::text`).Scan(&name); err != nil {
		return fmt.Errorf("inspect the schema: %w", err)
	}
	if name == nil {
		return errors.New("the fleet schema is missing; run `fleet migrate` against this database")
	}
	return nil
}

// Ready reports whether Postgres answers, pinging at most once per readyProbeInterval.
func (p *PG) Ready(ctx context.Context) error {
	p.mu.Lock()
	if time.Since(p.lastAt) < readyProbeInterval {
		err := p.lastErr
		p.mu.Unlock()
		return err
	}
	p.mu.Unlock()
	err := p.Pool.Ping(ctx)
	p.mu.Lock()
	p.lastAt, p.lastErr = time.Now(), err
	p.mu.Unlock()
	return err
}

func uniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func (p *PG) CreateRegion(ctx context.Context, r Region) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO region (id, label, created_at, created_by) VALUES ($1, $2, $3, $4)`,
		r.ID, r.Label, r.CreatedAt, r.CreatedBy)
	if uniqueViolation(err) {
		return ErrExists
	}
	return err
}

const regionCols = `id, label, created_at, created_by, removed_at, removed_by`

func scanRegion(row pgx.Row) (Region, error) {
	var r Region
	err := row.Scan(&r.ID, &r.Label, &r.CreatedAt, &r.CreatedBy, &r.RemovedAt, &r.RemovedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return Region{}, ErrNotFound
	}
	return r, err
}

func (p *PG) GetRegion(ctx context.Context, id string) (Region, error) {
	return scanRegion(p.Pool.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1`, id))
}

func (p *PG) ListRegions(ctx context.Context) ([]Region, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+regionCols+` FROM region ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Region
	for rows.Next() {
		r, err := scanRegion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *PG) RemoveRegion(ctx context.Context, id, actor string, at time.Time) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		r, err := scanRegion(tx.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if !r.Active() {
			return ErrRemoved
		}
		if _, err := tx.Exec(ctx, `UPDATE region SET removed_at = $2, removed_by = $3 WHERE id = $1`, id, at, actor); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE region_cert SET revoked_at = $2 WHERE region_id = $1 AND revoked_at IS NULL`, id, at); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE enrolment_token SET used_at = $2 WHERE region_id = $1 AND used_at IS NULL`, id, at)
		return err
	})
}

func (p *PG) CreateToken(ctx context.Context, t Token) error {
	return pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		r, err := scanRegion(tx.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1 FOR SHARE`, t.Region))
		if err != nil {
			return err
		}
		if !r.Active() {
			return ErrRemoved
		}
		_, err = tx.Exec(ctx, `INSERT INTO enrolment_token (id, region_id, secret_sha256, created_at, created_by, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, t.ID, t.Region, t.SecretHash, t.CreatedAt, t.CreatedBy, t.ExpiresAt)
		if uniqueViolation(err) {
			return ErrExists
		}
		return err
	})
}

func (p *PG) Enrol(ctx context.Context, id, secret, node string, now time.Time, issue IssueFunc) (Cert, error) {
	var out Cert
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		var (
			region string
			hash   []byte
			usedAt *time.Time
			exp    time.Time
		)
		// FOR UPDATE: two enrolments racing on one token serialise here, and the second sees used_at.
		err := tx.QueryRow(ctx, `SELECT region_id, secret_sha256, used_at, expires_at FROM enrolment_token WHERE id = $1 FOR UPDATE`, id).
			Scan(&region, &hash, &usedAt, &exp)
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
		r, err := scanRegion(tx.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1 FOR SHARE`, region))
		if err != nil {
			return err
		}
		if !r.Active() {
			return ErrRemoved
		}
		c, err := issue(r)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE enrolment_token SET used_at = $2, used_by_node = $3 WHERE id = $1`, id, now, node); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE region_cert SET revoked_at = $3 WHERE region_id = $1 AND node_id = $2 AND revoked_at IS NULL`,
			c.Region, c.Node, now); err != nil {
			return err
		}
		if err := insertCert(ctx, tx, c); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE region_node SET revoked_at = NULL WHERE region_id = $1 AND node_id = $2`, c.Region, c.Node); err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func insertCert(ctx context.Context, tx pgx.Tx, c Cert) error {
	_, err := tx.Exec(ctx, `INSERT INTO region_cert (serial, region_id, node_id, reason, issued_at, not_before, not_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, c.Serial, c.Region, c.Node, c.Reason, c.IssuedAt, c.NotBefore, c.NotAfter)
	return err
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func certStatus(ctx context.Context, q queryRower, serial string, lock bool) (Cert, error) {
	sql := `SELECT c.serial, c.region_id, c.node_id, c.reason, c.issued_at, c.not_before, c.not_after, c.revoked_at, r.removed_at
		FROM region_cert c JOIN region r ON r.id = c.region_id WHERE c.serial = $1`
	if lock {
		sql += ` FOR SHARE OF r`
	}
	var (
		c       Cert
		removed *time.Time
	)
	err := q.QueryRow(ctx, sql, serial).Scan(&c.Serial, &c.Region, &c.Node, &c.Reason, &c.IssuedAt, &c.NotBefore, &c.NotAfter, &c.RevokedAt, &removed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Cert{}, ErrNotFound
	}
	if err != nil {
		return Cert{}, err
	}
	if removed != nil {
		return c, ErrRemoved
	}
	if c.RevokedAt != nil {
		return c, ErrRevoked
	}
	return c, nil
}

func (p *PG) CertStatus(ctx context.Context, serial string) (Cert, error) {
	return certStatus(ctx, p.Pool, serial, false)
}

func (p *PG) Renew(ctx context.Context, old string, _ time.Time, issue IssueFunc) (Cert, error) {
	var out Cert
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		prev, err := certStatus(ctx, tx, old, true)
		if err != nil {
			return err
		}
		r, err := scanRegion(tx.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1`, prev.Region))
		if err != nil {
			return err
		}
		c, err := issue(r)
		if err != nil {
			return err
		}
		if err := insertCert(ctx, tx, c); err != nil {
			return err
		}
		out = c
		return nil
	})
	return out, err
}

func (p *PG) RevokeNode(ctx context.Context, region, node string, at time.Time) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		if _, err := scanRegion(tx.QueryRow(ctx, `SELECT `+regionCols+` FROM region WHERE id = $1`, region)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE region_cert SET revoked_at = $3 WHERE region_id = $1 AND node_id = $2 AND revoked_at IS NULL`, region, node, at)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		nt, err := tx.Exec(ctx, `UPDATE region_node SET revoked_at = $3 WHERE region_id = $1 AND node_id = $2`, region, node, at)
		if err != nil {
			return err
		}
		if n == 0 && nt.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
	return n, err
}

func (p *PG) RecordHeartbeat(ctx context.Context, n Node) error {
	services, err := json.Marshal(nonNilServices(n.Services))
	if err != nil {
		return err
	}
	capacity, err := json.Marshal(nonNilCapacity(n.Capacity))
	if err != nil {
		return err
	}
	proxies, err := json.Marshal(nonNilProxies(n.Proxies))
	if err != nil {
		return err
	}
	var notAfter *time.Time
	if !n.CertNotAfter.IsZero() {
		notAfter = &n.CertNotAfter
	}
	_, err = p.Pool.Exec(ctx, `INSERT INTO region_node (region_id, node_id, version, health, services, capacity, received_at, clock_skew_ms, cert_not_after, proxies)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (region_id, node_id) DO UPDATE SET version = EXCLUDED.version, health = EXCLUDED.health,
			services = EXCLUDED.services, capacity = EXCLUDED.capacity, received_at = EXCLUDED.received_at,
			clock_skew_ms = EXCLUDED.clock_skew_ms, cert_not_after = EXCLUDED.cert_not_after, proxies = EXCLUDED.proxies`,
		n.Region, n.Node, n.Version, n.Health, services, capacity, n.ReceivedAt, n.ClockSkew.Milliseconds(), notAfter, proxies)
	return err
}

func (p *PG) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := p.Pool.Query(ctx, `SELECT region_id, node_id, version, health, services, capacity, received_at, clock_skew_ms, cert_not_after, revoked_at, proxies
		FROM region_node ORDER BY region_id, node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var (
			n                           Node
			services, capacity, proxies []byte
			skew                        int64
			notAfter                    *time.Time
		)
		if err := rows.Scan(&n.Region, &n.Node, &n.Version, &n.Health, &services, &capacity, &n.ReceivedAt, &skew, &notAfter, &n.RevokedAt, &proxies); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(proxies, &n.Proxies); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(services, &n.Services); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(capacity, &n.Capacity); err != nil {
			return nil, err
		}
		n.ClockSkew = time.Duration(skew) * time.Millisecond
		if notAfter != nil {
			n.CertNotAfter = *notAfter
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func nonNilServices(s []ServiceStatus) []ServiceStatus {
	if s == nil {
		return []ServiceStatus{}
	}
	return s
}

func nonNilProxies(p []ProxyStatus) []ProxyStatus {
	if p == nil {
		return []ProxyStatus{}
	}
	return p
}

func nonNilCapacity(c map[string]int64) map[string]int64 {
	if c == nil {
		return map[string]int64{}
	}
	return c
}
