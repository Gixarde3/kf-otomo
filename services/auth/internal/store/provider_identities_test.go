package store_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
	"github.com/otomo-live/otomo/services/auth/migrations"
)

// providerMigration is the migration that adds provider identities (design/21 §8).
const providerMigration = "00004_provider_identities.sql"

// upStatements returns the statements of a migration's Up section, one per element.
func upStatements(t *testing.T, name string) []string {
	t.Helper()
	raw, err := fs.ReadFile(migrations.FS, name)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	_, up, ok := strings.Cut(text, "-- +goose Up\n")
	if !ok {
		t.Fatalf("%s has no Up section", name)
	}
	up, _, _ = strings.Cut(up, "-- +goose Down")
	var out []string
	for _, stmt := range strings.Split(up, ";\n") {
		if s := strings.TrimSpace(stmt); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func insertBinding(ctx context.Context, db *store.DB, method, externalID, account string) error {
	_, err := db.Pool.Exec(ctx,
		`INSERT INTO identity_binding (method, external_id, account_id) VALUES ($1, $2, $3)`,
		method, externalID, account)
	return err
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// design/21 §8: the migration is backward compatible. A device binding
// written before it is found by the same login afterwards, with no backfill; running its
// Up statements a second time by hand changes nothing; and it goes down and up again
// cleanly. A scratch database of its own, because a down on the shared one would drop
// tables under every other package's tests.
func TestTheProviderMigrationKeepsOldRowsAndIsSafeToRunTwice(t *testing.T) {
	url := testdb.Scratch(t)
	testdb.MigrateTo(t, url, 3)

	ctx := context.Background()
	db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ext := "hmac2:" + deviceExternalID(t)
	before, created, err := db.FindOrCreateAccount(ctx, "device", ext)
	if err != nil || !created {
		t.Fatalf("create the device account before the migration: created=%v err=%v", created, err)
	}

	testdb.MigrateTo(t, url, 4)
	after, created, err := db.FindOrCreateAccount(ctx, "device", ext)
	if err != nil {
		t.Fatal(err)
	}
	if created || after != before {
		t.Errorf("after the migration the device login resolved to %s (created=%v), want %s", after, created, before)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM identity_binding
		WHERE method = 'device' AND external_id = $1 AND display_hint IS NULL`, ext); n != 1 {
		t.Errorf("the old device row: %d rows with a null display_hint, want 1", n)
	}

	for _, stmt := range upStatements(t, providerMigration) {
		if _, err := db.Pool.Exec(ctx, stmt); err != nil {
			t.Errorf("a second run of %q: %v", stmt, err)
		}
	}

	tables := func() int {
		return countWhere(t, db, `SELECT count(*) FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = 'provider_credential_seen'`)
	}
	column := func() int {
		return countWhere(t, db, `SELECT count(*) FROM information_schema.columns
			WHERE table_name = 'identity_binding' AND column_name = 'display_hint'`)
	}
	testdb.MigrateTo(t, url, 3)
	if tables() != 0 || column() != 0 {
		t.Errorf("after down: table %d, column %d, want neither", tables(), column())
	}
	if got, _, err := db.FindOrCreateAccount(ctx, "device", ext); err != nil || got != before {
		t.Errorf("after down the device login resolved to %s (%v), want %s", got, err, before)
	}
	testdb.MigrateTo(t, url, 4)
	if tables() != 1 || column() != 1 {
		t.Errorf("after up again: table %d, column %d, want both", tables(), column())
	}
}

// design/21 §5.2: an account holds at most one Steam and one Google identity, enforced
// by the partial index as well as the link transaction. Device bindings stay outside the
// index, so nothing already stored can break it.
func TestAnAccountHoldsOneIdentityPerProvider(t *testing.T) {
	db, ctx := testDB(t)
	account := newAccount(t, db)
	steamID := func() string { return "7656119" + deviceExternalID(t)[:10] }

	if err := insertBinding(ctx, db, "steam", steamID(), account); err != nil {
		t.Fatalf("first Steam identity: %v", err)
	}
	if err := insertBinding(ctx, db, "steam", steamID(), account); !isUniqueViolation(err) {
		t.Errorf("a second Steam identity on one account = %v, want a unique violation", err)
	}
	if err := insertBinding(ctx, db, "google", deviceExternalID(t), account); err != nil {
		t.Errorf("a Google identity beside the Steam one: %v", err)
	}
	if err := insertBinding(ctx, db, "google", deviceExternalID(t), account); !isUniqueViolation(err) {
		t.Errorf("a second Google identity on one account = %v, want a unique violation", err)
	}
	for range 2 {
		if err := insertBinding(ctx, db, "device", "hmac2:"+deviceExternalID(t), account); err != nil {
			t.Errorf("a device binding is outside the index: %v", err)
		}
	}
}

// design/21 §15: generic providers get the same database-level guarantee, so a second
// Discord (or any non-device method) identity on one account is a unique violation even if
// the link transaction's check were bypassed. Needs migration 00005 (AUTH_TEST_DATABASE_URL).
func TestAnAccountHoldsOneIdentityPerGenericMethod(t *testing.T) {
	db, ctx := testDB(t)
	account := newAccount(t, db)
	// Fresh ids on every run: the binding's primary key is (method, external_id), so a
	// fixed id fails the second run against the same database.
	first, second := "discord-"+deviceExternalID(t), "discord-"+deviceExternalID(t)
	if err := insertBinding(ctx, db, "discord", first, account); err != nil {
		t.Fatalf("first discord identity: %v", err)
	}
	if err := insertBinding(ctx, db, "discord", second, account); !isUniqueViolation(err) {
		t.Errorf("a second discord identity on one account = %v, want a unique violation", err)
	}
	if err := insertBinding(ctx, db, "twitch", "twitch-"+deviceExternalID(t), account); err != nil {
		t.Errorf("a twitch identity beside the discord one: %v", err)
	}
	other := newAccount(t, db)
	if err := insertBinding(ctx, db, "discord", second, other); err != nil {
		t.Errorf("the same method on another account: %v", err)
	}
}

// 00005 is backward compatible: it applies over a database that holds device, Steam and
// Google bindings, is safe to run twice, and goes down and up again. Scratch database.
func TestTheOneIdentityPerMethodMigrationKeepsOldRowsAndIsSafeToRunTwice(t *testing.T) {
	url := testdb.Scratch(t)
	testdb.MigrateTo(t, url, 4)
	ctx := context.Background()
	db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	account := newAccount(t, db)
	for _, b := range [][2]string{{"device", "hmac2:" + deviceExternalID(t)}, {"steam", "76561197960287930"}, {"google", "g-sub-1"}} {
		if err := insertBinding(ctx, db, b[0], b[1], account); err != nil {
			t.Fatal(err)
		}
	}

	// newAccount's own binding is there too, so compare with what the account held before
	// the migration rather than with the three written above.
	methods := func() string {
		var m string
		if err := db.Pool.QueryRow(ctx,
			`SELECT string_agg(method, ',' ORDER BY method) FROM identity_binding WHERE account_id = $1`, account).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	before := methods()
	if before != "device,google,steam,test-method" {
		t.Fatalf("bindings before the migration = %s", before)
	}

	testdb.MigrateTo(t, url, 5)
	if after := methods(); after != before {
		t.Fatalf("bindings after the migration = %s, want %s", after, before)
	}
	for _, stmt := range upStatements(t, "00005_one_identity_per_method.sql") {
		if _, err := db.Pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("running the Up statements a second time: %v", err)
		}
	}
	if err := insertBinding(ctx, db, "steam", "76561197960287931", account); !isUniqueViolation(err) {
		t.Errorf("a second Steam identity after the migration = %v, want a unique violation", err)
	}
	testdb.MigrateTo(t, url, 4)
	testdb.MigrateTo(t, url, 5)
}

// design/21 §6: link and unlink attempts are audited with methods of their own. The
// method column is plain text with no CHECK, so they need no schema change.
func TestTheAuditAcceptsLinkAndUnlinkMethods(t *testing.T) {
	db, ctx := testDB(t)
	for _, method := range []string{"steam", "google", "link:steam", "link:google", "unlink:steam", "unlink:device"} {
		req := "req-" + deviceExternalID(t)
		if err := db.RecordLoginEvent(ctx, store.LoginEvent{Method: method, Outcome: store.EventInvalid, RequestID: req}); err != nil {
			t.Errorf("record a %q event: %v", method, err)
			continue
		}
		if n := countWhere(t, db, `SELECT count(*) FROM auth_login_event WHERE request_id = $1 AND method = $2`, req, method); n != 1 {
			t.Errorf("%q: %d rows, want 1", method, n)
		}
	}
}

// design/21 §3.1: a ticket's replay record is swept once it has expired, and kept until
// then.
func TestTheReaperSweepsExpiredProviderCredentials(t *testing.T) {
	db, ctx := testDB(t)
	now := time.Now()
	expired, live := tokenHash(t), tokenHash(t)
	for hash, at := range map[string]time.Time{string(expired): now.Add(-time.Minute), string(live): now.Add(10 * time.Minute)} {
		if _, err := db.Pool.Exec(ctx,
			`INSERT INTO provider_credential_seen (method, credential_hash, expires_at) VALUES ('steam', $1, $2)`,
			[]byte(hash), at); err != nil {
			t.Fatal(err)
		}
	}

	res, err := db.Reap(ctx, reapInput(now))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ran || res.Credentials < 1 {
		t.Errorf("sweep = %+v, want it to run and delete at least one credential", res)
	}
	seen := func(hash []byte) int {
		return countWhere(t, db, `SELECT count(*) FROM provider_credential_seen WHERE credential_hash = $1`, hash)
	}
	if seen(expired) != 0 {
		t.Error("an expired ticket record survived the sweep")
	}
	if seen(live) != 1 {
		t.Error("a ticket record still inside its window was swept")
	}
}
