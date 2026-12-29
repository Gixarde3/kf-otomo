package store

import (
	"context"
	"fmt"
)

// RepairLockKey is the advisory lock one repair pass holds, so that of several copies of
// the Matchmaker only one runs a pass at a time (design/38-replica-audit.md). It is
// "mmrepair" in ASCII. Advisory locks are per database, and this is the Matchmaker's own.
const RepairLockKey int64 = 0x6d6d726570616972

// LaneLockClass is the first key of the two-key advisory lock one formation's claim
// transaction holds on its lane (the second is the hash of pool_id/settings_key), so of
// several copies only one claims in a lane at a time. It is "mmln" in ASCII. Two-key locks
// are a space apart from one-key ones like RepairLockKey, so the two cannot collide.
const LaneLockClass int32 = 0x6d6d6c6e

// TryExclusive runs fn while holding the transaction-scoped advisory lock key, or returns
// false without running it when another session holds the lock. It does not wait: a copy
// that finds the lock taken skips this turn, since the holder is doing the same work.
//
// The lock lives in a transaction of its own, on a connection of its own, for as long as
// fn runs; fn's own queries use other connections and are not inside it. Nothing is
// written in that transaction, so ending it only releases the lock, and a copy that is
// killed mid-pass releases it when Postgres sees the connection close, so the next tick
// of another copy takes over. The pool therefore needs one connection more than fn uses.
func (d *DB) TryExclusive(ctx context.Context, key int64, fn func(context.Context)) (bool, error) {
	tx, err := d.Pool.Begin(ctx)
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
