package store_test

import (
	"database/sql"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// TestMigrationRoundTrip applies the schema, rolls it all the way back and applies it again, so a
// `Down` that forgets a trigger or a function is a failed test rather than a surprise on the next
// `migrate up`.
func TestMigrationRoundTrip(t *testing.T) {
	url := testdb.URL(t)
	testdb.WithLock(t, url, func(db *sql.DB) {
		if err := testdb.Goose().Up(db, "."); err != nil {
			t.Fatalf("up: %v", err)
		}
		if err := testdb.Goose().DownTo(db, ".", 0); err != nil {
			t.Fatalf("down to 0: %v", err)
		}

		// After a full rollback none of the schema may be left behind: a down migration that
		// left a table would make the next `up` fail on CREATE TABLE.
		var remaining int
		if err := db.QueryRow(`
			SELECT count(*) FROM pg_catalog.pg_tables
			WHERE schemaname = 'public' AND tablename IN
			      ('ledger_account','ledger_entry','ledger_balance','idempotency','match_claim','ledger_budget',
		       'entitlement')`).
			Scan(&remaining); err != nil {
			t.Fatalf("inspect the schema: %v", err)
		}
		if remaining != 0 {
			t.Errorf("%d ledger tables survived the rollback", remaining)
		}

		if err := testdb.Goose().Up(db, "."); err != nil {
			t.Fatalf("up again: %v", err)
		}
	})
}
