// Package store is the service's Postgres access layer: the pool, its readiness
// probe, and the audit writer.
//
// Queries for namespaces, drafts and releases arrive with Phase B; today this package
// holds only what the service needs to start and to record that something happened.
//
// Archived namespaces: every write that would change one (draft, schema, version, and a
// publish that would include it) is refused with ErrNamespaceArchived, or
// *ArchivedTargetError (which unwraps to it) when Publish names the offender. Any API layer
// that calls these store methods MUST map that error to HTTP 409 with the code
// `namespace_archived` (api.writeArchived does so for this service's handlers); another
// caller, such as a proposal-apply path, has to do the same rather than answer 500.
package store

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/config/internal/config"
)

// readyProbeInterval is how long a readiness result is reused before Postgres is
// pinged again. Without it, a load balancer polling /readyz every second would turn
// the readiness endpoint into a steady load on the database.
const readyProbeInterval = 10 * time.Second

// DB wraps the pgx pool and caches the most recent readiness probe so /readyz does
// not ping per request. The zero value is not usable; call NewPool. Safe for
// concurrent use.
type DB struct {
	Pool *pgxpool.Pool
	// Read is the read replica's pool when CONFIG_DATABASE_READ_URL is set, and nil otherwise.
	// Only reads of immutable rows use it (BundleSource), each falling back to Pool.
	Read *pgxpool.Pool

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPool parses cfg.DatabaseURL, builds the pool and pings once, so a container with
// an unreachable or malformed database URL fails at start-up rather than on its first
// request. On failure no pool is leaked: the connection is closed before the error is
// returned.
func NewPool(ctx context.Context, cfg config.Config) (*DB, error) {
	pc, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse CONFIG_DATABASE_URL: %w", err)
	}
	pc.MaxConns = cfg.DBMaxConns

	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	db := &DB{Pool: pool, lastAt: time.Now()}
	if cfg.DatabaseReadURL != "" && cfg.DatabaseReadURL != cfg.DatabaseURL {
		rc, err := pgxpool.ParseConfig(cfg.DatabaseReadURL)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("parse CONFIG_DATABASE_READ_URL: %w", err)
		}
		rc.MaxConns = cfg.DBReadMaxConns
		// No ping: a replica that is down at start-up costs the bundle route a fallback to
		// the primary per call, not the service its start.
		if db.Read, err = pgxpool.NewWithConfig(ctx, rc); err != nil {
			pool.Close()
			return nil, fmt.Errorf("create read-replica pool: %w", err)
		}
	}
	return db, nil
}

// Close releases the pool. Callers should defer it immediately after a successful
// NewPool, so every later error path unwinds through it.
func (d *DB) Close() {
	d.Pool.Close()
	if d.Read != nil {
		d.Read.Close()
	}
}

// Ready reports whether Postgres is reachable, pinging at most once per
// readyProbeInterval and returning the cached verdict in between.
//
// The cached error is returned rather than a generic one, so /readyz tells an operator
// why the service is not ready. The first call always pings, since lastAt is set by
// NewPool.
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
	d.lastAt = time.Now()
	d.lastErr = err
	d.mu.Unlock()

	if err != nil {
		return fmt.Errorf("postgres unreachable: %w", err)
	}
	return nil
}
