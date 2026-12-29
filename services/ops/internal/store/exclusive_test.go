package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// testLockKey is a lock of this test's own, so it never meets a reconciler test's.
const testLockKey int64 = 0x6f70737465737431 // "opstest1"

// TestTryExclusiveAdmitsOneHolder: while one copy holds the lock, another's try returns
// false without running; once the holder is done, the next try runs.
func TestTryExclusiveAdmitsOneHolder(t *testing.T) {
	a, ctx := testdb.Open(t)
	b, _ := testdb.Open(t)

	inside, release := make(chan struct{}), make(chan struct{})
	done := make(chan bool)
	go func() {
		ran, err := a.TryExclusive(ctx, testLockKey, func(context.Context) {
			close(inside)
			<-release
		})
		if err != nil {
			t.Errorf("holder: %v", err)
		}
		done <- ran
	}()
	<-inside
	ran, err := b.TryExclusive(ctx, testLockKey, func(context.Context) { t.Error("ran beside the holder") })
	if ran || err != nil {
		t.Fatalf("second try = %v, %v; want false, nil", ran, err)
	}
	close(release)
	if !<-done {
		t.Fatal("the holder did not run")
	}
	ran, err = b.TryExclusive(ctx, testLockKey, func(context.Context) {})
	if !ran || err != nil {
		t.Fatalf("try after release = %v, %v; want true, nil", ran, err)
	}
}

// TestTryExclusiveCancelsAHolderThatLostItsConnection: a lock whose connection is killed
// is free at once for another copy, and the old holder's context is cancelled within
// store.ExclusiveCheck, so it stops rather than running beside the new holder.
func TestTryExclusiveCancelsAHolderThatLostItsConnection(t *testing.T) {
	a, ctx := testdb.Open(t)
	b, _ := testdb.Open(t)

	inside, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = a.TryExclusive(ctx, testLockKey, func(held context.Context) {
			close(inside)
			select {
			case <-held.Done():
			case <-time.After(3 * store.ExclusiveCheck):
				t.Error("the holder's context outlived its lock")
			}
			close(stopped)
		})
	}()
	<-inside

	// The advisory lock's key is split into classid (high half) and objid (low half).
	var n int
	if err := b.Pool.QueryRow(ctx, `
		SELECT count(pg_terminate_backend(pid)) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 1
		  AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid`, testLockKey).Scan(&n); err != nil || n != 1 {
		t.Fatalf("terminate the holder's connection: %d, %v", n, err)
	}
	// pg_terminate_backend only signals; the lock goes when the backend has exited.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ran, err := b.TryExclusive(ctx, testLockKey, func(context.Context) {})
		if err != nil {
			t.Fatalf("try after the kill: %v", err)
		}
		if ran {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock outlived its connection")
		}
		time.Sleep(20 * time.Millisecond)
	}
	<-stopped
}
