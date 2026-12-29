// Package testdb opens the throwaway Postgres the store tests run against. It is imported only by
// _test.go files.
//
// Tests using it skip unless TELEMETRY_TEST_DATABASE_URL is set, so a plain `go test ./...` stays green
// without one; ci/compose.yaml sets it. Point it at a database you do not care about: Open migrates it
// and Reset truncates every table in it. Migrations run under an advisory lock because `go test ./...`
// runs packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/migrations"
)

// EnvVar names the database the tests use.
const EnvVar = "TELEMETRY_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x74656c65 // "tele"

// URL returns the test database URL, skipping t when none is configured.
func URL(t testing.TB) string {
	t.Helper()
	url := os.Getenv(EnvVar)
	if url == "" {
		t.Skip(EnvVar + " not set")
	}
	return url
}

// Open returns a pool on the migrated, emptied test database, closed when t ends.
//
// It holds the schema lock until the test ends, so tests in different packages (which `go test ./...`
// runs in parallel) never see each other's rows: they share one database and take turns.
func Open(t testing.TB) (*store.DB, context.Context) {
	t.Helper()
	url := URL(t)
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
	// Drop every partition the sweep tests may have left, then empty the tables.
	rows, err := raw.Query(`SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		JOIN pg_class p ON p.oid = i.inhparent WHERE p.relname = 'client_session'`)
	if err != nil {
		t.Fatalf("list partitions: %v", err)
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		if _, err := raw.Exec(`DROP TABLE "` + n + `"`); err != nil {
			t.Fatalf("drop partition: %v", err)
		}
	}
	if _, err := raw.Exec(`TRUNCATE device_profile, session_daily, analytics_event_daily, analytics_event_prop_daily,
		analytics_event_metric_daily, crash_group, crash_event, crash_group_dim, crash_group_daily, crash_audit CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	ctx := context.Background()
	pool, err := store.NewPool(ctx, url, 4)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}
