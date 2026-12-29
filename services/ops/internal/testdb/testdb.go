// Package testdb opens the throwaway Postgres the DB-backed tests run against. It is
// imported only by _test.go files.
//
// Tests using it skip unless OPS_TEST_DATABASE_URL is set, so a plain `go test ./...`
// stays green without a database; ci/compose.yaml sets it. Migrations run under an
// advisory lock because `go test ./...` runs packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/migrations"
)

// EnvVar names the database the tests use. Point it at a database you do not care
// about: the migration test drops and recreates the schema.
const EnvVar = "OPS_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x6f7073 // "ops"

// URL returns the test database URL, skipping t when none is configured.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvVar)
	if url == "" {
		t.Skip(EnvVar + " not set")
	}
	return url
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
	pool, err := store.NewPool(ctx, url, 4)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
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
