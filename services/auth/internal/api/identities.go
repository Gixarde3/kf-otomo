// GET /auth/identities, POST /auth/identities/{steam|google} and
// DELETE /auth/identities/{method}: a signed-in player's ways to sign in (design/21 §2,
// §5).
//
// A link takes the same body as that provider's sign-in and never an external_id: a
// Steam id is public, so a route that bound one without a ticket would let anyone test
// whether a Steam user has an account here (design/21 §14). A link never creates an
// account and never starts a session.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// IdentityStore is the subset of *store.DB the identities routes need.
type IdentityStore interface {
	ListIdentities(ctx context.Context, accountID string) ([]store.Identity, error)
	LinkIdentity(ctx context.Context, in store.LinkInput) (store.LinkOutcome, error)
	UnlinkIdentity(ctx context.Context, in store.UnlinkInput) (store.UnlinkResult, error)
	RecordLoginEvent(ctx context.Context, ev store.LoginEvent) error
}

// The result label of auth_identity_changes_total.
const (
	ChangeOK           = "ok"
	ChangeTaken        = "taken"
	ChangeMethodTaken  = "method_taken"
	ChangeLastIdentity = "last_identity"
	ChangeInvalid      = "invalid"
	ChangeError        = "error"
)

// ChangeResults is every value of that label.
var ChangeResults = []string{ChangeOK, ChangeTaken, ChangeMethodTaken, ChangeLastIdentity, ChangeInvalid, ChangeError}

// The action label of auth_identity_changes_total.
const (
	ActionLink   = "link"
	ActionUnlink = "unlink"
)

// IdentityChanges counts links and unlinks (design/21 §12). The server's metrics
// implement it; nil counts nothing.
type IdentityChanges interface {
	IdentityChange(action, method, result string)
}

// IdentitiesDeps is everything the identities routes need.
type IdentitiesDeps struct {
	Store    IdentityStore
	Verifier BearerVerifier
	Pepper   *pepper.Pepper
	Changes  IdentityChanges
	Checks   identity.Observer
	Logger   *slog.Logger
	// Known is the set of methods this deployment names (the built-in providers and each
	// configured generic one). Only these are metric label values; any other well-formed
	// method, such as one whose provider was removed from configuration, is still
	// unlinkable and counted as "other", so metrics stay low cardinality.
	Known map[string]bool
}

// identityView is one binding on the wire: no external_id but the display hint.
type identityView struct {
	Method      string  `json:"method"`
	LinkedAt    string  `json:"linked_at"`
	LastLoginAt *string `json:"last_login_at"`
	DisplayHint *string `json:"display_hint"`
}

type identitiesResponse struct {
	SchemaVersion int            `json:"schema_version"`
	Identities    []identityView `json:"identities"`
}

// identityViews converts the store's bindings to the wire form shared by the player
// routes and the internal admin read.
func identityViews(list []store.Identity) []identityView {
	out := make([]identityView, 0, len(list))
	for _, id := range list {
		v := identityView{Method: id.Method, LinkedAt: rfc3339(id.LinkedAt), DisplayHint: id.DisplayHint}
		if id.LastLoginAt != nil {
			s := rfc3339(*id.LastLoginAt)
			v.LastLoginAt = &s
		}
		out = append(out, v)
	}
	return out
}

// ListIdentities returns the GET /auth/identities handler.
func ListIdentities(deps IdentitiesDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		writeIdentities(w, r, log, deps.Store, claims.Subject)
	}
}

func writeIdentities(w http.ResponseWriter, r *http.Request, log *slog.Logger, s IdentityStore, account string) {
	list, err := s.ListIdentities(r.Context(), account)
	if err != nil {
		internalError(w, r, log, "list identities", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, identitiesResponse{SchemaVersion: schemaVersion, Identities: identityViews(list)})
}

// LinkIdentity returns the POST /auth/identities/{method} handler for one provider.
//
// A credential that fails verification is 422, not the sign-in route's 401: this route
// is authenticated, and the SDK answers a 401 on an authenticated call by refreshing,
// retrying and then signing the player out (design/21 §4).
func LinkIdentity(deps IdentitiesDeps, provider identity.Provider) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	method := provider.Method()
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		ev := store.LoginEvent{
			AccountID: claims.Subject,
			Method:    store.LinkEventMethod(method),
			IPHash:    hashOf(deps.Pepper, pepper.NamespaceIP, clientAddress(r)),
			UAHash:    hashOf(deps.Pepper, pepper.NamespaceUA, r.UserAgent()),
			RequestID: RequestID(r.Context()),
		}
		refuse := func(outcome, result string) {
			e := ev
			e.Outcome = outcome
			if err := deps.Store.RecordLoginEvent(r.Context(), e); err != nil {
				log.LogAttrs(r.Context(), slog.LevelError, "cannot record the link event",
					slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			}
			countChange(deps.Changes, ActionLink, method, result)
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
			status := refusal.Status
			if status == http.StatusUnauthorized {
				status = http.StatusUnprocessableEntity
			}
			if writeRefusal(w, r, log, status, refusal) {
				refuse(store.EventError, ChangeError)
				return
			}
			refuse(store.EventInvalid, ChangeInvalid)
			return
		case err != nil:
			writeValidationFailed(w, r, provider.Usage())
			refuse(store.EventInvalid, ChangeInvalid)
			return
		}

		outcome, err := deps.Store.LinkIdentity(r.Context(), store.LinkInput{
			AccountID:   claims.Subject,
			Method:      subject.Method,
			ExternalID:  subject.ExternalID,
			DisplayHint: subject.DisplayHint,
			SingleUse:   subject.SingleUse,
			Event:       ev,
		})
		if err != nil {
			internalError(w, r, log, "link "+method, err)
			refuse(store.EventError, ChangeError)
			return
		}
		switch outcome {
		case store.LinkAdded, store.LinkAlreadyLinked:
			countChange(deps.Changes, ActionLink, method, ChangeOK)
			writeIdentities(w, r, log, deps.Store, claims.Subject)
		case store.LinkTaken:
			WriteError(w, r, http.StatusConflict, "identity_taken", "this identity is already linked to another account")
			refuse(store.EventInvalid, ChangeTaken)
		case store.LinkMethodTaken:
			WriteError(w, r, http.StatusConflict, "method_already_linked",
				"this account already has a different "+method+" identity; unlink it first")
			refuse(store.EventInvalid, ChangeMethodTaken)
		case store.LinkReplayed:
			if deps.Checks != nil {
				deps.Checks.ProviderCheck(method, identity.CheckReplayed)
			}
			log.LogAttrs(r.Context(), slog.LevelInfo, "invalid_credential",
				slog.String("check", identity.CheckReplayed), slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusUnprocessableEntity, "invalid_credential", "the credential is not valid")
			refuse(store.EventInvalid, ChangeInvalid)
		case store.LinkNoAccount:
			// Erased while the access token is still alive: the token is no longer good
			// for anything, and the SDK's refresh will find the session gone.
			WriteError(w, r, http.StatusUnauthorized, "invalid_token", bearerMessage("invalid_token"))
			refuse(store.EventInvalid, ChangeInvalid)
		}
	}
}

// methodName is the shape of a binding method an unlink accepts: a built-in or a generic
// provider's configured name (config.providerName), so a provider taken out of
// configuration leaves no binding the player cannot remove.
var methodName = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)

// otherMethod is the metric label of a well-formed method this deployment does not name.
const otherMethod = "other"

// labelMethod is method as a metric label.
func (d IdentitiesDeps) labelMethod(method string) string {
	if d.Known[method] {
		return method
	}
	return otherMethod
}

// UnlinkIdentity returns the DELETE /auth/identities/{method} handler. It keeps the
// caller's own session and revokes every other one (design/21 §5.5).
func UnlinkIdentity(deps IdentitiesDeps) http.HandlerFunc {
	log := loggerOr(deps.Logger)
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := requirePlayer(w, r, deps.Verifier)
		if !ok {
			return
		}
		method := r.PathValue("method")
		if !methodName.MatchString(method) {
			WriteError(w, r, http.StatusBadRequest, "invalid_method", "method must be the name of a sign-in method, such as device, steam or google")
			return
		}
		ev := store.LoginEvent{
			AccountID: claims.Subject,
			Method:    store.UnlinkEventMethod(method),
			IPHash:    hashOf(deps.Pepper, pepper.NamespaceIP, clientAddress(r)),
			UAHash:    hashOf(deps.Pepper, pepper.NamespaceUA, r.UserAgent()),
			RequestID: RequestID(r.Context()),
		}
		refuse := func(outcome, result string) {
			e := ev
			e.Outcome = outcome
			if err := deps.Store.RecordLoginEvent(r.Context(), e); err != nil {
				log.LogAttrs(r.Context(), slog.LevelError, "cannot record the unlink event",
					slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			}
			countChange(deps.Changes, ActionUnlink, deps.labelMethod(method), result)
		}

		res, err := deps.Store.UnlinkIdentity(r.Context(), store.UnlinkInput{
			AccountID: claims.Subject, Method: method, KeepFamily: claims.Sid, Event: ev,
		})
		if err != nil {
			internalError(w, r, log, "unlink "+method, err)
			refuse(store.EventError, ChangeError)
			return
		}
		switch res.Outcome {
		case store.UnlinkRemoved, store.UnlinkNotLinked:
			countChange(deps.Changes, ActionUnlink, deps.labelMethod(method), ChangeOK)
			w.WriteHeader(http.StatusNoContent)
		case store.UnlinkLast:
			WriteError(w, r, http.StatusConflict, "last_identity",
				"this is the account's only way to sign in; link another before removing it")
			refuse(store.EventInvalid, ChangeLastIdentity)
		case store.UnlinkNoAccount:
			WriteError(w, r, http.StatusUnauthorized, "invalid_token", bearerMessage("invalid_token"))
			refuse(store.EventInvalid, ChangeInvalid)
		}
	}
}

func countChange(c IdentityChanges, action, method, result string) {
	if c != nil {
		c.IdentityChange(action, method, result)
	}
}
