// Package store is the economy service's Postgres access: the pool, the ledger's
// transactional primitives, the match-claim oracle and reconciliation.
//
// Every mutation here happens inside one transaction that also writes the idempotency row,
// so a call is either wholly applied and remembered, or not applied at all.
//
// # Lock order
//
// A transaction that takes more than one of these takes them in this order, and each kind in a
// fixed order of its own:
//
//  1. balance rows, in account-id order (lockBalances);
//  2. the copy-count lock of every instanced item the call may grant, in item-id order
//     (lockInstanceCount; design/33): an advisory lock per (player, item), because a count has
//     no row to lock;
//  3. plain inventory rows (unique_ref ”), in item-id order: a cost consumed, a stack granted;
//  4. one copy's row (unique_ref set), for an upgrade or a dismantle.
//
// A payout takes 2 in reserveInstanceRoom, before it writes anything; a roll takes it right after
// its charge; a match report, which pays several classes in one transaction, takes 1 and 2 for all
// of them before the first is paid. Two paths that kept 2 and 3 in different orders deadlocked: a
// roll held a count lock and wanted a plain row while a grant held that row and wanted the lock.
//
// The per-player reward-budget lock of economy.trust (lockRewards) and an offer's limit lock come
// before all four, and the idempotency row before those: each is taken first by every path that
// takes it.
package store

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// readyProbeInterval is how long a readiness verdict is reused before Postgres is pinged
// again, so a poller hitting /readyz every second is not a load on the database.
const readyProbeInterval = 10 * time.Second

// DB wraps the pgx pool and caches the last readiness probe. Safe for concurrent use.
type DB struct {
	Pool *pgxpool.Pool

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPool parses url, builds a pool of at most maxConns and pings once, so a bad URL fails
// at startup rather than on the first request.
func NewPool(ctx context.Context, url string, maxConns int32) (*DB, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse ECONOMY_DATABASE_URL: %w", err)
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

// Migrated reports whether the ledger's tables exist, so a container whose database was never
// migrated dies at start-up with one sentence instead of answering 500 to every call. It asks
// for one table rather than all of them: the migration that creates ledger_entry creates the
// whole schema, and a failure part-way through leaves a version goose will not accept.
func (d *DB) Migrated(ctx context.Context) error {
	var name *string
	if err := d.Pool.QueryRow(ctx, `SELECT to_regclass('public.ledger_entry')::text`).Scan(&name); err != nil {
		return fmt.Errorf("inspect the schema: %w", err)
	}
	if name == nil {
		return fmt.Errorf("the economy schema is missing; run `economy migrate` against this database")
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
	if err != nil {
		return fmt.Errorf("postgres unreachable: %w", err)
	}
	return nil
}
