// The device login as one transaction, and the login audit (01-auth §5.6).
//
// A login resolves its binding, starts a refresh family and writes its
// auth_login_event row in one transaction, so the audit can never say a login happened
// that did not, or miss one that did. An attempt that never reaches that transaction
// (a refused device_id, a server failure) is recorded on its own by RecordLoginEvent.

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Outcomes of auth_login_event, as the table's CHECK constraint names them.
const (
	EventOK      = "ok"
	EventInvalid = "invalid"
	EventQuota   = "quota"
	EventError   = "error"
)

// LoginEvent is one auth_login_event row. It holds no device_id, external_id, token,
// address or User-Agent: IPHash and UAHash are HMACs under the deployment pepper, and
// nil when there was nothing to hash.
type LoginEvent struct {
	AccountID      string // "" for an attempt that resolved no account
	Method         string
	Outcome        string
	CreatedAccount bool
	IPHash         []byte
	UAHash         []byte
	RequestID      string
}

// LoginInput is one login that passed admission.
type LoginInput struct {
	Method           string
	ExternalID       string
	LegacyExternalID string // "" skips the legacy lookup (AUTH_DEVICE_LEGACY_LOOKUP=false)

	// The first token of the login's refresh family.
	RefreshHash      []byte
	RefreshExpiresAt time.Time

	// Event carries the request's hashes and ID. Login fills in the account, the
	// outcome and created_account itself.
	Event LoginEvent

	// Quota, when set, charges a new account to a creation budget. nil creates freely
	// (AUTH_CREATE_QUOTA_PER_IP_HOUR=0).
	Quota *CreateQuota

	// NoCreate makes the login find-only: a missing binding is reported as NotFound,
	// and nothing is written. The zero value creates, as every login did before.
	NoCreate bool

	// DisplayHint is written to a binding this login creates (design/21 §5.3). "" leaves
	// it null, as for every device binding.
	DisplayHint string
	// SingleUse, when set, makes the credential single use: it is recorded as the
	// transaction's first write, and a credential already recorded refuses the login
	// with Replayed (design/21 §3.1). nil for a provider whose credential needs none.
	SingleUse *SingleUse
}

// SingleUse is one accepted provider credential: its SHA-256, never the value, kept in
// provider_credential_seen until ExpiresAt.
type SingleUse struct {
	Method    string
	Hash      []byte
	ExpiresAt time.Time
}

// CreateQuota is one creation budget: at most Limit new accounts per one-hour window for
// KeyHash, which is HMAC(pepper, "ip:" || client address) (01-auth R24).
type CreateQuota struct {
	KeyHash []byte
	Limit   int
	Now     time.Time
}

// createBudgetWindow is the length of one create_budget window.
const createBudgetWindow = time.Hour

// LoginResult is a login that committed, or one the quota refused.
type LoginResult struct {
	AccountID string
	FamilyID  string
	Created   bool // this attempt's insert created the account

	// QuotaExceeded is set when the login would have created an account and the
	// budget was spent. Nothing was written; RetryAfter is what is left of the window.
	QuotaExceeded bool
	RetryAfter    time.Duration

	// NotFound is set when a NoCreate login found no binding. Nothing was written.
	NotFound bool

	// Replayed is set when the login's SingleUse credential was already recorded, by an
	// earlier login or a concurrent one. Nothing was written.
	Replayed bool
}

// Login runs one device login in a single transaction: find the binding, or convert a
// legacy one (R10), or create the account and its binding; stamp the binding's
// last_login_at; insert the first token of a new refresh family; write the ok event.
//
// Two first logins for one binding can race, as in FindOrCreateAccount. The loser's
// binding insert waits for the winner and then affects no row, so the loser rolls back
// everything it wrote, account included, and runs once more, when it finds the winner's
// binding. Only the winner's event has created_account set.
func (d *DB) Login(ctx context.Context, in LoginInput) (LoginResult, error) {
	for range 2 {
		res, lost, err := d.loginOnce(ctx, in)
		if err != nil || !lost {
			return res, err
		}
	}
	return LoginResult{}, errors.New("login: lost the race for a new binding twice")
}

// loginOnce is one attempt at Login. lost is true when a concurrent login took the
// binding first; nothing was written and the caller should try again.
func (d *DB) loginOnce(ctx context.Context, in LoginInput) (res LoginResult, lost bool, err error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return LoginResult{}, false, fmt.Errorf("login: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if in.SingleUse != nil {
		fresh, err := recordSingleUse(ctx, tx, *in.SingleUse)
		if err != nil {
			return LoginResult{}, false, err
		}
		if !fresh {
			return LoginResult{Replayed: true}, false, nil
		}
	}

	res.AccountID, err = findAccount(ctx, tx, in.Method, in.ExternalID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return LoginResult{}, false, err
	}
	if res.AccountID == "" && in.LegacyExternalID != "" {
		res.AccountID, err = rewriteLegacyBinding(ctx, tx, in.Method, in.LegacyExternalID, in.ExternalID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return LoginResult{}, false, err
		}
	}
	if res.AccountID == "" && in.NoCreate {
		return LoginResult{NotFound: true}, false, nil
	}
	if res.AccountID == "" {
		// Only a create is charged, never a find, so players behind one shared address
		// can always log back in (R24). The charge is in this transaction: a create that
		// loses the race below rolls its charge back with everything else.
		if in.Quota != nil {
			ok, retry, err := chargeCreate(ctx, tx, *in.Quota)
			if err != nil {
				return LoginResult{}, false, err
			}
			if !ok {
				return LoginResult{QuotaExceeded: true, RetryAfter: retry}, false, nil
			}
		}
		res.AccountID, err = insertAccount(ctx, tx, in.Method, in.ExternalID)
		if err != nil {
			return LoginResult{}, false, err
		}
		if res.AccountID == "" {
			return LoginResult{}, true, nil
		}
		res.Created = true
		if in.DisplayHint != "" {
			if _, err := tx.Exec(ctx,
				`UPDATE identity_binding SET display_hint = $3 WHERE method = $1 AND external_id = $2`,
				in.Method, in.ExternalID, in.DisplayHint); err != nil {
				return LoginResult{}, false, fmt.Errorf("login: write the display hint: %w", err)
			}
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE identity_binding SET last_login_at = now() WHERE method = $1 AND external_id = $2`,
		in.Method, in.ExternalID); err != nil {
		return LoginResult{}, false, fmt.Errorf("login: stamp last_login_at: %w", err)
	}
	res.FamilyID, err = insertRefreshToken(ctx, tx, res.AccountID, in.RefreshHash, in.RefreshExpiresAt)
	if err != nil {
		return LoginResult{}, false, err
	}
	ev := in.Event
	ev.AccountID, ev.Method, ev.Outcome, ev.CreatedAccount = res.AccountID, in.Method, EventOK, res.Created
	if err := insertLoginEvent(ctx, tx, ev); err != nil {
		return LoginResult{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LoginResult{}, false, fmt.Errorf("login: commit: %w", err)
	}
	return res, false, nil
}

// chargeCreate takes one unit of q's budget for the current window inside tx, and
// reports false, with the time left in the window, when it is spent. The upsert only
// counts up while under the limit, so a refusal changes nothing; the row stays locked
// until tx ends, which serialises creates from one address and no others.
func chargeCreate(ctx context.Context, tx querier, q CreateQuota) (bool, time.Duration, error) {
	window := q.Now.UTC().Truncate(createBudgetWindow)
	var count int
	err := tx.QueryRow(ctx,
		`INSERT INTO create_budget (window_start, key_kind, key_hash, count) VALUES ($1, 'ip', $2, 1)
		 ON CONFLICT (window_start, key_kind, key_hash)
		 DO UPDATE SET count = create_budget.count + 1 WHERE create_budget.count < $3
		 RETURNING count`,
		window, q.KeyHash, q.Limit).Scan(&count)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, window.Add(createBudgetWindow).Sub(q.Now), nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("login: charge the creation budget: %w", err)
	}
	return true, 0, nil
}

// recordSingleUse records s inside tx and reports false when it was already recorded.
// A concurrent transaction recording the same credential makes this insert wait for it:
// if that one commits, this one finds the row; if it rolls back, this one records it.
func recordSingleUse(ctx context.Context, q querier, s SingleUse) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO provider_credential_seen (method, credential_hash, expires_at) VALUES ($1, $2, $3)
		 ON CONFLICT (method, credential_hash) DO NOTHING`,
		s.Method, s.Hash, s.ExpiresAt)
	if err != nil {
		return false, fmt.Errorf("record the %s credential as used: %w", s.Method, err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordLoginEvent writes one auth_login_event outside any login transaction, for an
// attempt that was refused or failed before one could commit (R7).
func (d *DB) RecordLoginEvent(ctx context.Context, ev LoginEvent) error {
	return insertLoginEvent(ctx, d.Pool, ev)
}

func insertLoginEvent(ctx context.Context, q querier, ev LoginEvent) error {
	var account *string
	if ev.AccountID != "" {
		account = &ev.AccountID
	}
	if _, err := q.Exec(ctx,
		`INSERT INTO auth_login_event (account_id, method, outcome, created_account, ip_hash, ua_hash, request_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		account, ev.Method, ev.Outcome, ev.CreatedAccount, ev.IPHash, ev.UAHash, ev.RequestID); err != nil {
		return fmt.Errorf("insert %s login event: %w", ev.Outcome, err)
	}
	return nil
}
