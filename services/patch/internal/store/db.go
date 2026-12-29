// Package store is Patch's Postgres access layer: the pools and their readiness probes.
//
// There are two, deliberately. The release path connects as the read-only role patch_ro to
// Config's database and never writes a row. The recording index connects as the writable
// patch_rw role to Patch's own database, because a recording produced at runtime has to be
// inserted and deleted. Keeping them separate is what lets "a compromised Patch cannot
// change a release" stay true.
package store

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/config"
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

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPool parses cfg.DatabaseURL, builds the pool and pings once, so a container with
// an unreachable or malformed database URL fails at start-up rather than on its first
// request. On failure no pool is leaked: the connection is closed before the error is
// returned.
//
// Patch passes the patch_ro URL. The role's read-only grants are enforced by Postgres,
// not here; the pool is the same shape Config uses so the read path can be added
// without changing start-up.
func NewPool(ctx context.Context, cfg config.Config) (*DB, error) {
	return newPool(ctx, cfg.DatabaseURL, cfg.DBMaxConns, "PATCH_DATABASE_URL")
}

// NewRecordingsPool builds the pool for Patch's own database, as the writable patch_rw
// role. It is a second pool rather than a second DSN on the first because the two are
// different databases with different privileges: the release path must stay read-only, and
// the recording index has to be written.
//
// Everything else — ping at start-up, cached readiness probe, the pool budget — is
// identical to NewPool, so there is one implementation of each.
func NewRecordingsPool(ctx context.Context, cfg config.Config) (*DB, error) {
	return newPool(ctx, cfg.RecordingsDatabaseURL, cfg.RecordingsDBMaxConns, "PATCH_RECORDINGS_DATABASE_URL")
}

// newPool parses url, builds the pool and pings once, so a container with an unreachable or
// malformed database URL fails at start-up rather than on its first request. On failure no
// pool is leaked: the connection is closed before the error is returned. variable names the
// environment variable in every error, so an operator with two DSNs is told which one.
func newPool(ctx context.Context, url string, maxConns int32, variable string) (*DB, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", variable, err)
	}
	pc.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres (%s): %w", variable, err)
	}
	return &DB{Pool: pool, lastAt: time.Now()}, nil
}

// Close releases the pool. Callers should defer it immediately after a successful
// NewPool, so every later error path unwinds through it.
func (d *DB) Close() {
	d.Pool.Close()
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
