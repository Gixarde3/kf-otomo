// The login handler, for every identity provider, and POST /auth/anonymous, the device
// login. The client sends the device_id it generated on first launch; the same
// device_id always resolves to the same account, and so to the same `sub`.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// maxLoginBody bounds the request body. A valid body is well under 200 bytes; the cap
// only has to be generous enough that no honest client ever meets it.
const maxLoginBody = 4 << 10

// LoginStore is the subset of *store.DB the login handler needs: the login itself, one
// transaction that resolves the binding, starts the refresh family and writes the
// audit row, and the audit row on its own for an attempt that never gets that far.
type LoginStore interface {
	Login(ctx context.Context, in store.LoginInput) (store.LoginResult, error)
	RecordLoginEvent(ctx context.Context, ev store.LoginEvent) error
}

// TokenIssuer signs an access token for a subject in one session, the login's refresh
// family. *token.Signer satisfies it.
type TokenIssuer interface {
	Issue(sub, sid string, now time.Time) (string, error)
}

// AnonymousDeps is everything a login handler needs.
type AnonymousDeps struct {
	Logins LoginStore
	// Pepper keys every device external_id, and the address and User-Agent hashes in
	// the login audit. Required.
	Pepper *pepper.Pepper
	// LegacyLookup is AUTH_DEVICE_LEGACY_LOOKUP: also look for, and convert, a
	// binding stored under the pre-pepper SHA-256 form.
	LegacyLookup bool

	Issuer     TokenIssuer
	AccessTTL  time.Duration
	RefreshTTL time.Duration
	// CreateQuotaPerHour is AUTH_CREATE_QUOTA_PER_IP_HOUR; 0 creates freely.
	CreateQuotaPerHour int
	Logger             *slog.Logger
	Outcomes           Outcomes // may be nil
	// Checks counts a single-use credential refused as replayed (design/21 §12). nil
	// counts nothing; only an external provider's subject carries one.
	Checks identity.Observer
}

// bodyCapped is a provider whose request body may exceed maxLoginBody: a Steam ticket.
type bodyCapped interface{ MaxBody() int64 }

// bodyLimit is provider's request-body cap: its own when it states one, else the
// device login's.
func bodyLimit(provider identity.Provider) int64 {
	if c, ok := provider.(bodyCapped); ok {
		return c.MaxBody()
	}
	return maxLoginBody
}

// writeRefusal answers a provider's refusal and reports whether it was the server's
// failure (a 5xx) rather than the caller's.
func writeRefusal(w http.ResponseWriter, r *http.Request, log *slog.Logger, status int, refusal *identity.Refusal) bool {
	// The length and the name of the check are what an operator needs to find a broken
	// client; the credential never leaves the provider.
	log.LogAttrs(r.Context(), slog.LevelInfo, refusal.Code,
		slog.Int("length", refusal.Length),
		slog.String("check", refusal.Check),
		slog.String("request_id", RequestID(r.Context())),
	)
	if refusal.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(refusal.RetryAfter.Seconds()))))
	}
	WriteError(w, r, status, refusal.Code, refusal.Message)
	return refusal.Status >= http.StatusInternalServerError
}

// schemaVersion versions the whole login/refresh body (06 §12, AUTH-8.4). It changes
// only for a change a client written against the previous version would misread.
// Dropping the "services" hand-off (D2) was not one: every client already fell back to
// {gateway}/api/player/session when it was missing.
const schemaVersion = 1

// loginResponse is the success body of /auth/anonymous and /auth/refresh: one shape,
// so the client has one parser for both. Build it with newLoginResponse.
//
// It carries tokens only. Auth does not tell a client where to go next (D2, settled
// 2026-09-29): the client knows the gateway's base URL and the fixed path of each
// service behind it (06 §12), and learns a game server's address from Session's
// party.launching event when its lobby launches (design/14-launch-handoff.md §3, §7).
type loginResponse struct {
	SchemaVersion int    `json:"schema_version"`
	AccessToken   string `json:"access_token"`
	ExpiresIn     int64  `json:"expires_in"`
	RefreshToken  string `json:"refresh_token"`
}

func newLoginResponse(access string, accessTTL time.Duration, refresh string) loginResponse {
	return loginResponse{
		SchemaVersion: schemaVersion,
		AccessToken:   access,
		ExpiresIn:     int64(accessTTL.Seconds()),
		RefreshToken:  refresh,
	}
}

// Anonymous returns the POST /auth/anonymous handler: the login handler with the
// device provider.
func Anonymous(deps AnonymousDeps) http.HandlerFunc {
	return Login(deps, identity.Device{Pepper: deps.Pepper, LegacyLookup: deps.LegacyLookup})
}

// Login returns a login handler for one identity provider (01-auth §11.2). The
// provider verifies the credential and names the subject; everything else, the audit,
// the creation quota, the resolution to one account, the refresh family and the
// tokens, is the same for every provider, and this handler does not know which one ran.
func Login(deps AnonymousDeps, provider identity.Provider) http.HandlerFunc {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	resolver := identity.Resolver{Logins: deps.Logins}
	method := provider.Method()

	return func(w http.ResponseWriter, r *http.Request) {
		// Every attempt is one auth_login_event (§5.6). The event carries the HMACs of
		// the address and User-Agent and the request ID, never the values.
		ev := store.LoginEvent{
			Method:    method,
			IPHash:    hashOf(deps.Pepper, pepper.NamespaceIP, clientAddress(r)),
			UAHash:    hashOf(deps.Pepper, pepper.NamespaceUA, r.UserAgent()),
			RequestID: RequestID(r.Context()),
		}
		record := func(outcome string) {
			e := ev
			e.Outcome = outcome
			if err := deps.Logins.RecordLoginEvent(r.Context(), e); err != nil {
				log.LogAttrs(r.Context(), slog.LevelError, "cannot record the login event",
					slog.String("outcome", outcome),
					slog.Any("error", err),
					slog.String("request_id", RequestID(r.Context())),
				)
			}
		}

		var raw json.RawMessage
		var subject identity.Subject
		err := decodeBodyLimit(w, r, &raw, bodyLimit(provider))
		if err == nil {
			subject, err = provider.Authenticate(r.Context(), raw)
		}
		var refusal *identity.Refusal
		switch {
		case errors.As(err, &refusal):
			// A refusal creates nothing and charges nothing; it is one audit row (R7). A
			// provider that could not be asked is the server's failure, not the caller's.
			if writeRefusal(w, r, log, refusal.Status, refusal) {
				record(store.EventError)
				countLogin(deps.Outcomes, ResultError, false)
				return
			}
			record(store.EventInvalid)
			countLogin(deps.Outcomes, ResultInvalid, false)
			return
		case err != nil:
			record(store.EventInvalid)
			writeValidationFailed(w, r, provider.Usage())
			countLogin(deps.Outcomes, ResultInvalid, false)
			return
		}

		// Every login starts a new refresh family, so logging out on one install
		// never ends a session another install of the same identity holds. The family
		// is started in the login's transaction, and the access token carries it as sid.
		now := time.Now()
		refresh, refreshHash, err := newRefreshToken()
		if err != nil {
			record(store.EventError)
			internalError(w, r, log, "mint refresh token", err)
			countLogin(deps.Outcomes, ResultError, false)
			return
		}
		start := identity.Start{
			RefreshHash:      refreshHash,
			RefreshExpiresAt: now.Add(deps.RefreshTTL),
			Event:            ev,
		}
		// The budget is keyed on the same HMAC of the client address as the audit row. A
		// request with no address at all shares one budget with every other such request,
		// rather than escaping the quota.
		if deps.CreateQuotaPerHour > 0 {
			key := ev.IPHash
			if key == nil {
				key = deps.Pepper.Derive(pepper.NamespaceIP, "")
			}
			start.Quota = &store.CreateQuota{KeyHash: key, Limit: deps.CreateQuotaPerHour, Now: now}
		}
		res, err := resolver.Resolve(r.Context(), subject, true, start)
		if err != nil {
			record(store.EventError)
			internalError(w, r, log, method+" login", err)
			countLogin(deps.Outcomes, ResultError, false)
			return
		}
		if res.Replayed {
			// The single-use credential was accepted before (design/21 §3.1): the same
			// answer as any other verification failure.
			if deps.Checks != nil {
				deps.Checks.ProviderCheck(method, identity.CheckReplayed)
			}
			log.LogAttrs(r.Context(), slog.LevelInfo, "invalid_credential",
				slog.String("check", identity.CheckReplayed),
				slog.String("request_id", RequestID(r.Context())),
			)
			record(store.EventInvalid)
			WriteError(w, r, http.StatusUnauthorized, "invalid_credential", "the credential is not valid")
			countLogin(deps.Outcomes, ResultInvalid, false)
			return
		}
		if res.QuotaExceeded {
			record(store.EventQuota)
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
			WriteError(w, r, http.StatusTooManyRequests, "quota_exceeded",
				"too many new accounts from this address; try again later")
			countLogin(deps.Outcomes, ResultQuota, false)
			return
		}
		created := res.Created
		if created {
			countCreated(deps.Outcomes, method)
		}

		access, err := deps.Issuer.Issue(res.AccountID, res.FamilyID, now)
		if err != nil {
			internalError(w, r, log, "issue access token", err)
			countLogin(deps.Outcomes, ResultError, created)
			return
		}

		// Token responses must never be cached by anything between here and the client.
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, newLoginResponse(access, deps.AccessTTL, refresh))
		countLogin(deps.Outcomes, ResultOK, created)
	}
}

// decodeBody decodes exactly one JSON value from a size-capped body into dst. Trailing
// data after the value is an error, so a body that is two concatenated objects cannot
// be half-read.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeBodyLimit(w, r, dst, maxLoginBody)
}

// decodeBodyLimit is decodeBody with a cap of limit bytes.
func decodeBodyLimit(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON body")
	}
	return nil
}
