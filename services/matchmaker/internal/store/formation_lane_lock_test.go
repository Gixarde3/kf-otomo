package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// TestClaimSkipsALaneAnotherCopyIsClaiming: while another copy's claim transaction holds
// the lane's lock, a second copy claims nothing and answers ErrLaneBusy, rather than
// stepping over the parties the first holds and forming from younger ones. When the first
// transaction ends, even without committing (a copy killed mid-claim), the lane is free
// (design/38-replica-audit.md).
func TestClaimSkipsALaneAnotherCopyIsClaiming(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2, 2, 2, 2)
	lane := laneOf(pool)

	other, err := q.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	var locked bool
	if err := other.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, hashtext($2))`,
		store.LaneLockClass, lane.PoolID+"/"+lane.SettingsKey).Scan(&locked); err != nil || !locked {
		t.Fatalf("hold the lane lock: locked=%v err=%v", locked, err)
	}

	if _, err := q.DB.ClaimForMatch(ctx, lane, sizeOf(4), newID(), 30*time.Second); !errors.Is(err, store.ErrLaneBusy) {
		t.Fatalf("claim while the lane is held = %v, want ErrLaneBusy", err)
	}
	for _, e := range entries {
		if r := readEntry(t, q.DB, e.EntryID); r.status != "queued" {
			t.Fatalf("entry %s is %s after a busy claim, want queued", e.EntryID, r.status)
		}
	}
	// Another lane is not held by this one's lock.
	otherPool, _ := enqueueParties(t, q, ctx, 2, 2)
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(otherPool), sizeOf(4), newID(), 30*time.Second); err != nil {
		t.Fatalf("claim in another lane: %v", err)
	}

	_ = other.Rollback(ctx)
	claim, err := q.DB.ClaimForMatch(ctx, lane, sizeOf(4), newID(), 30*time.Second)
	if err != nil {
		t.Fatalf("claim after the holder ended: %v", err)
	}
	if len(claim.Entries) != 2 || claim.Entries[0].EntryID != entries[0].EntryID || claim.Entries[1].EntryID != entries[1].EntryID {
		t.Fatalf("claimed %+v, want the two oldest parties", claim.Entries)
	}
}

// TestClaimExpiryIsOnTheDatabaseClock: claim_expires_at is now() + ttl as Postgres sees
// it, the clock ReleaseExpiredClaims compares it with, not the process's clock.
func TestClaimExpiryIsOnTheDatabaseClock(t *testing.T) {
	q, _, ctx := newQueue(t)
	pool, entries := enqueueParties(t, q, ctx, 2, 2)
	const ttl = 30 * time.Second
	if _, err := q.DB.ClaimForMatch(ctx, laneOf(pool), sizeOf(4), newID(), ttl); err != nil {
		t.Fatalf("claim: %v", err)
	}
	var left time.Duration
	if err := q.DB.Pool.QueryRow(ctx, `SELECT claim_expires_at - now() FROM queue_entry WHERE entry_id = $1::uuid`,
		entries[0].EntryID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left > ttl || left < ttl-5*time.Second {
		t.Fatalf("claim expires in %v on the database clock, want about %v", left, ttl)
	}
}
