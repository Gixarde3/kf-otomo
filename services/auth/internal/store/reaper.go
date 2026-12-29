// The reaper (01-auth R30, R31): bounded retention for the tables that grow with every
// login and refresh.

package store

import (
	"context"
	"fmt"
	"time"
)

// ReaperLockKey is the Postgres advisory lock a sweep holds, so two replicas of auth
// never sweep at once. It is "authreap" in ASCII.
const ReaperLockKey int64 = 0x6175746872656170

// MinCreateBudgetRetention is the shortest create_budget retention accepted: the current
// window and the one before it, so a refusal near the top of the hour still has its row.
const MinCreateBudgetRetention = 2 * time.Hour

// ReapBatch is how many rows one delete statement removes. Each batch commits on its own,
// so a large backlog never holds one long transaction or one long row lock.
const ReapBatch = 5000

// ReapInput is one sweep. A zero RefreshRetention or LoginEventRetention keeps those rows
// (no sweep of that table); a CreateBudgetRetention under MinCreateBudgetRetention is
// raised to it.
type ReapInput struct {
	Now                   time.Time
	RefreshRetention      time.Duration // AUTH_RETENTION_REFRESH_TOKENS (was AUTH_REFRESH_RETENTION)
	LoginEventRetention   time.Duration // AUTH_RETENTION_LOGIN_EVENTS (was AUTH_LOGIN_EVENT_RETENTION)
	CreateBudgetRetention time.Duration // AUTH_RETENTION_CREATE_BUDGET
	Grace                 time.Duration // AUTH_REFRESH_REUSE_GRACE
}

// ReapResult reports what a sweep deleted. Ran is false when another sweep held the
// lock, in which case nothing was deleted.
type ReapResult struct {
	Ran           bool
	RefreshTokens int64
	Budgets       int64
	Events        int64
	Credentials   int64 // provider_credential_seen rows past their expiry (design/21 §3.1)
}

// Reap runs one sweep under ReaperLockKey, taken without waiting on a connection of its
// own and held for the whole sweep, so a second replica skips rather than double-sweeps.
// Each table is deleted in batches of ReapBatch rows, each its own transaction:
//
//   - refresh_token rows revoked, or expired, for longer than RefreshRetention. A spent
//     row's revocation time is its rotated_at; a row revoked without a rotation (logout,
//     a session revoke) has no recorded time, so its created_at stands in, which can
//     only delete it earlier, never keep a usable token;
//   - create_budget rows whose window started more than CreateBudgetRetention ago;
//   - auth_login_event rows older than LoginEventRetention;
//   - provider_credential_seen rows whose expires_at has passed: a ticket that old is
//     refused by Steam anyway, so its replay record has nothing left to stop.
//
// erased_account is never swept: a tombstone is a keyed hash that names nobody, and it is
// the only record that an account was erased at its owner's request.
//
// A spent row rotated inside the grace window is never deleted, whatever the retention:
// it is the evidence reuse detection needs (R31). Rows a refresh is spending are locked
// FOR UPDATE by that refresh, so the delete waits for it rather than racing it.
func (d *DB) Reap(ctx context.Context, in ReapInput) (ReapResult, error) {
	// The lock is transaction-scoped, in a transaction of its own that only holds it, so it is
	// released with that transaction (and by Postgres when a killed copy's connection closes)
	// and works unchanged behind a transaction pooler, where a session lock and its unlock could
	// land on different server connections (design/46 §2.2). The work itself runs on other pool
	// connections, one batch per statement, as before.
	lock, err := d.Pool.Begin(ctx)
	if err != nil {
		return ReapResult{}, fmt.Errorf("reap: begin: %w", err)
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, ReaperLockKey).Scan(&locked); err != nil {
		return ReapResult{}, fmt.Errorf("reap: take the lock: %w", err)
	}
	if !locked {
		return ReapResult{}, nil
	}

	batched := func(what, sql string, args ...any) (int64, error) {
		var total int64
		for {
			tag, err := d.Pool.Exec(ctx, sql, append(args, ReapBatch)...)
			if err != nil {
				return total, fmt.Errorf("reap: %s: %w", what, err)
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < ReapBatch {
				return total, nil
			}
		}
	}

	res := ReapResult{Ran: true}
	if in.RefreshRetention > 0 {
		cutoff := in.Now.Add(-in.RefreshRetention)
		if res.RefreshTokens, err = batched("refresh tokens",
			`DELETE FROM refresh_token WHERE token_id IN (
			   SELECT token_id FROM refresh_token
			   WHERE ((revoked AND coalesce(rotated_at, created_at) < $1) OR expires_at < $1)
			     AND (rotated_at IS NULL OR rotated_at < $2)
			   LIMIT $3)`,
			cutoff, in.Now.Add(-in.Grace)); err != nil {
			return res, err
		}
	}

	budget := max(in.CreateBudgetRetention, MinCreateBudgetRetention)
	if res.Budgets, err = batched("creation budgets",
		`DELETE FROM create_budget WHERE ctid IN (
		   SELECT ctid FROM create_budget WHERE window_start < $1 LIMIT $2)`,
		in.Now.Add(-budget)); err != nil {
		return res, err
	}

	if in.LoginEventRetention > 0 {
		if res.Events, err = batched("login events",
			`DELETE FROM auth_login_event WHERE event_id IN (
			   SELECT event_id FROM auth_login_event WHERE created_at < $1 LIMIT $2)`,
			in.Now.Add(-in.LoginEventRetention)); err != nil {
			return res, err
		}
	}

	if res.Credentials, err = batched("provider credentials",
		`DELETE FROM provider_credential_seen WHERE (method, credential_hash) IN (
		   SELECT method, credential_hash FROM provider_credential_seen WHERE expires_at < $1 LIMIT $2)`,
		in.Now); err != nil {
		return res, err
	}
	return res, nil
}
