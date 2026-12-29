// HTTP surface for recorded content: one internal upload/delete pair for the producer, one
// player-facing list and one player-facing download.
//
// The two halves are on different listeners and are authenticated differently, and that
// asymmetry is the design rather than an accident:
//
//   - Upload and delete are on the internal listener (PATCH_INTERNAL_ADDR), behind the D4
//     service key a game server presents. A producer is a machine with a key, not a person,
//     and this listener is never routed to from outside the compose network.
//   - List and download are public routes, and the caller is a player whose Auth-issued
//     token is verified here, in the service, exactly as Session does. Patch does not trust
//     the gateway's word for who the caller is, and it does not need a session: the token's
//     `sub` is the player id the recording index was written against.
//
// A player can only see recordings they are in. That check lives in the repository query,
// not here, so there is one place to get it right.
//
// The list route answers three questions, all of them by the caller's own token:
//
//   - no parameter: the recordings **the caller was in** — the player-scoped join above;
//   - `?tag=<t>`: the newest N tagged t. A tag is an opaque subject the producer chose, so
//     this is the "everything filed under this" tab of a replay screen, and it is not
//     scoped to the caller: a tab keyed by a subject would be empty if it were;
//   - `?list=<name>`: one **curated list**, in the order an operator published, with the
//     entries whose recording is gone omitted rather than served as a hole.
//
// The download route is unchanged and still membership-scoped per recording: widening a
// listing never widens access to bytes.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/curated"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// Field and bound constants for one upload. The metadata is carried as multipart fields
// rather than query parameters or headers because the player list repeats and the meta
// object is JSON: a header cannot hold either without an encoding nobody else would guess,
// and a query string would put a replay's metadata in every access log.
const (
	// maxFieldBytes bounds one text field. Every field is short by construction — an id, a
	// kind, a decimal size, a player id — so this only has to be generous, not exact.
	maxFieldBytes = 4 << 10

	// multipartOverhead is how much body is allowed on top of the recording cap for the
	// part headers and the metadata fields. It bounds the whole request, so a producer
	// cannot spend the platform's memory on fields while claiming a small file.
	multipartOverhead = 1 << 20

	// defaultListLimit and maxListLimit bound one page of "my recordings". There is no
	// cursor: a player's page is the newest N, which is what a client showing "recent
	// matches" needs, and paging further back is deferred until something asks for it.
	defaultListLimit = 50
	maxListLimit     = 200
)

// Recordings is the index the handlers need. recording.Repo is the Postgres implementation;
// a test substitutes its own, which is what keeps the HTTP contract testable without a
// database.
type Recordings interface {
	// Put stores rec and reports whether it created the row. It returns
	// recording.ErrConflict when the id already holds different content.
	Put(ctx context.Context, rec recording.Recording) (recording.Recording, bool, error)
	// Get returns the recording with that id whoever was in it, else recording.ErrNotFound.
	// Only the producer's internal read uses it; a player-facing route must use GetForPlayer.
	Get(ctx context.Context, id string) (recording.Recording, error)
	// GetForPlayer returns the recording only if player is in it, else recording.ErrNotFound.
	GetForPlayer(ctx context.Context, id, player string) (recording.Recording, error)
	// ListForPlayer returns the recordings player was in, newest first.
	ListForPlayer(ctx context.Context, player string, limit int) ([]recording.Recording, error)
	// ListByTag returns the newest limit recordings carrying tag.
	ListByTag(ctx context.Context, tag string, limit int) ([]recording.Recording, error)
	// ByIDs returns the recordings with those ids, in no particular order, omitting the
	// ones that no longer exist.
	ByIDs(ctx context.Context, ids []string) ([]recording.Recording, error)
	// Delete removes one recording, returning the digest it named and whether a row went.
	Delete(ctx context.Context, id string) (sha string, deleted bool, err error)
	// SHAReferenced reports whether any other recording still names sha.
	SHAReferenced(ctx context.Context, sha string) (bool, error)
}

// CuratedLists is the published set of named lists the list route can serve. It is an
// interface so the handler does not import the loader and a test can publish a document
// without a database; curated.Holder is the implementation.
//
// A list that was never published reports ok=false and becomes a 404: "featured" and
// "nothing tagged featured" are different answers, and a client that asks for a list the
// operator has not published should learn that rather than receive an empty tab.
type CuratedLists interface {
	List(name string) ([]string, bool)
}

// RecordingObserver records the outcome of one recording request. The server's metrics
// registry implements it; the interface keeps this package from importing the server and
// lets a test substitute a counter of its own.
type RecordingObserver interface {
	// RecordingRequest counts one request by operation ("upload", "delete", "list",
	// "blob") and the HTTP status it was answered with.
	RecordingRequest(operation, result string)
}

// formError is a refusal the upload handler can produce from any point in the multipart
// loop, carrying the COM-5 code it must be written as.
type formError struct {
	status  int
	code    string
	message string
}

func (e *formError) Error() string { return e.message }

// badForm is the 400 every malformed upload gets.
func badForm(format string, args ...any) error {
	return &formError{status: http.StatusBadRequest, code: "validation_failed",
		message: fmt.Sprintf(format, args...)}
}

// RecordingUpload serves PUT /internal/patch/recording/{id}.
//
// The body is multipart/form-data: the metadata fields, then the bytes in a part named
// "file". Fields may come in any order among the metadata, but "file" must be last,
// because the digest and the declared size are checked against the bytes as they stream
// and nothing is written to the store before they are known.
//
// Uploading is idempotent per id: the same bytes with the same kind and meta are accepted
// again (200, created=false) and a different digest for an existing id is 409
// recording_conflict. Nothing is ever overwritten.
func RecordingUpload(blobs *recording.Blobs, repo Recordings, maxBytes int64, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "upload", rec) }()

		// One recording can be tens of megabytes and the public listener's read timeout is
		// sized for a manifest check. The upload route sets its own budget: the cap below
		// and the request context (a disconnect) bound it, not PATCH_READ_TIMEOUT.
		rc := http.NewResponseController(rec)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})

		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidID.Error())
			return
		}
		if maxBytes <= 0 {
			WriteError(rec, r, http.StatusServiceUnavailable, "not_configured",
				"recording uploads are not configured on this instance")
			return
		}

		// The whole body is bounded, fields included, so the per-file cap cannot be dodged
		// by spending the allowance on metadata parts.
		r.Body = http.MaxBytesReader(rec, r.Body, maxBytes+multipartOverhead)

		mr, err := r.MultipartReader()
		if err != nil {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed",
				"the body must be multipart/form-data")
			return
		}

		f := uploadForm{id: id, seen: make(map[string]bool)}
		err = f.read(mr, blobs, r, maxBytes)
		if err != nil {
			var fe *formError
			if errors.As(err, &fe) {
				WriteError(rec, r, fe.status, fe.code, fe.message)
				return
			}
			// A body cut off by the MaxBytesReader is a recording that was too large, not a
			// server fault: say so with the stable code a client can test for.
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				WriteError(rec, r, http.StatusRequestEntityTooLarge, "recording_too_large",
					fmt.Sprintf("the recording exceeds the %d byte cap", maxBytes))
				return
			}
			WriteError(rec, r, http.StatusInternalServerError, "internal_error",
				"the recording could not be stored")
			return
		}

		stored, created, err := repo.Put(r.Context(), f.recording)
		switch {
		case errors.Is(err, recording.ErrConflict):
			WriteError(rec, r, http.StatusConflict, "recording_conflict",
				"this id already holds a recording with different bytes or metadata")
			return
		case err != nil:
			WriteError(rec, r, http.StatusInternalServerError, "internal_error",
				"the recording could not be indexed")
			return
		}

		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(rec, status, recordingBody{Recording: withTags(stored)})
	}
}

// uploadForm accumulates one upload's metadata and, once the bytes have been stored,
// becomes the recording the index receives.
type uploadForm struct {
	id        string
	kind      string
	sha       string
	size      int64
	meta      json.RawMessage
	players   []string
	tags      []string
	seen      map[string]bool
	recording recording.Recording
	stored    bool
}

// read consumes the multipart body in order, storing the bytes when the "file" part
// arrives. Every error it returns is either a *formError (a refusal with a code) or a
// storage error from recording.Blobs.
func (f *uploadForm) read(mr *multipart.Reader, blobs *recording.Blobs, r *http.Request, maxBytes int64) error {
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return badForm("the multipart body is malformed")
		}

		name := part.FormName()
		switch name {
		case "kind", "sha256", "size", "players", "tags":
			value, err := readField(part, maxFieldBytes)
			if err != nil {
				return err
			}
			if err := f.setField(name, value); err != nil {
				return err
			}
		case "meta":
			value, err := readField(part, recording.MaxMetaBytes)
			if err != nil {
				return err
			}
			if err := f.once(name); err != nil {
				return err
			}
			f.meta = json.RawMessage(value)
		case "file":
			if f.stored {
				return badForm("the body carries more than one file part")
			}
			rec, err := f.build()
			if err != nil {
				return badForm("%v", err)
			}
			if _, err := blobs.Put(r.Context(), part, rec.SHA256, rec.Size, maxBytes); err != nil {
				switch {
				case errors.Is(err, recording.ErrTooLarge):
					// The file part alone was over the cap: the whole-body MaxBytesReader
					// allows a little room for headers, so this is reachable and must not
					// surface as a server fault.
					return &formError{status: http.StatusRequestEntityTooLarge, code: "recording_too_large",
						message: fmt.Sprintf("the recording exceeds the %d byte cap", maxBytes)}
				case errors.Is(err, recording.ErrDigestMismatch):
					return &formError{status: http.StatusBadRequest, code: "digest_mismatch",
						message: "the bytes do not match the declared sha256"}
				case errors.Is(err, recording.ErrSizeMismatch):
					return &formError{status: http.StatusBadRequest, code: "size_mismatch",
						message: "the bytes are not the declared size"}
				}
				return err
			}
			f.recording = rec
			f.stored = true
		default:
			return badForm("unknown form field %q", name)
		}
	}

	if !f.stored {
		return badForm("the body must carry the recording bytes in a final %q part", "file")
	}
	return nil
}

// once refuses a second occurrence of a field that may appear at most once. Last-wins would
// mean a client could store a kind or a digest it did not send first, and reusing a part name
// is never something a correct producer does.
func (f *uploadForm) once(name string) error {
	if f.seen[name] {
		return badForm("the body carries more than one %q field", name)
	}
	f.seen[name] = true
	return nil
}

// setField records one metadata field, validating what can be validated without the bytes.
func (f *uploadForm) setField(name, value string) error {
	// players and tags repeat; every other field may appear at most once.
	if name != "players" && name != "tags" {
		if err := f.once(name); err != nil {
			return err
		}
	}
	switch name {
	case "kind":
		if !recording.ValidateKind(value) {
			return badForm("%v", recording.ErrInvalidKind)
		}
		f.kind = value
	case "sha256":
		if !recording.ValidateSHA(value) {
			return badForm("%v", recording.ErrInvalidSHA)
		}
		f.sha = value
	case "size":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 {
			return badForm("%v", recording.ErrInvalidSize)
		}
		f.size = n
	case "players":
		// Bounded while reading, not after: the list is built from parts the client sends
		// one at a time, and an unbounded one is memory the client chooses to spend.
		if len(f.players) >= recording.MaxPlayers {
			return badForm("players must be 1-%d distinct ids", recording.MaxPlayers)
		}
		f.players = append(f.players, value)
	case "tags":
		// Same reason as players, plus a shape check here rather than at the end: the cap
		// bounds how much of the request's budget a tag list can spend, and the pattern is
		// the only rule a tag has to satisfy. Nothing about the value is interpreted.
		if len(f.tags) >= recording.MaxTags {
			return badForm("%v", recording.ErrInvalidTags)
		}
		if !recording.ValidateTag(value) {
			return badForm("%v: %q", recording.ErrInvalidTags, value)
		}
		f.tags = append(f.tags, value)
	}
	return nil
}

// build validates the accumulated metadata and returns the recording to store. It is called
// only when the file part arrives, so a request that never sends one never validates.
func (f *uploadForm) build() (recording.Recording, error) {
	meta := f.meta
	if len(meta) == 0 {
		meta = json.RawMessage(`{}`)
	}
	rec := recording.Recording{
		ID:      f.id,
		Kind:    f.kind,
		Size:    f.size,
		SHA256:  f.sha,
		Meta:    meta,
		Players: f.players,
		Tags:    f.tags,
	}
	if err := rec.Validate(); err != nil {
		return recording.Recording{}, err
	}
	return rec, nil
}

// RecordingDelete serves DELETE /internal/patch/recording/{id}.
//
// It is idempotent: deleting an id that is not there is 204, not 404, so a producer that
// retries a delete after a timeout gets the success it was after. The bytes are removed
// only once no recording names the digest, because a retried upload can share one.
func RecordingDelete(repo Recordings, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "delete", rec) }()

		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidID.Error())
			return
		}

		sha, deleted, err := repo.Delete(r.Context(), id)
		if err != nil {
			WriteError(rec, r, http.StatusInternalServerError, "internal_error",
				"the recording could not be deleted")
			return
		}
		if deleted {
			// Best effort by design: the index is already the authority. A blob left behind
			// is storage the orphan sweep reclaims, never a recording a client can still read,
			// and a failure here must not turn a completed delete into an error.
			_, _ = blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return repo.SHAReferenced(r.Context(), sha) })
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// RecordingList serves GET /patch/v1/recordings: the recordings the calling player was in,
// a tag's newest N, or one curated list.
//
// The caller is identified by its player token, verified here. There is no way to ask for
// another player's list: the id in the query comes from the token, never from the request.
//
// `?tag=` and `?list=` are mutually exclusive, and asking for both is a 400 rather than a
// silent precedence: a client that sends both is confused about what it is rendering, and
// answering one of them would hide the bug until the tabs look wrong.
//
// An unused tag is `{"recordings":[]}` and not a 404 — tags are an open vocabulary, so
// "nobody used this" is an ordinary answer. A list name that was never published is a 404,
// because a published order is a closed set the operator named. The asymmetry is
// deliberate; see the README.
func RecordingList(repo Recordings, verifier *auth.Verifier, lists CuratedLists, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "list", rec) }()

		player, ok := playerFrom(rec, r, verifier)
		if !ok {
			return
		}
		limit, explicit, err := listLimit(r)
		if err != nil {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}

		query := r.URL.Query()
		tag, list := query.Get("tag"), query.Get("list")
		if tag != "" && list != "" {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed",
				"a list request takes either tag or list, not both")
			return
		}

		switch {
		case list != "":
			serveCurated(rec, r, repo, lists, list, limit, explicit, player)
		case tag != "":
			if !recording.ValidateTag(tag) {
				WriteError(rec, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidTags.Error())
				return
			}
			found, err := repo.ListByTag(r.Context(), tag, pageLimit(limit, explicit))
			if err != nil {
				WriteError(rec, r, http.StatusInternalServerError, "internal_error",
					"the recording index could not be read")
				return
			}
			writeRecordings(rec, found, player)
		default:
			list, err := repo.ListForPlayer(r.Context(), player, pageLimit(limit, explicit))
			if err != nil {
				WriteError(rec, r, http.StatusInternalServerError, "internal_error",
					"the recording index could not be read")
				return
			}
			writeRecordings(rec, list, player)
		}
	}
}

// pageLimit is the default page size for the two newest-first read paths. A curated list
// does not use it: its length is the published order, and truncating it to 50 because the
// caller sent no limit would silently drop entries an operator published.
func pageLimit(limit int, explicit bool) int {
	if explicit {
		return limit
	}
	return defaultListLimit
}

// serveCurated renders one published list.
//
// The order comes from the document, never from the query: the ids are fetched in one
// statement and reordered here, because "newest first" is the wrong answer for a list an
// operator arranged. A published id whose recording no longer exists is **omitted** — a
// delete or a retention sweep must not leave a hole the client renders as an empty row,
// and it must not fail the whole list either. So the response is the published order with
// the survivors, and an empty list stays an empty list.
func serveCurated(w http.ResponseWriter, r *http.Request, repo Recordings, lists CuratedLists, name string, limit int, explicit bool, player string) {
	if !curated.ValidateName(name) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such list")
		return
	}
	if lists == nil {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such list")
		return
	}
	ids, ok := lists.List(name)
	if !ok {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such list")
		return
	}

	// An explicit ?limit= truncates the published order; no limit serves all of it, because
	// the length of a list is part of what the operator published.
	if explicit && limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}

	rows, err := repo.ByIDs(r.Context(), ids)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error",
			"the recording index could not be read")
		return
	}
	byID := make(map[string]recording.Recording, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}

	out := make([]recording.Recording, 0, len(ids))
	for _, id := range ids {
		if row, ok := byID[id]; ok {
			out = append(out, row)
		}
	}
	writeRecordings(w, out, player)
}

// writeRecordings writes the list body, never as JSON null: an empty answer is [].
//
// A player recording that the caller was not in (an approved, public one) is shown without its
// player list and uploader: a public listing exists to be watched, and the ids of the people in
// it are not needed for that. Its participants see the full row, and a game server's recordings
// keep the shape they always had.
func writeRecordings(w http.ResponseWriter, list []recording.Recording, player string) {
	out := make([]recording.Recording, 0, len(list))
	for _, row := range list {
		if row.Origin == recording.OriginPlayer && !contains(row.Players, player) {
			row.Players, row.Uploader = []string{}, ""
		}
		out = append(out, withTags(row))
	}
	writeJSON(w, http.StatusOK, recordingListBody{Recordings: out})
}

// withTags makes a recording's tag array marshal as [] rather than null. "No tags" is an
// empty array; a client decoding `tags` as a list should never have to handle null.
func withTags(rec recording.Recording) recording.Recording {
	if rec.Tags == nil {
		rec.Tags = []string{}
	}
	return rec
}

// RecordingBlob serves GET /patch/v1/recordings/{id}/blob: one recording's bytes, to a
// player who was in it.
//
// The bytes are streamed with http.ServeContent, which owns Range and If-None-Match; the
// strong ETag is the digest, so a client can verify what it downloaded against the digest
// the producer declared without a second request. Cache-Control is private and revalidate,
// not the immutable year the release blobs get: a shared cache must never hold a recording,
// because the same URL answers a different player with a 404.
func RecordingBlob(repo Recordings, blobs *recording.Blobs, verifier *auth.Verifier, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "blob", rec) }()

		player, ok := playerFrom(rec, r, verifier)
		if !ok {
			return
		}
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			// 404 rather than 400: a malformed id cannot name a recording, and a client
			// cannot learn the id grammar by probing.
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}

		md, err := repo.GetForPlayer(r.Context(), id, player)
		if errors.Is(err, recording.ErrNotFound) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		if err != nil {
			WriteError(rec, r, http.StatusInternalServerError, "internal_error",
				"the recording index could not be read")
			return
		}

		serveRecordingBytes(rec, r, blobs, md, "not_found")
	}
}

// RecordingBlobInternal serves GET /internal/patch/recording/{id}/blob: one recording's
// bytes to the producer's key, whoever was in the match.
//
// It exists so a game server can show players recordings they were not in (a featured list,
// a tag channel) by fetching the bytes itself and handing them to its client in its own
// transport. The listing routes already name those rows to any player; this is the matching
// read. It is behind the gameserver key, so there is no participant check: the key holder is
// the producer. It reads and changes nothing, and the bytes, headers, ETag and Range are the
// player route's, through serveRecordingBytes.
func RecordingBlobInternal(repo Recordings, blobs *recording.Blobs, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "internal_blob", rec) }()

		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "recording_not_found", "no such recording")
			return
		}
		md, err := repo.Get(r.Context(), id)
		if errors.Is(err, recording.ErrNotFound) {
			WriteError(rec, r, http.StatusNotFound, "recording_not_found", "no such recording")
			return
		}
		if err != nil {
			WriteError(rec, r, http.StatusInternalServerError, "internal_error",
				"the recording index could not be read")
			return
		}
		serveRecordingBytes(rec, r, blobs, md, "recording_not_found")
	}
}

// serveRecordingBytes streams md's bytes: the part of the two blob routes that does not
// depend on who is asking. notFoundCode is the stable code for a row whose bytes are gone.
func serveRecordingBytes(w http.ResponseWriter, r *http.Request, blobs *recording.Blobs, md recording.Recording, notFoundCode string) {
	f, info, err := blobs.Open(md.SHA256)
	if err != nil {
		// The row exists but its bytes do not: a delete raced this request, or the
		// volume lost the file. To a client both are "no such recording", and the error
		// is already on the access log.
		WriteError(w, r, http.StatusNotFound, notFoundCode, "no such recording")
		return
	}
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", `"`+md.SHA256+`"`)
	// The digest and the kind are repeated as headers so a client can verify and route
	// what it just downloaded without a metadata round trip.
	h.Set("X-Otomo-Recording-Sha256", md.SHA256)
	h.Set("X-Otomo-Recording-Kind", md.Kind)
	// The bytes are somebody else's and Patch never interprets them. These headers keep a
	// browser, a proxy or a careless client from doing so either: the type is fixed, sniffing is
	// off, the response is a download and not a page, and nothing it contains may load anything.
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", `attachment; filename="recording-`+md.SHA256[:12]+`.bin"`)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")

	http.ServeContent(w, r, "", info.ModTime(), f)
}

// recordingBody is the single-recording response shape.
type recordingBody struct {
	Recording recording.Recording `json:"recording"`
}

// recordingListBody is the list response shape. It is an object rather than a bare array so
// a future field (a cursor, a total) does not break every client.
type recordingListBody struct {
	Recordings []recording.Recording `json:"recordings"`
}

// playerFrom verifies the caller's player token and returns its `sub`.
//
// A missing, expired or staff token is 401 with the verifier's own reason code, which is
// the same vocabulary Gateway and Session use. A subject that is not a usable id is
// rejected too: it becomes a database lookup and a log field, so it must be one of the
// shapes ValidateID accepts.
func playerFrom(w http.ResponseWriter, r *http.Request, verifier *auth.Verifier) (string, bool) {
	var (
		claims *auth.Claims
		reason string
	)
	if verifier == nil {
		reason = auth.ReasonInvalidToken
	} else {
		claims, reason = verifier.Verify(r.Context(), auth.BearerToken(r))
	}
	if reason != "" {
		WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
		return "", false
	}
	if !recording.ValidateID(claims.Subject) {
		WriteError(w, r, http.StatusUnauthorized, auth.ReasonInvalidToken,
			"the access token has no usable subject")
		return "", false
	}
	return claims.Subject, true
}

// listLimit reads ?limit=. An absent value is reported as not explicit and the caller
// applies its own default; anything that is not a positive integer within the cap is a 400
// rather than a silent clamp, so a client paging by a mistyped value learns it did.
func listLimit(r *http.Request) (limit int, explicit bool, err error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 0, false, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxListLimit {
		return 0, true, fmt.Errorf("limit must be an integer between 1 and %d", maxListLimit)
	}
	return n, true, nil
}

// readField reads one text part, refusing anything longer than limit.
func readField(part *multipart.Part, limit int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil {
		return "", badForm("the %q field could not be read", part.FormName())
	}
	if int64(len(b)) > limit {
		return "", badForm("the %q field is longer than %d bytes", part.FormName(), limit)
	}
	return string(b), nil
}

// writeJSON writes v as the response body with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// observe records one request's operation and final status. A handler that wrote no status
// at all was answered 200 by the server, which is what statusOf reports.
func observe(obs RecordingObserver, operation string, w *statusWriter) {
	if obs == nil {
		return
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	obs.RecordingRequest(operation, strconv.Itoa(status))
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
