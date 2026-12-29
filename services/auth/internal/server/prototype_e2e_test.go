package server_test

import (
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/testdb"
)

// 01-auth §11.7 step 4 and §13 item 22: with the prototype on in dev, POST
// /auth/prototype twice returns the same sub, through the same resolve-and-issue path as
// the device login, and the account is created once, bound to ("fixture", "subject-1").
// A wrong credential is 401 invalid_credential.
func TestThePrototypeLoginEndToEnd(t *testing.T) {
	e := newE2EWith(t, func(c *config.Config) {
		c.Env = config.EnvDev
		c.PrototypeEnabled = true
	})
	body := `{"credential":"` + identity.FixtureCredential + `"}`
	first, sub := e.ok(t, "/auth/prototype", body)
	_, again := e.ok(t, "/auth/prototype", body)
	if again != sub {
		t.Fatalf("two fixture logins gave subs %s and %s", sub, again)
	}
	e.ok(t, "/auth/refresh", refreshBody(first.RefreshToken))

	db, ctx := testdb.Open(t)
	var accounts int
	if err := db.Pool.QueryRow(ctx,
		`SELECT count(*) FROM identity_binding WHERE method = 'fixture' AND external_id = 'subject-1' AND account_id = $1`,
		sub).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	// The binding is the primary key (method, external_id), so one row means one account,
	// however many runs have shared this test database.
	if accounts != 1 {
		t.Errorf("%d fixture bindings for %s, want 1", accounts, sub)
	}
	e.expect(t, "/auth/prototype", `{"credential":"guess"}`, http.StatusUnauthorized, "invalid_credential")
	e.expect(t, "/auth/prototype", `{}`, http.StatusBadRequest, "validation_failed")
}

// Off by default: without the flag the route does not exist.
func TestThePrototypeRouteIsAbsentByDefault(t *testing.T) {
	e := newE2E(t)
	e.expect(t, "/auth/prototype", `{"credential":"`+identity.FixtureCredential+`"}`, http.StatusNotFound, "not_found")
}
