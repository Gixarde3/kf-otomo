// Package testdb opens the throwaway Postgres the store tests run against. It is imported only
// by _test.go files.
//
// Tests using it skip unless CHAT_TEST_DATABASE_URL is set, so a plain `go test ./...` stays
// green without one; ci/compose.yaml sets it. Migrations run under an advisory lock because
// `go test ./...` runs packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/migrations"
)

// EnvVar names the database the tests use. Point it at a database you do not care about.
const EnvVar = "CHAT_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x63686174 // "chat"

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
		goose.SetBaseFS(migrations.FS)
		goose.SetLogger(goose.NopLogger())
		if err := goose.SetDialect("postgres"); err != nil {
			t.Fatalf("goose dialect: %v", err)
		}
		if err := goose.Up(db, "."); err != nil {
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

// OpenSchema returns a pool on a fresh schema of the test database, migrated and dropped when t
// ends. It is for tests of the translation queue, which claims every pending row in the table:
// in the shared schema they would claim each other's rows, and other packages' tests run at the
// same time.
func OpenSchema(t testing.TB, maxConns int32) (*store.DB, context.Context) {
	t.Helper()
	base := URL(t)
	schema := "chat_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	url := base + sep + "search_path=" + schema
	ctx := context.Background()

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer db.Close()
		_, _ = db.ExecContext(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
	})
	WithLock(t, url, func(db *sql.DB) {
		goose.SetBaseFS(migrations.FS)
		goose.SetLogger(goose.NopLogger())
		if err := goose.SetDialect("postgres"); err != nil {
			t.Fatalf("goose dialect: %v", err)
		}
		if err := goose.Up(db, "."); err != nil {
			t.Fatalf("goose up: %v", err)
		}
	})
	pool, err := store.NewPool(ctx, url, maxConns)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}
