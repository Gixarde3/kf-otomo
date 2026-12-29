// Package identity is the boundary between authenticating a caller and the account
// they are (01-auth §11.2).
//
// A Provider verifies one kind of credential and returns a Subject: which method, and
// the stable external identifier that method gives the caller. It never sees an
// account, never touches the database and never signs anything. The Resolver turns a
// Subject into exactly one account, finding or creating it under the creation policy,
// in the same transaction that starts the caller's session. Nothing above this package
// needs to know which provider ran: adding a way to log in is a new Provider, with no
// change to a handler, the store or the token issuer.
package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// Subject is who a provider says the caller is.
type Subject struct {
	// Method names the provider, and is identity_binding.method.
	Method string
	// ExternalID is the provider's stable identifier for the caller, as stored in
	// identity_binding.external_id. It is never a secret the caller could replay: the
	// device provider stores an HMAC, never the device_id.
	ExternalID string
	// LegacyExternalID is an older stored form of the same identity, looked up only
	// when ExternalID has no binding and rewritten to ExternalID on a hit (01-auth R10).
	// Empty for every provider but the device one while its legacy lookup is on.
	LegacyExternalID string
	// DisplayHint is the safe label written to a binding this subject creates
	// (design/21 §5.3). Empty for the device provider.
	DisplayHint string
	// SingleUse, when set, is the credential's single-use record: the transaction that
	// resolves or links the subject writes it first and refuses a credential already
	// written (design/21 §3.1). The provider computes it but never stores it.
	SingleUse *store.SingleUse
}

// Observer counts what an external provider's checks ended in and times its outbound
// calls (design/21 §12). The server's metrics implement it; nil observes nothing.
type Observer interface {
	ProviderCheck(method, result string)
	ProviderRequest(method string, d time.Duration)
}

// The result label of auth_provider_checks_total.
const (
	CheckOK            = "ok"
	CheckInvalid       = "invalid"
	CheckReplayed      = "replayed"
	CheckBanned        = "banned"
	CheckKeyRefused    = "key_refused"
	CheckUnavailable   = "unavailable"
	CheckNotConfigured = "not_configured"
	CheckRateLimited   = "rate_limited"
)

// CheckResults is every value of the result label, so the series exist from the first
// scrape.
var CheckResults = []string{CheckOK, CheckInvalid, CheckReplayed, CheckBanned, CheckKeyRefused,
	CheckUnavailable, CheckNotConfigured, CheckRateLimited}

// Provider verifies one kind of credential.
type Provider interface {
	// Method is the identity_binding.method of every Subject it returns.
	Method() string
	// Usage is the message of the 400 validation_failed answered for a body that is
	// not this provider's documented shape.
	Usage() string
	// Authenticate verifies the credential in a login request's JSON body. It returns
	// ErrMalformed for a body of the wrong shape, a *Refusal for a credential it will
	// not accept, or the caller's Subject.
	Authenticate(ctx context.Context, body json.RawMessage) (Subject, error)
}

// ErrMalformed is returned by a Provider for a body that is not its documented shape.
var ErrMalformed = errors.New("identity: the body is not the provider's shape")

// ErrNotFound is returned by Resolve when createIfMissing is false and the subject has
// no account.
var ErrNotFound = errors.New("identity: no account for this subject")

// Refusal is a credential a provider will not accept. It holds what the response says
// and the only two facts about the credential that may be logged: its length and the
// name of the check it failed. Never the credential.
type Refusal struct {
	// Status is 400 for a credential of the wrong form, 401 for one that failed
	// verification, 403 for a banned identity, and 503 when the provider could not be
	// asked or is not configured: the server's failure, not the caller's.
	Status  int
	Code    string // the COM-5 code, also the refusal's log message
	Message string
	Length  int
	Check   string
	// RetryAfter, when positive, is sent as Retry-After.
	RetryAfter time.Duration
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("identity: %s (%s, length %d)", r.Code, r.Check, r.Length)
}

// LoginStore is the one store call a resolution makes. *store.DB satisfies it.
type LoginStore interface {
	Login(ctx context.Context, in store.LoginInput) (store.LoginResult, error)
}

// Start is the session a resolution begins, written in the same transaction as the
// account work: the first refresh token of a new family, the login's audit row, and
// the creation budget a new account is charged to.
type Start struct {
	RefreshHash      []byte
	RefreshExpiresAt time.Time
	Event            store.LoginEvent
	Quota            *store.CreateQuota // nil creates freely
}

// Resolver resolves subjects to accounts over the store.
type Resolver struct {
	Logins LoginStore
}

// Resolve returns the one account bound to s, creating it when it is missing and
// createIfMissing is true, and begins the session in start, all in one transaction.
// With createIfMissing false a missing subject is ErrNotFound and nothing is written.
// The result reports a quota refusal (QuotaExceeded) rather than an error, because it is
// an answer to the caller and not a failure.
func (r Resolver) Resolve(ctx context.Context, s Subject, createIfMissing bool, start Start) (store.LoginResult, error) {
	res, err := r.Logins.Login(ctx, store.LoginInput{
		Method:           s.Method,
		ExternalID:       s.ExternalID,
		LegacyExternalID: s.LegacyExternalID,
		RefreshHash:      start.RefreshHash,
		RefreshExpiresAt: start.RefreshExpiresAt,
		Event:            start.Event,
		Quota:            start.Quota,
		NoCreate:         !createIfMissing,
		DisplayHint:      s.DisplayHint,
		SingleUse:        s.SingleUse,
	})
	if err != nil {
		return store.LoginResult{}, err
	}
	if res.NotFound {
		return store.LoginResult{}, ErrNotFound
	}
	return res, nil
}
