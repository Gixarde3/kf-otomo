// Linking and unlinking provider identities (design/21 §5.2, §5.4): GET, POST and
// DELETE /auth/identities.
//
// Link and unlink each run in one transaction that locks the account row first, so two
// changes to one account's bindings serialise: two links of different Steam ids at once
// cannot both win, and two unlinks of an account's last two methods cannot leave it with
// none. A sign-in does not take the lock; the binding's primary key orders it against a
// concurrent link of the same identity.

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The audit methods of a link and an unlink: the action and the provider, so an
// attempt that is not a login never pretends to be one (design/21 §6).
func LinkEventMethod(method string) string   { return "link:" + method }
func UnlinkEventMethod(method string) string { return "unlink:" + method }

// A link insert can violate the binding's primary key (a sign-in took the identity) or
// the partial index of migration 00004 (the account gained an identity of the method).
const (
	oneProviderPerAccount  = "identity_binding_one_provider_per_account" // migration 00004, steam and google
	oneIdentityPerMethod   = "identity_binding_one_identity_per_method"  // migration 00005, every method but device
	uniqueViolationSQLCode = "23505"
)

// Identity is one binding as the account's owner and staff may see it: never the
// external_id of a device, and nothing that could be replayed.
type Identity struct {
	Method      string
	LinkedAt    time.Time
	LastLoginAt *time.Time
	DisplayHint *string
}

// ListIdentities returns the account's bindings, oldest first. An account with none, or
// no account at all, is an empty list.
func (d *DB) ListIdentities(ctx context.Context, accountID string) ([]Identity, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT method, created_at, last_login_at, display_hint FROM identity_binding
		 WHERE account_id = $1 ORDER BY created_at, method`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list identities: %w", err)
	}
	defer rows.Close()
	out := []Identity{}
	for rows.Next() {
		var id Identity
		if err := rows.Scan(&id.Method, &id.LinkedAt, &id.LastLoginAt, &id.DisplayHint); err != nil {
			return nil, fmt.Errorf("list identities: scan: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list identities: %w", err)
	}
	return out, nil
}

// LinkOutcome is what a link did.
type LinkOutcome int

const (
	LinkAdded         LinkOutcome = iota + 1 // the binding was created
	LinkAlreadyLinked                        // the identity was already on this account; nothing changed
	LinkTaken                                // the identity is bound to another account
	LinkMethodTaken                          // this account already has a different identity of the method
	LinkReplayed                             // the single-use credential was used before
	LinkNoAccount                            // the account no longer exists
)

// LinkInput is one link of a verified provider identity to the caller's account.
type LinkInput struct {
	AccountID   string
	Method      string
	ExternalID  string
	DisplayHint string
	SingleUse   *SingleUse
	// Event carries the request's hashes and ID; the account, method and outcome are set
	// here, and it is written only for a link that commits (added or already linked).
	Event LoginEvent
}

// LinkIdentity binds in.ExternalID to in.AccountID in one transaction (design/21 §5.4).
// Only LinkAdded and LinkAlreadyLinked commit; every other outcome writes nothing, and
// the caller records its refusal on its own.
func (d *DB) LinkIdentity(ctx context.Context, in LinkInput) (LinkOutcome, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("link identity: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if in.SingleUse != nil {
		fresh, err := recordSingleUse(ctx, tx, *in.SingleUse)
		if err != nil {
			return 0, err
		}
		if !fresh {
			return LinkReplayed, nil
		}
	}
	if ok, err := lockAccount(ctx, tx, in.AccountID); err != nil || !ok {
		return LinkNoAccount, err
	}

	owner, err := findAccount(ctx, tx, in.Method, in.ExternalID)
	switch {
	case err == nil && owner == in.AccountID:
		return commitLink(ctx, tx, in, LinkAlreadyLinked)
	case err == nil:
		return LinkTaken, nil
	case !errors.Is(err, ErrNotFound):
		return 0, err
	}

	var other int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM identity_binding WHERE account_id = $1 AND method = $2`,
		in.AccountID, in.Method).Scan(&other); err != nil {
		return 0, fmt.Errorf("link identity: count %s bindings: %w", in.Method, err)
	}
	if other > 0 {
		return LinkMethodTaken, nil
	}

	var hint *string
	if in.DisplayHint != "" {
		hint = &in.DisplayHint
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO identity_binding (method, external_id, account_id, display_hint) VALUES ($1, $2, $3, $4)`,
		in.Method, in.ExternalID, in.AccountID, hint); err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == uniqueViolationSQLCode {
			// A sign-in committed the same identity after our lookup: it owns it now.
			if pg.ConstraintName == oneProviderPerAccount || pg.ConstraintName == oneIdentityPerMethod {
				return LinkMethodTaken, nil
			}
			return LinkTaken, nil
		}
		return 0, fmt.Errorf("link identity: insert %s binding: %w", in.Method, err)
	}
	return commitLink(ctx, tx, in, LinkAdded)
}

func commitLink(ctx context.Context, tx pgx.Tx, in LinkInput, outcome LinkOutcome) (LinkOutcome, error) {
	ev := in.Event
	ev.AccountID, ev.Method, ev.Outcome, ev.CreatedAccount = in.AccountID, LinkEventMethod(in.Method), EventOK, false
	if err := insertLoginEvent(ctx, tx, ev); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("link identity: commit: %w", err)
	}
	return outcome, nil
}

// UnlinkOutcome is what an unlink did.
type UnlinkOutcome int

const (
	UnlinkRemoved   UnlinkOutcome = iota + 1 // the method's bindings were deleted
	UnlinkNotLinked                          // the account has no binding of the method; nothing changed
	UnlinkLast                               // removing it would leave the account no way in
	UnlinkNoAccount                          // the account no longer exists
)

// UnlinkInput is one unlink.
type UnlinkInput struct {
	AccountID string
	Method    string
	// KeepFamily is the caller's own refresh family (the token's sid), which survives
	// the unlink; every other live family of the account is revoked (design/21 §5.5).
	KeepFamily string
	Event      LoginEvent
}

// UnlinkResult reports an unlink.
type UnlinkResult struct {
	Outcome         UnlinkOutcome
	RevokedFamilies int64
}

// UnlinkIdentity removes the account's bindings of in.Method in one transaction,
// refusing to remove the last way in, and revokes every other session of the account.
// UnlinkRemoved and UnlinkNotLinked commit with an ok event; the others write nothing.
func (d *DB) UnlinkIdentity(ctx context.Context, in UnlinkInput) (UnlinkResult, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return UnlinkResult{}, fmt.Errorf("unlink identity: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if ok, err := lockAccount(ctx, tx, in.AccountID); err != nil || !ok {
		return UnlinkResult{Outcome: UnlinkNoAccount}, err
	}
	var total, ofMethod int
	if err := tx.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE method = $2) FROM identity_binding WHERE account_id = $1`,
		in.AccountID, in.Method).Scan(&total, &ofMethod); err != nil {
		return UnlinkResult{}, fmt.Errorf("unlink identity: count bindings: %w", err)
	}

	res := UnlinkResult{Outcome: UnlinkNotLinked}
	switch {
	case ofMethod == 0:
		// A no-op: nothing changed, so nothing is audited. Writing a row here would let any
		// signed-in caller fill auth_login_event with made-up method names.
		return res, nil
	case ofMethod == total:
		return UnlinkResult{Outcome: UnlinkLast}, nil
	default:
		if _, err := tx.Exec(ctx,
			`DELETE FROM identity_binding WHERE account_id = $1 AND method = $2`, in.AccountID, in.Method); err != nil {
			return UnlinkResult{}, fmt.Errorf("unlink identity: delete %s bindings: %w", in.Method, err)
		}
		tag, err := tx.Exec(ctx,
			`UPDATE refresh_token SET revoked = true
			 WHERE account_id = $1 AND NOT revoked AND ($2 = '' OR family_id::text <> $2)`,
			in.AccountID, in.KeepFamily)
		if err != nil {
			return UnlinkResult{}, fmt.Errorf("unlink identity: revoke other sessions: %w", err)
		}
		res = UnlinkResult{Outcome: UnlinkRemoved, RevokedFamilies: tag.RowsAffected()}
	}

	ev := in.Event
	ev.AccountID, ev.Method, ev.Outcome, ev.CreatedAccount = in.AccountID, UnlinkEventMethod(in.Method), EventOK, false
	if err := insertLoginEvent(ctx, tx, ev); err != nil {
		return UnlinkResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return UnlinkResult{}, fmt.Errorf("unlink identity: commit: %w", err)
	}
	return res, nil
}

// lockAccount takes the account row's lock for the rest of tx, and reports false when
// the account no longer exists.
func lockAccount(ctx context.Context, tx pgx.Tx, accountID string) (bool, error) {
	var found string
	err := tx.QueryRow(ctx, `SELECT account_id::text FROM account WHERE account_id = $1 FOR UPDATE`, accountID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock account: %w", err)
	}
	return true, nil
}
