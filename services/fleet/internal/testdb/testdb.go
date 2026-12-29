// Package testdb opens the throwaway Postgres the store tests run against. It is imported only by
// _test.go files.
//
// Tests using it skip unless FLEET_TEST_DATABASE_URL is set, so a plain `go test ./...` stays green
// without one; ci/compose.yaml sets it. Point it at a database you do not care about: Open migrates it
// and truncates every table in it. Migrations run under an advisory lock because `go test ./...` runs
// packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/migrations"
)

// EnvVar names the database the tests use.
const EnvVar = "FLEET_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x666c6574 // "flet"

// Open returns a store on the migrated, emptied test database, closed when t ends. It holds the
// schema lock until the test ends, so tests in different packages take turns.
func Open(t testing.TB) *store.PG {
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
	if _, err := raw.Exec(`TRUNCATE region_node, region_cert, enrolment_token, region CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	pg, err := store.NewPG(context.Background(), url, 4)
	if err != nil {
		t.Fatalf("NewPG: %v", err)
	}
	t.Cleanup(pg.Close)
	return pg
}
