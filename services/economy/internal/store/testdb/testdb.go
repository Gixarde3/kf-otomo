// Package testdb opens the throwaway Postgres the DB-backed tests run against. It is imported
// only by _test.go files.
//
// Tests using it skip unless ECONOMY_TEST_DATABASE_URL is set, so a plain `go test ./...` stays
// green without a database; ci/compose.yaml sets it. Migrations run under an advisory lock
// because `go test ./...` runs packages in parallel, and each test process holds RunLockKey while
// it uses the database, because the tests truncate it and two processes would empty it under each
// other.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/migrations"
)

// EnvVar names the database the tests use. Point it at a database you do not care about: the
// tests truncate every ledger, inventory, shop, gacha and progress table between cases.
const EnvVar = "ECONOMY_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x65636f // "eco"

// RunLockKey is the advisory lock a test process holds, from its first use of the database until
// it exits, so two test processes never share the database at once.
//
// Every case truncates every table at its start (Truncate), and TestMigrationRoundTrip drops the
// whole schema. Inside one process the cases run one after another, but a second process on the
// same database — another worktree, another `go test`, a CI job on a shared instance — would empty
// the tables under a running case: its grant lands, the other process's TRUNCATE removes it, and
// the case fails with "insufficient funds" or a missing item although the code under test is right.
const RunLockKey = 0x65636f72 // "ecor"

var (
	runMu   sync.Mutex
	runConn *sql.Conn // held open, and so holding RunLockKey, until the process exits
)

// URL returns the test database URL, skipping t when none is configured. It is the one door every
// DB-backed test goes through, so it is where the process takes the database for itself.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvVar)
	if url == "" {
		t.Skip(EnvVar + " not set")
	}
	holdDatabase(t, url)
	return url
}

// holdDatabase takes RunLockKey on a dedicated connection the first time it is called and keeps it
// for the life of the process: a session advisory lock is released when its connection closes, so
// a process that exits or dies frees the database for the next one. Later calls in the same process
// return at once, so nested helpers that open the database twice cannot deadlock on themselves.
func holdDatabase(t testing.TB, url string) {
	t.Helper()
	runMu.Lock()
	defer runMu.Unlock()
	if runConn != nil {
		return
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		t.Fatalf("acquire the run-lock connection: %v", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, RunLockKey).Scan(&got); err != nil {
		_ = conn.Close()
		_ = db.Close()
		t.Fatalf("take the run lock: %v", err)
	}
	if !got {
		t.Logf("testdb: another test process is using %s; waiting for it to finish", EnvVar)
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, RunLockKey); err != nil {
			_ = conn.Close()
			_ = db.Close()
			t.Fatalf("wait for the run lock: %v", err)
		}
	}
	runConn = conn
}

// Open returns a pool on the migrated test database, closed when t ends.
func Open(t testing.TB) (*store.DB, context.Context) {
	t.Helper()
	url := URL(t)
	WithLock(t, url, func(db *sql.DB) {
		if err := Goose().Up(db, "."); err != nil {
			t.Fatalf("goose up: %v", err)
		}
	})
	ctx := context.Background()
	pool, err := store.NewPool(ctx, url, 8)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}

// Truncate empties every table the tests write to — the ledger's, the inventory's, the shop's,
// the gacha's, progress and entitlements. It is called at the start of each case so one test's
// money cannot be another's, and it is not wrapped in a transaction: the point is to leave the
// database as a fresh deployment's migration leaves it.
func Truncate(t testing.TB, db *store.DB, ctx context.Context) {
	t.Helper()
	if _, err := db.Pool.Exec(ctx, `
		TRUNCATE ledger_entry, ledger_entry_by_player, ledger_balance, ledger_account, idempotency,
		         ledger_budget, ledger_budget_by_player, match_claim,
		         match_report, reward_budget,
		         inventory_event, inventory_item, instance_roll, offer_purchase, gacha_roll, gacha_pity,
		         progress_counter, progress_claim, progress_fact, entitlement, gift_campaign_recipient, gift_campaign, hook_run, hook_switch, fact_report,
		         store_purchase_event, store_purchase, store_debt, payment_checkout, payment_notification`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

// gooseRunner applies the embedded migrations; build it with Goose.
type gooseRunner struct{}

// Goose configures goose for the embedded migrations and returns a runner.
func Goose() gooseRunner {
	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	_ = goose.SetDialect("postgres")
	return gooseRunner{}
}

func (gooseRunner) Up(db *sql.DB, dir string) error              { return goose.Up(db, dir) }
func (gooseRunner) DownTo(db *sql.DB, dir string, v int64) error { return goose.DownTo(db, dir, v) }

// WithLock runs f with a database/sql handle while holding the advisory lock.
func WithLock(t testing.TB, url string, f func(db *sql.DB)) {
	t.Helper()
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, LockKey); err != nil {
		t.Fatalf("take the migration lock: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, LockKey) }()
	f(db)
}
