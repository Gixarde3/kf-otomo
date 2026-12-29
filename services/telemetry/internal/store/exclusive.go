package store

import (
	"context"
	"fmt"
	"hash/fnv"
)

// SweepLockKey is the advisory lock the database half of one retention pass holds (partitions, row
// retention), so that of several copies of the service only one runs it at a time
// (design/38-replica-audit.md). It is "telsweep" in ASCII. Advisory locks are per database, and this
// is the service's own; the other keys it uses are partitionLockKey ("telp"), the test schema lock
// ("tele") and VolumeLockKey's hashes.
const SweepLockKey int64 = 0x74656c7377656570

// VolumeLockKey is the advisory lock the file half of a pass (temp and orphan sweep, cap eviction)
// holds for one log volume. Copies that share a volume share the key and take turns; copies with a
// volume each have different keys and each sweep their own. It is a 63-bit FNV-1a hash of the volume
// id, so it is positive and cannot equal the ASCII keys above except by a 1-in-2^63 accident.
func VolumeLockKey(volume string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("telemetry log volume " + volume))
	return int64(h.Sum64() &^ (1 << 63))
}

// TryExclusive runs fn while holding the transaction-scoped advisory lock key, or returns false
// without running it when another session holds the lock. It does not wait: a copy that finds the
// lock taken skips this turn, since the holder is doing the same work.
//
// The lock lives in a transaction of its own, on a connection of its own, for as long as fn runs;
// fn's own queries use other connections and are not inside it. Nothing is written in that
// transaction, so ending it only releases the lock, and a copy that is killed mid-pass releases it
// when Postgres sees the connection close, so the next tick of another copy takes over. The pool
// therefore needs one connection more than fn uses.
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
