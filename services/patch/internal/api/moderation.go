// Staff moderation of recordings, and the account-erasure hook.
//
// The queue is on the public listener under /api/admin/patch/ with the rest of the staff
// surface: the gateway forwards the prefix, and every route re-verifies the admin-auth token and
// its role here. The roles follow the existing admin routes: viewer reads, live_ops decides
// (hide, unhide, unpublish, approve, dismiss, and downloading the bytes to inspect them), admin
// deletes. Every decision is recorded in recording_moderation_log with the staff account's id.
//
// Nothing here interprets a recording's bytes. The staff download is the same opaque
// attachment a player gets.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// Moderation is what the staff routes need from the index. recording.Repo implements it.
type Moderation interface {
	Queue(ctx context.Context, f recording.QueueFilter) ([]recording.ModerationRow, error)
	Detail(ctx context.Context, id string) (recording.ModerationDetail, error)
	Apply(ctx context.Context, id string, a recording.Action) (recording.ModerationRow, error)
	DeleteByStaff(ctx context.Context, id, actor, note string) (string, error)
	Stats(ctx context.Context) (recording.Stats, error)
	Get(ctx context.Context, id string) (recording.Recording, error)
	SHAReferenced(ctx context.Context, sha string) (bool, error)
	ErasePlayer(ctx context.Context, player string) ([]recording.Removed, int, error)
}

const (
	defaultQueueLimit = 50
	maxQueueLimit     = 200
	maxQueueOffset    = 10000
	maxSmallBody      = 4 << 10
)

// decodeSmallJSON reads a JSON object of at most maxSmallBody bytes into v, refusing unknown
// fields and trailing data. An empty body leaves v untouched and is accepted.
func decodeSmallJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSmallBody))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "the request body is missing or larger than 4 KiB")
		return false
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return true
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "the request body is not the expected JSON object")
		return false
	}
	return true
}

// ModerationQueue serves GET /api/admin/patch/moderation?state=&origin=&uploader=&limit=&offset=.
// state is needs_review (default: reported or awaiting approval), reported, pending, hidden or
// all.
func ModerationQueue(m Moderation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f := recording.QueueFilter{State: q.Get("state"), Origin: q.Get("origin"), Uploader: q.Get("uploader"),
			Limit: defaultQueueLimit}
		if f.State == "" {
			f.State = "needs_review"
		}
		valid := false
		for _, s := range recording.QueueStates {
			valid = valid || s == f.State
		}
		if !valid {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				"state must be one of "+strings.Join(recording.QueueStates, ", "))
			return
		}
		if f.Origin != "" && f.Origin != recording.OriginServer && f.Origin != recording.OriginPlayer {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "origin must be server or player")
			return
		}
		if f.Uploader != "" && !recording.ValidateID(f.Uploader) {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "uploader is not a player id")
			return
		}
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > maxQueueLimit {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 200")
				return
			}
			f.Limit = n
		}
		if raw := q.Get("offset"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 || n > maxQueueOffset {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", "offset must be between 0 and 10000")
				return
			}
			f.Offset = n
		}
		rows, err := m.Queue(r.Context(), f)
		if err != nil {
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"recordings": rows, "count": len(rows), "state": f.State})
	}
}

// ModerationSummary serves GET /api/admin/patch/moderation-summary: the counts behind a badge.
func ModerationSummary(m Moderation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := m.Stats(r.Context())
		if err != nil {
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int64{
			"recordings": s.Recordings, "bytes": s.Bytes, "reported": s.OpenReports, "pending": s.Pending,
		})
	}
}

// ModerationDetail serves GET /api/admin/patch/moderation/{id}.
func ModerationDetail(m Moderation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		d, err := m.Detail(r.Context(), id)
		switch {
		case errors.Is(err, recording.ErrNotFound):
			WriteError(w, r, http.StatusNotFound, "not_found", "no such recording")
		case err != nil:
			internalError(w, r)
		default:
			writeJSON(w, http.StatusOK, d)
		}
	}
}

// ModerationBlob serves GET /api/admin/patch/moderation/{id}/blob: the bytes, for a staff tool
// to inspect. Same headers as every recording download: opaque, attachment, nosniff.
func ModerationBlob(m Moderation, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "staff_blob", rec) }()
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		md, err := m.Get(r.Context(), id)
		if errors.Is(err, recording.ErrNotFound) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		if err != nil {
			internalError(rec, r)
			return
		}
		serveRecordingBytes(rec, r, blobs, md, "not_found")
	}
}

// moderationBody is the optional body of a decision.
type moderationBody struct {
	Note string   `json:"note"`
	Pin  *bool    `json:"pin"`  // approve only; defaults to true
	Tags []string `json:"tags"` // approve only
}

// ModerationAction serves POST /api/admin/patch/moderation/{id}/{action} for one of hide,
// unhide, unpublish, approve and dismiss, and answers the recording's new row.
//
// approve makes the recording public (listed to every player and its bytes readable by every
// player), un-hides it, resolves its open reports, adds the given tags and, unless the body
// says `"pin": false`, pins it against the retention sweep. A tag added here is the staff's, not
// the player's: a rule or a manual list can select it.
func ModerationAction(m Moderation, action string, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "moderate", rec) }()
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		var body moderationBody
		if !decodeSmallJSON(rec, r, &body) {
			return
		}
		if msg := checkNote(body.Note); msg != "" {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", msg)
			return
		}
		a := recording.Action{Kind: action, Actor: actorOf(r), Note: strings.TrimSpace(body.Note)}
		if action == "approve" {
			a.Pin = body.Pin == nil || *body.Pin
			a.Tags = body.Tags
		} else if body.Pin != nil || len(body.Tags) > 0 {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", "pin and tags apply to approve only")
			return
		}
		row, err := m.Apply(r.Context(), id, a)
		switch {
		case errors.Is(err, recording.ErrNotFound):
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
		case errors.Is(err, recording.ErrInvalidTags):
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", err.Error())
		case err != nil:
			internalError(rec, r)
		default:
			writeJSON(rec, http.StatusOK, row)
		}
	}
}

// ModerationDelete serves DELETE /api/admin/patch/moderation/{id}?note=: removes the recording
// and its reports, drops the bytes when nothing else names them, and keeps the history row.
func ModerationDelete(m Moderation, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "moderate", rec) }()
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		note := strings.TrimSpace(r.URL.Query().Get("note"))
		if msg := checkNote(note); msg != "" {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", msg)
			return
		}
		sha, err := m.DeleteByStaff(r.Context(), id, actorOf(r), note)
		switch {
		case errors.Is(err, recording.ErrNotFound):
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		case err != nil:
			internalError(rec, r)
			return
		}
		dropUnreferenced(r.Context(), m, blobs, sha)
		rec.WriteHeader(http.StatusNoContent)
	}
}

// dropUnreferenced removes the bytes of sha when no recording names them any more. Best effort,
// like the internal delete: the index is the authority and a leftover blob is only storage.
func dropUnreferenced(ctx context.Context, m interface {
	SHAReferenced(ctx context.Context, sha string) (bool, error)
}, blobs *recording.Blobs, sha string) {
	if blobs == nil {
		return
	}
	_, _ = blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return m.SHAReferenced(ctx, sha) })
}

// actorOf is the staff account that made the request: the verified token's subject, trimmed to
// the id alphabet's length so a hostile `sub` cannot bloat the history table.
func actorOf(r *http.Request) string {
	c := auth.ClaimsFrom(r.Context())
	if c == nil || c.Subject == "" {
		return "unknown"
	}
	if len(c.Subject) > 128 {
		return c.Subject[:128]
	}
	return c.Subject
}

// PlayerErase serves DELETE /internal/patch/player/{id}/recordings: the account-erasure hook.
// Auth (or an operator with its key) calls it when an account is erased. It removes the
// player's uploads, their membership of other recordings (and any recording left with no
// member), their reports and their quota rows, and drops bytes nothing else names. Idempotent:
// a player with nothing stored is a 200 with zero counts.
func PlayerErase(m Moderation, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "erase", rec) }()
		player := strings.ToLower(r.PathValue("id"))
		if !recording.ValidateID(player) {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidID.Error())
			return
		}
		removed, memberships, err := m.ErasePlayer(r.Context(), player)
		if err != nil {
			internalError(rec, r)
			return
		}
		for _, x := range removed {
			dropUnreferenced(r.Context(), m, blobs, x.SHA)
		}
		writeJSON(rec, http.StatusOK, map[string]int{"recordings_deleted": len(removed), "memberships_removed": memberships})
	}
}
