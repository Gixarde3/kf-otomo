// Package store is the telemetry service's Postgres access.
//
// Every statement is parameterised. No query text is built from a request value: where a query's shape
// depends on the caller (the crash list's filter and sort), the shape is chosen from fixed fragments
// defined in this package, and every value still travels as a bound parameter. The one place that
// formats SQL is partition management, whose identifiers and bounds come from the clock, never from
// a client, and which quotes the identifier anyway.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned for a group or event that does not exist.
var ErrNotFound = errors.New("not found")

// readyProbeInterval is how long a readiness verdict is reused before Postgres is pinged again.
const readyProbeInterval = 10 * time.Second

// DB wraps the pgx pool and caches the last readiness probe. Safe for concurrent use.
type DB struct {
	Pool *pgxpool.Pool

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPool parses url, builds a pool of at most maxConns and pings once, so a bad URL fails at start-up.
func NewPool(ctx context.Context, url string, maxConns int32) (*DB, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse TELEMETRY_DATABASE_URL: %w", err)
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
	return &DB{Pool: pool, lastAt: time.Now()}, nil
}

// Close releases the pool.
func (d *DB) Close() { d.Pool.Close() }

// Migrated reports whether the schema exists, so a container whose database was never migrated dies at
// start-up with one sentence instead of answering 500 to every call.
func (d *DB) Migrated(ctx context.Context) error {
	var name *string
	if err := d.Pool.QueryRow(ctx, `SELECT to_regclass('public.crash_group')::text`).Scan(&name); err != nil {
		return fmt.Errorf("inspect the schema: %w", err)
	}
	if name == nil {
		return errors.New("the telemetry schema is missing; run `telemetry migrate` against this database")
	}
	return nil
}

// Ready reports whether Postgres answers, pinging at most once per readyProbeInterval.
func (d *DB) Ready(ctx context.Context) error {
	d.mu.Lock()
	if time.Since(d.lastAt) < readyProbeInterval {
		err := d.lastErr
		d.mu.Unlock()
		return err
	}
	d.mu.Unlock()

	err := d.Pool.Ping(ctx)

	d.mu.Lock()
	d.lastAt, d.lastErr = time.Now(), err
	d.mu.Unlock()
	return err
}

// execer is what both a pool and a transaction offer.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// noPartition reports Postgres's "no partition of relation ... found for row" refusal (23514).
func noPartition(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23514" && strings.Contains(strings.ToLower(pg.Message), "no partition")
}
