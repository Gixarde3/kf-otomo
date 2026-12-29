// A player's data as a data subject (design/41): what Auth holds about one account, for
// an export, and the erasure that removes it. Session's privacy orchestrator calls both
// through GET and DELETE /internal/auth/subjects/{player_id}.

package store

import (
	"context"
	"fmt"
	"time"
)

// SubjectRowLimit bounds each exported section: the most recent rows are kept and the
// section is reported truncated.
const SubjectRowLimit = 10000

// SubjectAccount is the account row.
type SubjectAccount struct {
	AccountID string    `json:"account_id"`
	CreatedAt time.Time `json:"created_at"`
}

// SubjectFamily is one refresh family (one sign-in on one device), without any token or hash.
type SubjectFamily struct {
	FamilyID   string    `json:"family_id"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Revoked    bool      `json:"revoked"`
}

// SubjectEvent is one sign-in audit row, without its address and User-Agent hashes.
type SubjectEvent struct {
	At             time.Time `json:"at"`
	Method         string    `json:"method"`
	Outcome        string    `json:"outcome"`
	CreatedAccount bool      `json:"created_account"`
	RequestID      string    `json:"request_id,omitempty"`
}

// SubjectExport is everything Auth holds about one account.
type SubjectExport struct {
	Account    *SubjectAccount
	Identities []Identity
	Families   []SubjectFamily
	Events     []SubjectEvent
	// Truncated names the sections cut at SubjectRowLimit.
	Truncated map[string]bool
}

// ExportSubject reads what Auth holds about accountID. An account that does not exist
// (never created, or erased) has a nil Account; its sign-in events, if any are still
// within retention, are returned all the same.
func (d *DB) ExportSubject(ctx context.Context, accountID string) (SubjectExport, error) {
	out := SubjectExport{Identities: []Identity{}, Families: []SubjectFamily{}, Events: []SubjectEvent{}, Truncated: map[string]bool{}}
	var acc SubjectAccount
	rows, err := d.Pool.Query(ctx, `SELECT account_id::text, created_at FROM account WHERE account_id = $1`, accountID)
	if err != nil {
		return out, fmt.Errorf("export subject: account: %w", err)
	}
	for rows.Next() {
		if err := rows.Scan(&acc.AccountID, &acc.CreatedAt); err != nil {
			rows.Close()
			return out, fmt.Errorf("export subject: account: %w", err)
		}
		a := acc
		out.Account = &a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export subject: account: %w", err)
	}

	ids, err := d.ListIdentities(ctx, accountID)
	if err != nil {
		return out, fmt.Errorf("export subject: %w", err)
	}
	out.Identities = ids

	rows, err = d.Pool.Query(ctx,
		`SELECT family_id::text, min(created_at),
		        max(greatest(created_at, coalesce(rotated_at, created_at))),
		        max(expires_at), bool_and(revoked)
		 FROM refresh_token WHERE account_id = $1
		 GROUP BY family_id ORDER BY min(created_at) DESC, family_id LIMIT $2`,
		accountID, SubjectRowLimit+1)
	if err != nil {
		return out, fmt.Errorf("export subject: families: %w", err)
	}
	for rows.Next() {
		var f SubjectFamily
		if err := rows.Scan(&f.FamilyID, &f.CreatedAt, &f.LastUsedAt, &f.ExpiresAt, &f.Revoked); err != nil {
			rows.Close()
			return out, fmt.Errorf("export subject: families: %w", err)
		}
		out.Families = append(out.Families, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export subject: families: %w", err)
	}
	if len(out.Families) > SubjectRowLimit {
		out.Families, out.Truncated["sessions"] = out.Families[:SubjectRowLimit], true
	}

	rows, err = d.Pool.Query(ctx,
		`SELECT created_at, method, outcome, created_account, request_id
		 FROM auth_login_event WHERE account_id = $1
		 ORDER BY created_at DESC, event_id DESC LIMIT $2`,
		accountID, SubjectRowLimit+1)
	if err != nil {
		return out, fmt.Errorf("export subject: events: %w", err)
	}
	for rows.Next() {
		var e SubjectEvent
		if err := rows.Scan(&e.At, &e.Method, &e.Outcome, &e.CreatedAccount, &e.RequestID); err != nil {
			rows.Close()
			return out, fmt.Errorf("export subject: events: %w", err)
		}
		out.Events = append(out.Events, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export subject: events: %w", err)
	}
	if len(out.Events) > SubjectRowLimit {
		out.Events, out.Truncated["sign_in_events"] = out.Events[:SubjectRowLimit], true
	}
	return out, nil
}

// SubjectAction is what one erasure did to one table.
type SubjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"` // deleted | anonymised | kept
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// EraseSubject erases accountID in one transaction: the account erasure of DELETE
// /auth/account (refresh tokens, bindings and the account deleted, the tombstone and one
// erase event written), and every earlier sign-in event of the account deleted. The erase
// event itself is the record that the erasure happened; it names only the account's random
// id, which nothing resolves any more, and it ages out with the sign-in event retention.
//
// It is idempotent: an account already gone erases nothing and writes no event, and its
// leftover events (if any) are deleted, so a repeat reports zero rows.
func (d *DB) EraseSubject(ctx context.Context, accountID string, accountHash []byte, ev LoginEvent) ([]SubjectAction, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("erase subject: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	count := func(sql string) (int64, error) {
		var n int64
		err := tx.QueryRow(ctx, sql, accountID).Scan(&n)
		return n, err
	}
	var tokens, bindings int64
	if tokens, err = count(`SELECT count(*) FROM refresh_token WHERE account_id = $1`); err != nil {
		return nil, fmt.Errorf("erase subject: count tokens: %w", err)
	}
	if bindings, err = count(`SELECT count(*) FROM identity_binding WHERE account_id = $1`); err != nil {
		return nil, fmt.Errorf("erase subject: count bindings: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM auth_login_event WHERE account_id = $1`, accountID)
	if err != nil {
		return nil, fmt.Errorf("erase subject: events: %w", err)
	}
	events := tag.RowsAffected()
	erased, err := eraseAccountTx(ctx, tx, accountID, accountHash, ev)
	if err != nil {
		return nil, fmt.Errorf("erase subject: %w", err)
	}
	if !erased {
		tokens, bindings = 0, 0
	}
	var accounts, tombstones int64
	if erased {
		accounts, tombstones = 1, 1
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("erase subject: commit: %w", err)
	}
	return []SubjectAction{
		{Table: "account", Rule: "deleted", Rows: accounts},
		{Table: "identity_binding", Rule: "deleted", Rows: bindings, Note: "every way to sign in; a later sign-in with the same credential creates a new, unrelated account"},
		{Table: "refresh_token", Rule: "deleted", Rows: tokens, Note: "every session revoked; an access token already issued lives out its lifetime"},
		{Table: "auth_login_event", Rule: "deleted", Rows: events, Note: "one erase event naming the erased account id is written as the record of the erasure and ages out with the sign-in event retention"},
		{Table: "erased_account", Rule: "kept", Rows: tombstones, Note: "a keyed hash of the account id, never the id, recording that it was erased"},
	}, nil
}
