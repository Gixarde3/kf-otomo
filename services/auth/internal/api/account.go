// DELETE /auth/account: the player erases their account (01-auth R28, R29).
//
// Erasure is irreversible: there is no undo, no soft delete and no export. Every
// refresh family dies with the account; an access token already issued lives out its
// 15 minutes. A later login with the same device_id finds no binding and creates a new
// account with a new sub, linked to nothing that went before.

package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// AccountEraser is the subset of *store.DB the erasure route needs. erased is false
// when the account was already gone.
type AccountEraser interface {
	EraseAccount(ctx context.Context, accountID string, accountHash []byte, ev store.LoginEvent) (erased bool, err error)
}

// EraseDeps is everything the erasure route needs.
type EraseDeps struct {
	Accounts AccountEraser
	// Pepper keys the tombstone, HMAC(pepper, "account:" || account_id), so the table of
	// erased accounts cannot be read back as a list of ids.
	Pepper   *pepper.Pepper
	Verifier BearerVerifier
	Logger   *slog.Logger
}

// EraseAccount returns the DELETE /auth/account handler. It answers 204 whether or not
// there was still an account to erase, so a repeated request is harmless.
func EraseAccount(deps EraseDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		ev := store.LoginEvent{
			IPHash:    hashOf(deps.Pepper, pepper.NamespaceIP, clientAddress(r)),
			UAHash:    hashOf(deps.Pepper, pepper.NamespaceUA, r.UserAgent()),
			RequestID: RequestID(r.Context()),
		}
		tombstone := deps.Pepper.Derive(pepper.NamespaceAccount, claims.Subject)
		if _, err := deps.Accounts.EraseAccount(r.Context(), claims.Subject, tombstone, ev); err != nil {
			internalError(w, r, log, "erase account", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
