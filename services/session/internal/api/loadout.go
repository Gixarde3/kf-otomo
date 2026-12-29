// Loadout routes (LO-4): GET and PUT /loadout.
//
// A player reads and replaces their own loadout. The player is always the verified
// token's subject: nothing in the path, query or body can name another player, so there
// is no route by which one player reads or writes someone else's loadout.
//
// The revision travels as an HTTP precondition. GET answers with the document and its
// revision in ETag; PUT must say which revision it last read in If-Match ("0" for a
// first save, meaning "I expect no loadout yet"). A stale revision is refused with 409
// and the document as it is now, so the client can start again from it.
//
// What a stored loadout looks like is Config's business: PUT checks the document against
// the schema for its version before anything is written (internal/loadout), and the
// document is stored whole. The routes name no game's slots or items.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/loadout"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// LoadoutStore is where loadouts are kept: *loadoutcache.Repo (Postgres with the Valkey
// cache in front). The lifetime is the rules' lifetime_seconds: a loadout older than it
// reads as absent and is cleared by the next save, and zero means loadouts never expire.
// Handler tests supply a fake.
type LoadoutStore interface {
	GetLive(ctx context.Context, player uuid.UUID, schemaVersion int, lifetime time.Duration) (store.Loadout, error)
	PutLive(ctx context.Context, player uuid.UUID, schemaVersion, expectedRevision int, document json.RawMessage, lifetime time.Duration) (store.Loadout, error)
}

// LoadoutRules checks a submitted loadout and says which schema version is current and
// how long a loadout lives: *loadout.Validator.
type LoadoutRules interface {
	Validate(ctx context.Context, doc []byte) error
	Policy(ctx context.Context) (loadout.Policy, error)
}

// retryAfterRulesSeconds is what a 503 for unreadable rules tells the client to wait.
const retryAfterRulesSeconds = "2"

// loadoutConflictBody is the 409 for a stale write: the usual error, plus the loadout as
// it is now.
type loadoutConflictBody struct {
	Error   errorDetail     `json:"error"`
	Current json.RawMessage `json:"current,omitempty"`
}

// loadoutInvalidBody is the 422 for a document that breaks the schema: the usual error,
// plus every problem found, each with the JSON pointer of the field at fault.
type loadoutInvalidBody struct {
	Error  errorDetail     `json:"error"`
	Issues []loadout.Issue `json:"issues"`
}

// loadoutVersionBody is the 422 for a schema version the rules do not define.
type loadoutVersionBody struct {
	Error         errorDetail `json:"error"`
	KnownVersions []int       `json:"known_versions"`
}

// getLoadout serves GET /loadout: the player's loadout in the current schema version, or
// 404 loadout_not_found when nothing is saved yet or the saved one has outlived the game's
// lifetime (the client then starts from an empty document and saves it with If-Match: 0).
func (h *Handlers) getLoadout(w http.ResponseWriter, r *http.Request) {
	if !h.loadoutConfigured(w, r) {
		return
	}
	policy, ok := h.loadoutPolicy(w, r)
	if !ok {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()

	l, err := h.Loadouts.GetLive(r.Context(), player, policy.ActiveVersion, policy.Lifetime)
	if errors.Is(err, store.ErrLoadoutNotFound) {
		WriteError(w, r, http.StatusNotFound, "loadout_not_found",
			"no loadout is saved yet; send one with PUT and If-Match: 0")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeLoadout(w, l)
}

// putLoadout serves PUT /loadout: replace the player's loadout with the request body.
func (h *Handlers) putLoadout(w http.ResponseWriter, r *http.Request) {
	if !h.loadoutConfigured(w, r) {
		return
	}

	header := r.Header.Get("If-Match")
	if strings.TrimSpace(header) == "" {
		WriteError(w, r, http.StatusPreconditionRequired, "precondition_required",
			"If-Match is required: send the revision you last read, or 0 for a first save")
		return
	}
	expected, ok := parseRevision(header)
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "invalid_if_match",
			"If-Match must be a revision number, such as 3 or \"3\"")
		return
	}

	// One byte over the limit is read so that "exactly at the limit" and "over it" can be
	// told apart; the validator makes the same check, but reading without a bound would
	// let a client make Session buffer whatever it likes first.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, loadout.MaxDocumentBytes+1))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeLoadoutError(w, r, loadout.ErrTooLarge)
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "the request body could not be read")
		return
	}

	// Nothing is written unless the document passes. A refusal leaves the stored loadout
	// and its revision exactly as they were.
	if err := h.LoadoutRules.Validate(r.Context(), body); err != nil {
		h.loadoutFailure(w, r, err)
		return
	}

	// Validate has accepted the document, so it is an object with a whole-number
	// schema_version that the rules define.
	var head struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		h.internalError(w, r, err)
		return
	}
	policy, ok := h.loadoutPolicy(w, r)
	if !ok {
		return
	}
	if !h.checkReadyLock(w, r, policy) {
		return
	}
	if head.SchemaVersion != policy.ActiveVersion {
		WriteError(w, r, http.StatusConflict, "schema_version_outdated",
			"this loadout is in schema version "+strconv.Itoa(head.SchemaVersion)+
				"; the current version is "+strconv.Itoa(policy.ActiveVersion))
		return
	}

	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	l, err := h.Loadouts.PutLive(r.Context(), player, policy.ActiveVersion, expected, body, policy.Lifetime)
	if err != nil {
		var conflict *store.LoadoutConflictError
		switch {
		case errors.As(err, &conflict):
			w.Header().Set("ETag", etag(conflict.Current.Revision))
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusConflict, loadoutConflictBody{
				Error: errorDetail{
					Code:      "revision_conflict",
					Message:   "the loadout changed since you read it; here is the current one",
					RequestID: RequestID(r.Context()),
				},
				Current: conflict.Current.Document,
			})
		case errors.Is(err, store.ErrLoadoutNotFound):
			// The caller named a revision for a loadout that is not there. It is working
			// from something Session no longer has, and the way out is to read again.
			WriteError(w, r, http.StatusConflict, "loadout_not_found",
				"there is no saved loadout at that revision; read it again or save with If-Match: 0")
		default:
			h.internalError(w, r, err)
		}
		return
	}
	h.announceLoadoutChange(r, player, l.Revision)
	writeLoadout(w, l)
}

// checkReadyLock enforces ready_policy "lock": a player who is ready in their party may not
// save a loadout until they un-ready, so what they confirmed is what the party sees and
// what a launch uses. It writes the 409 and returns false when the save must be refused.
// Under any other policy, or for a player who is not in a party, it allows the save.
//
// It fails closed: if the policy is lock and the party cannot be read, the save is not
// accepted, because letting it through would defeat the lock exactly when something is
// wrong.
func (h *Handlers) checkReadyLock(w http.ResponseWriter, r *http.Request, policy loadout.Policy) bool {
	if policy.ReadyPolicy != loadout.ReadyLock || h.Parties == nil {
		return true
	}
	me := caller(r)
	party, err := h.Parties.GetParty(r.Context(), me)
	if errors.Is(err, store.ErrNotInParty) {
		return true
	}
	if err != nil {
		h.internalError(w, r, err)
		return false
	}
	for _, m := range party.Members {
		if m.PlayerID == me && m.Ready {
			WriteError(w, r, http.StatusConflict, "loadout_locked",
				"you are ready; un-ready to change your loadout")
			return false
		}
	}
	return true
}

// announceLoadoutChange tells the other members of the player's party that their loadout
// moved on, so a loadout screen can show a teammate's picks as they make them. It carries
// the revision and not the loadout: the teammate reads it with GET /party/loadouts, and
// that route is where "members only" is enforced. Like every event it is a hint. The save
// is already committed, so a player outside a party, or an event that cannot be sent,
// changes nothing for the caller.
func (h *Handlers) announceLoadoutChange(r *http.Request, player uuid.UUID, revision int) {
	if h.Parties == nil || h.Publisher == nil {
		return
	}
	party, err := h.Parties.GetParty(r.Context(), player.String())
	if err != nil {
		if !errors.Is(err, store.ErrNotInParty) && h.Log != nil {
			h.Log.LogAttrs(r.Context(), slog.LevelWarn, "loadout change not announced",
				slog.String("error", err.Error()),
				slog.String("request_id", RequestID(r.Context())),
			)
		}
		return
	}
	var notices []store.Notice
	for _, m := range party.Members {
		if m.PlayerID == player.String() {
			continue
		}
		notices = append(notices, store.Notice{
			PlayerID: m.PlayerID,
			Type:     events.TypePartyLoadoutChanged,
			Payload: map[string]any{
				"party_id":  party.ID,
				"player_id": player.String(),
				"revision":  revision,
			},
		})
	}
	h.publish(r, notices)
}

// partyLoadoutEntry is one member in GET /party/loadouts. Loadout is null for a member who
// has not saved one, or whose has expired; Revision is then 0.
type partyLoadoutEntry struct {
	PlayerID string          `json:"player_id"`
	Revision int             `json:"revision"`
	Loadout  json.RawMessage `json:"loadout"`
}

// partyLoadoutsResponse is the body of GET /party/loadouts.
type partyLoadoutsResponse struct {
	PartyID string              `json:"party_id"`
	Members []partyLoadoutEntry `json:"members"`
}

// partyLoadouts serves GET /party/loadouts: the loadout of every member of the caller's
// party, the caller's own included, in the party's member order. Only a member can ask,
// and only about their own party: the party is found from the token's subject, so there is
// no way to name another party or player. A player who is not in a party gets 404
// not_in_party.
func (h *Handlers) partyLoadouts(w http.ResponseWriter, r *http.Request) {
	if !h.loadoutConfigured(w, r) || !h.partyStoreReady(w, r) {
		return
	}
	party, err := h.Parties.GetParty(r.Context(), caller(r))
	if err != nil {
		h.writePartyError(w, r, err)
		return
	}
	policy, ok := h.loadoutPolicy(w, r)
	if !ok {
		return
	}

	out := partyLoadoutsResponse{PartyID: party.ID, Members: make([]partyLoadoutEntry, 0, len(party.Members))}
	for _, m := range party.Members {
		id, err := uuid.Parse(m.PlayerID)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		entry := partyLoadoutEntry{PlayerID: m.PlayerID}
		l, err := h.Loadouts.GetLive(r.Context(), id, policy.ActiveVersion, policy.Lifetime)
		switch {
		case err == nil:
			entry.Revision, entry.Loadout = l.Revision, l.Document
		case errors.Is(err, store.ErrLoadoutNotFound):
			// Nothing saved, or expired: the member's entry says so with a null.
		default:
			h.internalError(w, r, err)
			return
		}
		out.Members = append(out.Members, entry)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// loadoutConfigured answers 503 when this instance has no loadout storage or rules, which
// is a deployment problem and not the client's. It never panics on a nil field.
func (h *Handlers) loadoutConfigured(w http.ResponseWriter, r *http.Request) bool {
	if h.Loadouts == nil || h.LoadoutRules == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "loadout_unavailable",
			"loadouts are not available on this server")
		return false
	}
	return true
}

// loadoutPolicy returns the schema version loadouts are read and written in and how long
// they live, or writes the error and returns false.
func (h *Handlers) loadoutPolicy(w http.ResponseWriter, r *http.Request) (loadout.Policy, bool) {
	policy, err := h.LoadoutRules.Policy(r.Context())
	if err != nil {
		h.loadoutFailure(w, r, err)
		return loadout.Policy{}, false
	}
	return policy, true
}

// loadoutFailure maps an error from the rules or the validator onto the response. Errors
// it does not recognise are the server's fault and become the usual 500.
func (h *Handlers) loadoutFailure(w http.ResponseWriter, r *http.Request, err error) {
	if writeLoadoutError(w, r, err) {
		return
	}
	h.internalError(w, r, err)
}

// writeLoadoutError writes the response for err and reports whether it recognised it.
func writeLoadoutError(w http.ResponseWriter, r *http.Request, err error) bool {
	detail := func(code, message string) errorDetail {
		return errorDetail{Code: code, Message: message, RequestID: RequestID(r.Context())}
	}

	var invalid *loadout.InvalidError
	var unknown *loadout.UnknownVersionError
	switch {
	case errors.Is(err, loadout.ErrTooLarge):
		WriteError(w, r, http.StatusRequestEntityTooLarge, "loadout_too_large",
			"the loadout is larger than "+strconv.Itoa(loadout.MaxDocumentBytes)+" bytes")
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusUnprocessableEntity, loadoutInvalidBody{
			Error:  detail("invalid_loadout", "the loadout does not follow the schema; see issues"),
			Issues: invalid.Issues,
		})
	case errors.As(err, &unknown):
		writeJSON(w, http.StatusUnprocessableEntity, loadoutVersionBody{
			Error:         detail("unknown_schema_version", "that schema version is not known; see known_versions"),
			KnownVersions: unknown.Known,
		})
	case errors.Is(err, loadout.ErrNotEnabled):
		WriteError(w, r, http.StatusNotFound, "loadout_not_enabled", "this game has no loadout")
	case errors.Is(err, loadout.ErrRulesUnavailable):
		// The client keeps the player's edit and tries again.
		w.Header().Set("Retry-After", retryAfterRulesSeconds)
		WriteError(w, r, http.StatusServiceUnavailable, "rules_unavailable",
			"the loadout rules could not be read just now; try again")
	default:
		return false
	}
	return true
}

// writeLoadout answers 200 with the stored document, which carries its own revision, and
// repeats the revision in ETag for the next If-Match. It is never cached: the next read
// must see the next write.
func writeLoadout(w http.ResponseWriter, l store.Loadout) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", etag(l.Revision))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(l.Document)
}

// etag is a revision as an entity tag: quoted, as HTTP requires.
func etag(revision int) string { return `"` + strconv.Itoa(revision) + `"` }

// parseRevision reads an If-Match value: a whole number, quoted or not, and optionally
// marked weak. "*" is not accepted, since the point of the header is to name a revision.
func parseRevision(header string) (int, bool) {
	v := strings.TrimSpace(header)
	v = strings.TrimPrefix(v, "W/")
	v = strings.Trim(v, `"`)
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
