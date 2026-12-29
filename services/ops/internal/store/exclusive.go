package store

import (
	"context"
	"fmt"
	"time"
)

// ReconcileLockKey is the advisory lock the update reconciler holds, so that of several
// copies of ops only one reconciles the update cache at a time (design/38-replica-audit.md,
// ops). It is "opsrecon" in ASCII. Advisory locks are per database, and this is ops' own.
const ReconcileLockKey int64 = 0x6f70737265636f6e

// ExclusiveCheck is how often TryExclusive checks that the connection holding the lock is
// still alive while fn runs. A lock lost with its connection (Postgres restarted, the
// connection was killed) cancels fn's context within this long, so a copy that no longer
// holds the lock stops before another copy has run for long beside it.
const ExclusiveCheck = 5 * time.Second

// TryExclusive runs fn while holding the transaction-scoped advisory lock key, or returns
// false without running it when another session holds the lock. It does not wait: a copy
// that finds the lock taken skips this turn, since the holder is doing the same work. It
// is the Matchmaker's helper (services/matchmaker/internal/store/exclusive.go) with one
// addition for holders that run for long: the lock's connection is checked every
// ExclusiveCheck, and fn's context is cancelled when the check fails.
//
// The lock lives in a transaction of its own, on a connection of its own, for as long as
// fn runs; fn's own queries use other connections and are not inside it. Nothing is
// written in that transaction, so ending it only releases the lock, and a copy that is
// killed mid-run releases it when Postgres sees the connection close, so the next try of
// another copy takes over. The pool therefore needs one connection more than fn uses.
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

	held, lost := context.WithCancel(ctx)
	defer lost()
	checked := make(chan struct{})
	go func() {
		// The only user of tx while fn runs: a pgx transaction is not safe for
		// concurrent use, and the deferred Rollback waits for this goroutine below.
		defer close(checked)
		t := time.NewTicker(ExclusiveCheck)
		defer t.Stop()
		for {
			select {
			case <-held.Done():
				return
			case <-t.C:
				if _, err := tx.Exec(held, `SELECT 1`); err != nil {
					lost()
					return
				}
			}
		}
	}()
	fn(held)
	lost()
	<-checked
	return true, nil
}
