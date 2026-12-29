// Package store is chat's Postgres access layer: the channels, their messages, the
// per-channel sequence, retention and the expiry sweep.
//
// One database, one role (chat_rw), and no other service's table in it. Membership and
// item ownership are answers chat asks for, never rows it keeps — see internal/chat.
package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is wrapped into the error a lookup returns when nothing matches.
var ErrNotFound = errors.New("not found")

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
		return nil, fmt.Errorf("parse CHAT_DATABASE_URL: %w", err)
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
