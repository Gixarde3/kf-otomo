// Package testdb opens the throwaway Postgres the DB-backed tests run against. It is
// imported only by _test.go files.
//
// Tests using it skip unless AUTH_TEST_DATABASE_URL is set, so a plain `go test ./...`
// stays green without a database; ci/compose.yaml sets it, which is where they run for
// real. The schema is migrated under a Postgres advisory lock because `go test ./...`
// runs packages in parallel, and two packages migrating one fresh database at once
// would race to create goose's version table.
package testdb

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/migrations"
)

// EnvVar names the database the tests use. Point it at a database you do not care
// about: tests create rows and never delete them.
const EnvVar = "AUTH_TEST_DATABASE_URL"

// migrateLockKey is an arbitrary constant shared by every package's tests.
const migrateLockKey = 0x61757468 // "auth"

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
	Migrate(t, url)

	ctx := context.Background()
	db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 4})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(db.Close)
	return db, ctx
}

// Migrate applies the embedded migrations to url, holding a session-level advisory
// lock for the duration so concurrent test packages take turns.
func Migrate(t testing.TB, url string) {
	t.Helper()
	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire connection: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, migrateLockKey); err != nil {
		t.Fatalf("take migration lock: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, migrateLockKey) }()

	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("SetDialect: %v", err)
	}
	if err := goose.Up(sqlDB, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}
}

// Scratch creates an empty database beside the test database and returns its URL. It
// is dropped when t ends. A test that migrates down needs one: a down on the shared
// database would drop tables under every other package's tests.
func Scratch(t testing.TB) string {
	t.Helper()
	base := URL(t)
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: %v", EnvVar, err)
	}
	name := fmt.Sprintf("auth_scratch_%d", time.Now().UnixNano())

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if _, err := admin.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`); err != nil {
			t.Errorf("drop scratch database: %v", err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

// MigrateTo moves the database at url to exactly version, up or down.
func MigrateTo(t testing.TB, url string, version int64) {
	t.Helper()
	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	goose.SetBaseFS(migrations.FS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("SetDialect: %v", err)
	}
	current, err := goose.EnsureDBVersion(sqlDB)
	if err != nil {
		t.Fatalf("goose version: %v", err)
	}
	if version >= current {
		err = goose.UpTo(sqlDB, ".", version)
	} else {
		err = goose.DownTo(sqlDB, ".", version)
	}
	if err != nil {
		t.Fatalf("migrate to %d: %v", version, err)
	}
}
