// Package testdb opens the throwaway Postgres the store tests run against. It is imported only by
// _test.go files. Tests skip unless AI_EGRESS_TEST_DATABASE_URL is set; Open migrates the database
// and empties its tables, under an advisory lock because `go test ./...` runs packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/migrations"
)

// EnvVar names the database the tests use.
const EnvVar = "AI_EGRESS_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x61696567 // "aieg"

// Open returns a pool on the migrated, emptied test database, closed when t ends.
func Open(t testing.TB) (*store.DB, context.Context) {
	t.Helper()
	url := os.Getenv(EnvVar)
	if url == "" {
		t.Skip(EnvVar + " not set")
	}
	raw, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, LockKey); err != nil {
		t.Fatalf("lock: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, LockKey)
		_ = conn.Close()
		_ = raw.Close()
	})
	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("goose dialect: %v", err)
	}
	if err := goose.Up(raw, "."); err != nil {
		t.Fatalf("goose up: %v", err)
	}
	if _, err := raw.Exec(`TRUNCATE ai_usage, ai_budget_daily`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := raw.Exec(`UPDATE ai_switch SET killed = false, reason = '', changed_by = ''`); err != nil {
		t.Fatalf("reset the switch: %v", err)
	}
	ctx := context.Background()
	pool, err := store.NewPool(ctx, url, 8)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}
