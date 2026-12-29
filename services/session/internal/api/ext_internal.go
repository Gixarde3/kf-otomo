// The platform's extension route on the internal listener: the instance-declared fields of
// one player, written on that player's behalf.
//
// `ext` never carries value — no balances, no ownership, no grants (design/28-extensions.md)
// — and no player route writes it. The caller is a service with session_matchmaker.key: the
// Matchmaker is what knows a match ended and who was in it, and an award it makes is a fact
// about the player that otomo has no column of its own for. A player-writable `ext` would
// need its own anti-abuse story, which is a design rather than a route.
//
// The value is checked against the document in force (ext.session.player) before anything is
// stored, and a value that does not follow it is a 400 naming the field. With no document
// published, nothing is declared and any non-empty write is refused: silence in Config is
// not permission.
//
// The key in the body is the caller's name for the write — a match id — and it is what makes
// a retry safe: the same key for the same player writes once, and the answer says whether
// this call changed anything. A caller that fails partway through a roster therefore retries
// the whole set, and only the writes it had not reached apply.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/ext"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// ExtStore is the part of the store the ext route uses: *store.DB implements it, and a
// handler test supplies a fake so the status mapping is checked without Postgres.
type ExtStore interface {
	WriteExt(ctx context.Context, in store.ExtWrite) (store.ExtResult, error)
}

// ExtWritePattern is the platform's ext writer on the internal listener. Like the rank
// award it is not in Routes(): that table is the public listener's, and no gateway can reach
// this one.
const ExtWritePattern = "POST /internal/session/players/ext"

// maxExtWriteBody bounds {"player_id","ext","key","merge"}: the value's cap plus room for the
// rest. A body past this is a 413 before any validation runs, which is the right answer for
// a caller that is not sending an extension field at all.
const maxExtWriteBody = ext.MaxBytes + 4<<10

// maxExtWriteKeyLength is the write table's own limit on a key, checked here so a key that
// could not be stored is a 400 that names the field rather than a 500 from Postgres.
const maxExtWriteKeyLength = 200

// extWriteBody is the body of POST /internal/session/players/ext.
type extWriteBody struct {
	PlayerID string          `json:"player_id"`
	Ext      json.RawMessage `json:"ext"`
	Key      string          `json:"key"`
	// Merge makes Ext a shallow merge into the value the player has instead of a
	// replacement. Absent or false replaces.
	Merge bool `json:"merge"`
}

// extWriteResponse is the value after the write, and whether this call changed it. applied is
// false for a replay of a key already applied, which is a success: the caller learns the
// write is in force and that it did not count twice.
type extWriteResponse struct {
	PlayerID string          `json:"player_id"`
	Ext      json.RawMessage `json:"ext"`
	Applied  bool            `json:"applied"`
}

// WritePlayerExt serves POST /internal/session/players/ext. It answers 200 with the value
// whether or not this call changed it; 400 for a body outside the contract or a value the
// published schema refuses (naming the field); 404 player_not_found for a player with no
// profile, which is a caller mistake and not something a retry fixes; 500 when the store
// fails, which a retry may.
func (h *Handlers) WritePlayerExt(w http.ResponseWriter, r *http.Request) {
	if h.Exts == nil {
		h.internalError(w, r, errors.New("no ext store configured"))
		return
	}
	var body extWriteBody
	if !decodeBody(w, r, maxExtWriteBody, &body) {
		return
	}

	playerID, err := uuid.Parse(body.PlayerID)
	if err != nil || playerID == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	key := body.Key
	if strings.TrimSpace(key) == "" {
		WriteError(w, r, http.StatusBadRequest, "missing_key",
			"key is required: it is what makes a retried write apply once, and a match id is what it should be")
		return
	}
	if len(key) > maxExtWriteKeyLength {
		WriteError(w, r, http.StatusBadRequest, "invalid_key",
			"key is longer than the 200 characters a write is stored under")
		return
	}
	if len(body.Ext) == 0 {
		WriteError(w, r, http.StatusBadRequest, "missing_ext",
			"ext is required: send the object to write, or {} to clear it")
		return
	}

	// The schema in force is the only judge of the value. Validation happens before the
	// store, so otomo never writes what it cannot check.
	if err := h.extDocument().Validate(body.Ext); err != nil {
		h.writeExtFailure(w, r, err)
		return
	}

	out, err := h.Exts.WriteExt(r.Context(), store.ExtWrite{
		PlayerID: playerID,
		Ext:      body.Ext,
		Key:      key,
		Merge:    body.Merge,
	})
	switch {
	case errors.Is(err, store.ErrExtPlayerNotFound):
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
		return
	case errors.Is(err, store.ErrExtTooLarge):
		// The column refused what the schema accepted: the document's fields are larger
		// than the bytes otomo stores for one player.
		WriteError(w, r, http.StatusBadRequest, "ext_too_large",
			"the ext value is larger than the "+byteLimitWords(ext.MaxBytes)+" otomo stores for one player")
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, extWriteResponse{
		PlayerID: playerID.String(),
		Ext:      json.RawMessage(out.Ext),
		Applied:  out.Applied,
	})
}

// extDocument returns the ext document in force, or the compiled-in default (nothing
// declared) when no source is wired. A Session without a Patch key therefore still refuses
// non-empty writes rather than storing them unvalidated.
func (h *Handlers) extDocument() *ext.Document {
	if h.ExtRules == nil {
		return ext.Default()
	}
	return h.ExtRules.Current()
}

// writeExtFailure maps a validation failure onto the COM-5 envelope. An unknown key is a 400
// whose message names it ("ext: /elo is not a declared extension field"), with the issues
// carried in details so a client can put each message next to its field.
func (h *Handlers) writeExtFailure(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *ext.InvalidError
	switch {
	case errors.As(err, &invalid):
		WriteErrorDetails(w, r, http.StatusBadRequest, "invalid_ext", err.Error(),
			map[string]any{"issues": invalid.Issues})
	case errors.Is(err, ext.ErrTooLarge):
		WriteError(w, r, http.StatusBadRequest, "ext_too_large",
			"ext is larger than the "+byteLimitWords(ext.MaxBytes)+" otomo stores for one player")
	default:
		// Not a verdict on the value: something went wrong inside the validator.
		h.internalError(w, r, err)
	}
}

// byteLimitWords renders a size limit as a short phrase for an error message.
func byteLimitWords(n int) string {
	if n%(1<<10) == 0 {
		return strconv.Itoa(n>>10) + " KiB"
	}
	return strconv.Itoa(n) + " bytes"
}
