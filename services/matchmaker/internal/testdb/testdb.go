// Package testdb opens the throwaway Postgres and Valkey the store tests run against. It
// is imported only by _test.go files.
//
// Tests using it skip unless MATCHMAKER_TEST_DATABASE_URL (and, for Valkey,
// MATCHMAKER_TEST_VALKEY_URL) is set, so a plain `go test ./...` stays green without them;
// ci/compose.yaml sets both. Migrations run under an advisory lock because `go test ./...`
// runs packages in parallel.
package testdb

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"uuid"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/valkey-io/valkey-go"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/migrations"
)

// EnvVar names the database the tests use. Point it at a database you do not care
// about: the migration test drops and recreates the schema.
const EnvVar = "MATCHMAKER_TEST_DATABASE_URL"

// LockKey is the advisory lock every schema-changing test holds.
const LockKey = 0x6d6d6b // "mmk"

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

// Scratch returns the URL of a new, empty database on the test server, dropped when t ends. It is
// for a test that must take the schema down: doing that on the shared test database drops the
// tables under every other package's tests, which `go test ./...` runs at the same time.
func Scratch(t testing.TB) string {
	t.Helper()
	base := URL(t)
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: %v", EnvVar, err)
	}
	name := strings.TrimPrefix(u.Path, "/") + "_scratch_" + strings.ReplaceAll(uuid.New().String(), "-", "")[:12]
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		t.Fatalf("create the scratch database: %v", err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer db.Close()
		_, _ = db.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`)
	})
	u.Path = "/" + name
	return u.String()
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

// ValkeyEnvVar names the Valkey the index tests use.
const ValkeyEnvVar = "MATCHMAKER_TEST_VALKEY_URL"

// Valkey returns a client on the test Valkey and a key prefix no other test uses, skipping
// t when none is configured. Every key under the prefix is deleted when t ends.
func Valkey(t testing.TB) (valkey.Client, string) {
	t.Helper()
	url := os.Getenv(ValkeyEnvVar)
	if url == "" {
		t.Skip(ValkeyEnvVar + " not set")
	}
	opt, err := valkey.ParseURL(url)
	if err != nil {
		t.Fatalf("parse %s: %v", ValkeyEnvVar, err)
	}
	opt.DisableCache = true
	vk, err := valkey.NewClient(opt)
	if err != nil {
		t.Fatalf("valkey: %v", err)
	}
	prefix := "mmtest:" + uuid.New().String() + ":"
	t.Cleanup(func() {
		defer vk.Close()
		DeleteKeys(t, vk, prefix)
	})
	return vk, prefix
}

// DeleteKeys deletes every key under prefix, which is what a Valkey restart without
// persistence does to the index.
func DeleteKeys(t testing.TB, vk valkey.Client, prefix string) {
	t.Helper()
	ctx := context.Background()
	keys, err := vk.Do(ctx, vk.B().Keys().Pattern(prefix+"*").Build()).AsStrSlice()
	if err != nil {
		t.Fatalf("list keys under %s: %v", prefix, err)
	}
	if len(keys) == 0 {
		return
	}
	if err := vk.Do(ctx, vk.B().Del().Key(keys...).Build()).Error(); err != nil {
		t.Fatalf("delete keys under %s: %v", prefix, err)
	}
}
