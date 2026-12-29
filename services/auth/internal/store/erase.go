// Account erasure (01-auth R28, R29): DELETE /auth/account.

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// MethodErase is the auth_login_event method of an erasure. The row is the record
// that the account existed and was removed at the player's request; it is not a login,
// so it does not carry a login method.
const MethodErase = "erase"

// EraseAccount removes accountID in one transaction: revoke every refresh family,
// delete every refresh_token, identity_binding and the account row, insert the
// erased_account tombstone (accountHash, the HMAC of the id, never the id), and write
// one ok event. It reports whether there was an account to erase: an account already
// gone erases nothing, writes nothing and is not an error, so the caller answers the
// same 204 to a repeat.
//
// The account row is locked first, so a login committing a new refresh family for the
// same account waits; if the erasure wins, that login's insert fails its foreign key
// and the client logs in again, onto a new account.
//
// ev carries the request's hashes and ID; the account, method and outcome are set here.
func (d *DB) EraseAccount(ctx context.Context, accountID string, accountHash []byte, ev LoginEvent) (bool, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("erase account: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	erased, err := eraseAccountTx(ctx, tx, accountID, accountHash, ev)
	if err != nil || !erased {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("erase account: commit: %w", err)
	}
	return true, nil
}

// eraseAccountTx is EraseAccount's work inside tx. It writes nothing and reports false
// when there is no account.
func eraseAccountTx(ctx context.Context, tx pgx.Tx, accountID string, accountHash []byte, ev LoginEvent) (bool, error) {
	var found string
	err := tx.QueryRow(ctx, `SELECT account_id::text FROM account WHERE account_id = $1 FOR UPDATE`, accountID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("erase account: lock: %w", err)
	}

	for _, step := range []struct{ what, sql string }{
		{"revoke families", `UPDATE refresh_token SET revoked = true WHERE account_id = $1 AND NOT revoked`},
		{"delete refresh tokens", `DELETE FROM refresh_token WHERE account_id = $1`},
		{"delete bindings", `DELETE FROM identity_binding WHERE account_id = $1`},
		{"delete account", `DELETE FROM account WHERE account_id = $1`},
	} {
		if _, err := tx.Exec(ctx, step.sql, accountID); err != nil {
			return false, fmt.Errorf("erase account: %s: %w", step.what, err)
		}
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO erased_account (account_hash) VALUES ($1) ON CONFLICT (account_hash) DO NOTHING`,
		accountHash); err != nil {
		return false, fmt.Errorf("erase account: tombstone: %w", err)
	}
	ev.AccountID, ev.Method, ev.Outcome, ev.CreatedAccount = accountID, MethodErase, EventOK, false
	if err := insertLoginEvent(ctx, tx, ev); err != nil {
		return false, err
	}
	return true, nil
}
