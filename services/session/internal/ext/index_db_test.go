package ext

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockTestSchema keeps these tests' table and indexes apart from the real player_profile:
// index names are per schema, and the reconciler only looks in current_schema().
const lockTestSchema = "ext_lock_test"

// testPool returns a pool onto SESSION_TEST_DATABASE_URL whose search_path is a scratch
// schema holding an empty player_profile with an ext column. It skips without the variable
// and refuses a database whose name does not contain "test", like the store's tests.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("SESSION_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SESSION_TEST_DATABASE_URL is not set; skipping the tests that need Postgres")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close(context.Background())
	var name string
	if err := admin.QueryRow(ctx, "select current_database()").Scan(&name); err != nil {
		t.Fatalf("read current_database: %v", err)
	}
	if !strings.Contains(name, "test") {
		t.Fatalf("refusing to run against database %q: SESSION_TEST_DATABASE_URL must name a test database", name)
	}
	for _, stmt := range []string{
		"DROP SCHEMA IF EXISTS " + lockTestSchema + " CASCADE",
		"CREATE SCHEMA " + lockTestSchema,
		"CREATE TABLE " + lockTestSchema + ".player_profile (id bigint PRIMARY KEY, ext jsonb NOT NULL DEFAULT '{}')",
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = lockTestSchema
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+lockTestSchema+" CASCADE")
		pool.Close()
	})
	return pool
}

// validIndexes lists the scratch table's extension indexes that are valid.
func validIndexes(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	got, err := NewReconciler(pool, PlayerProfile, true, quietLog()).existing(t.Context(), pool)
	if err != nil {
		t.Fatalf("existing: %v", err)
	}
	var out []string
	for name, valid := range got {
		if valid {
			out = append(out, name)
		}
	}
	return out
}

// holdLock takes ReconcileLockKey on a connection of its own, as a copy part-way through a
// pass would. The returned connection is the "copy": closing it without unlocking is that
// copy being killed.
func holdLock(t *testing.T) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), os.Getenv("SESSION_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	var ok bool
	if err := c.QueryRow(t.Context(), "SELECT pg_try_advisory_lock($1)", ReconcileLockKey).Scan(&ok); err != nil || !ok {
		t.Fatalf("take the lock: ok=%v err=%v", ok, err)
	}
	return c
}

// TestReconcileSkipsWhileAnotherCopyHoldsTheLock: a copy that finds the lock taken changes
// nothing (it would otherwise see the holder's half-built index as invalid and drop it),
// and once the holder is gone, even killed without unlocking, Run's next tick does the work.
func TestReconcileSkipsWhileAnotherCopyHoldsTheLock(t *testing.T) {
	pool := testPool(t)
	d := mustParse(t, published)
	holder := holdLock(t)

	r := NewReconciler(pool, PlayerProfile, true, quietLog())
	if err := r.Reconcile(t.Context(), d); !errors.Is(err, ErrBusy) {
		t.Fatalf("Reconcile with the lock taken = %v, want ErrBusy", err)
	}
	if got := validIndexes(t, pool); len(got) != 0 {
		t.Fatalf("a copy without the lock built %v", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx, 50*time.Millisecond); close(done) }()
	r.Want(d)
	time.Sleep(200 * time.Millisecond)
	if got := validIndexes(t, pool); len(got) != 0 {
		t.Fatalf("Run built %v while the lock was taken", got)
	}

	// The holder dies mid-pass: Postgres releases its session lock with the connection.
	_ = holder.Close(context.Background())
	deadline := time.Now().Add(10 * time.Second)
	for len(validIndexes(t, pool)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("Run never retried after the lock was released")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done

	// The pass released the lock on its way out, so the pool's connection does not keep it.
	probe := holdLock(t)
	_ = probe.Close(context.Background())
}

// TestTwoCopiesReconcileTogether: two copies on the same change at once. One builds, the
// other is told ErrBusy (or, if it came second, finds the work done); neither fails, and
// the declared index ends up valid.
func TestTwoCopiesReconcileTogether(t *testing.T) {
	pool := testPool(t)
	d := mustParse(t, `{"schema":{"type":"object","additionalProperties":false,
		"properties":{"elo":{"type":"number"},"streak":{"type":"integer"}}},
		"indexes":[{"path":"elo","type":"number"},{"path":"streak","type":"integer"}]}`)
	a := NewReconciler(pool, PlayerProfile, true, quietLog())
	b := NewReconciler(pool, PlayerProfile, true, quietLog())

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, r := range []*Reconciler{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = r.Reconcile(t.Context(), d) }()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil && !errors.Is(err, ErrBusy) {
			t.Fatalf("copy %d: %v", i, err)
		}
	}
	if got := validIndexes(t, pool); len(got) != 2 {
		t.Fatalf("valid indexes = %v, want both declared ones", got)
	}
}
