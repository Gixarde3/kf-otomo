package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The advisory locks that let only one copy of Patch run a pass of a background loop at a time
// (design/38-replica-audit.md §5). Advisory locks are per database: OrphanLockKey is taken on
// Patch's own recordings database, CDNLockKey on Config's database through the read-only
// patch_ro pool (an advisory lock writes nothing, so a read-only role and a read-only
// transaction may take it). Config takes no advisory locks of its own; the key is spelled so a
// future one will not collide with it by accident.
const (
	// OrphanLockKey guards the walk of the recording volume (orphan blobs, stale temp files and
	// the measured disk size). It is "recorphn" in ASCII.
	OrphanLockKey int64 = 0x7265636f7270686e
	// CDNLockKey guards the CDN mirror's uploads. It is "patchcdn" in ASCII.
	CDNLockKey int64 = 0x7061746368636e64
)

// TryExclusive runs fn while holding the transaction-scoped advisory lock key, or returns
// false without running it when another session holds the lock. It does not wait: a copy
// that finds the lock taken skips this turn, since the holder is doing the same work.
//
// The lock lives in a read-only transaction of its own, on a connection of its own, for as
// long as fn runs; fn's own queries use other connections and are not inside it. Nothing is
// written in that transaction, so ending it only releases the lock, and a copy that is killed
// mid-pass releases it when Postgres sees the connection close, so the next tick of another
// copy takes over. The pool therefore needs one connection more than fn uses. The pattern is
// the Matchmaker's (services/matchmaker/internal/store/exclusive.go).
func TryExclusive(ctx context.Context, pool *pgxpool.Pool, key int64, fn func(context.Context)) (bool, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, fmt.Errorf("exclusive: begin: %w", err)
	}
	// A fresh context: the caller's may be cancelled by now, and the lock must still go.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, key).Scan(&locked); err != nil {
		return false, fmt.Errorf("exclusive: take the lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	fn(ctx)
	return true, nil
}

// Exclusive returns TryExclusive bound to this pool and key, in the shape the background
// loops take (recording.Sweeper.Exclusive, cdn.Syncer.Exclusive).
func (d *DB) Exclusive(key int64) func(context.Context, func(context.Context)) (bool, error) {
	return func(ctx context.Context, fn func(context.Context)) (bool, error) {
		return TryExclusive(ctx, d.Pool, key, fn)
	}
}
