// Chunked, resumable asset uploads: design/02-config.md §4c.
//
//	POST   /assets/uploads                {name, size, sha256, kind, platform, tags} -> 201 session
//	GET    /assets/uploads/{id}           -> the session: how many bytes arrived
//	PUT    /assets/uploads/{id}           one chunk, Content-Range: bytes a-b/size, a = received
//	POST   /assets/uploads/{id}/complete  -> the asset (201, or 200 when the bytes existed)
//	DELETE /assets/uploads/{id}           abort
//
// A client that lost its connection asks GET for received_bytes and carries on from there.
// The asset this records is exactly what the single-request POST /assets records; the only
// difference is that its size may go up to CONFIG_MAX_ASSET_BYTES instead of
// CONFIG_MAX_PACK_BYTES, because no single request carries more than one chunk.

package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/asset"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

const (
	uploadsPath        = assetsPath + "/uploads"
	uploadPath         = uploadsPath + "/{id}"
	uploadCompletePath = uploadPath + "/complete"

	// Defaults for a handler built without configuration (tests, a half-wired server);
	// CONFIG_MAX_ASSET_BYTES, CONFIG_UPLOAD_CHUNK_MAX_BYTES and CONFIG_UPLOAD_TTL set them.
	maxAssetBytesDefault  = 4 << 30  // 4 GiB
	chunkMaxBytesDefault  = 64 << 20 // 64 MiB
	uploadTTLDefault      = 24 * time.Hour
	maxUploadCreateBody   = 16 << 10
	sha256HexPatternLiter = `^[0-9a-f]{64}$`
)

var sha256HexRE = regexp.MustCompile(sha256HexPatternLiter)

// contentRangeRE is the one Content-Range form a chunk may use: bytes first-last/total,
// where total may be * (the session knows it).
var contentRangeRE = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)

type createUploadRequest struct {
	Name     string   `json:"name"`
	Size     int64    `json:"size"`
	SHA256   string   `json:"sha256"`
	Kind     string   `json:"kind"`
	Platform string   `json:"platform"`
	Tags     []string `json:"tags"`
}

// uploadResponse is the wire shape of a session.
type uploadResponse struct {
	UploadID      string         `json:"upload_id"`
	Name          string         `json:"name"`
	Size          int64          `json:"size"`
	SHA256        string         `json:"sha256"`
	Kind          string         `json:"kind"`
	Platform      string         `json:"platform"`
	Tags          []string       `json:"tags"`
	ReceivedBytes int64          `json:"received_bytes"`
	Status        string         `json:"status"`
	ChunkMaxBytes int64          `json:"chunk_max_bytes"`
	CreatedBy     string         `json:"created_by"`
	CreatedAt     time.Time      `json:"created_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
	Asset         *assetResponse `json:"asset,omitempty"`
	// Created is set on a completion's answer: true when the bytes became a new asset (201),
	// false when they already were one (200).
	Created *bool `json:"created,omitempty"`
}

func (h *Handlers) uploadResponseFrom(u store.Upload, a *store.Asset) uploadResponse {
	tags := u.Meta.Tags
	if tags == nil {
		tags = []string{}
	}
	out := uploadResponse{
		UploadID: u.UploadID, Name: u.Name, Size: u.Size, SHA256: u.SHA256,
		Kind: u.Meta.Kind, Platform: u.Meta.Platform, Tags: tags,
		ReceivedBytes: u.Received, Status: u.Status, ChunkMaxBytes: h.chunkMaxBytes(),
		CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt, ExpiresAt: u.ExpiresAt,
	}
	if a != nil {
		r := assetResponseFrom(*a)
		out.Asset = &r
	}
	return out
}

func (h *Handlers) maxAssetBytes() int64 {
	if h.MaxAssetBytes > 0 {
		return h.MaxAssetBytes
	}
	if h.maxPackBytes() > maxAssetBytesDefault {
		return h.maxPackBytes()
	}
	return maxAssetBytesDefault
}

func (h *Handlers) chunkMaxBytes() int64 {
	if h.UploadChunkMaxBytes > 0 {
		return h.UploadChunkMaxBytes
	}
	return chunkMaxBytesDefault
}

func (h *Handlers) uploadTTL() time.Duration {
	if h.UploadTTL > 0 {
		return h.UploadTTL
	}
	return uploadTTLDefault
}

// uploadsReady answers 500 and false when the handler has no store or blob volume.
func (h *Handlers) uploadsReady(w http.ResponseWriter, r *http.Request) bool {
	if h.Store == nil || h.Blobs == nil {
		h.internalError(w, r, errors.New("chunked uploads need the store and the blob volume"))
		return false
	}
	return true
}

func newUploadID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// createUpload serves POST /assets/uploads.
func (h *Handlers) createUpload(w http.ResponseWriter, r *http.Request) {
	if !h.uploadsReady(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadCreateBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req createUploadRequest
	if err := dec.Decode(&req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_json", "body must be one JSON object: "+err.Error())
		return
	}
	if !packNameRE.MatchString(req.Name) {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "name must match "+packNameRE.String(), fieldDetails{"name"})
		return
	}
	if !sha256HexRE.MatchString(req.SHA256) {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "sha256 must be 64 lowercase hex characters", fieldDetails{"sha256"})
		return
	}
	if req.Size <= 0 {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "size must be a positive number of bytes", fieldDetails{"size"})
		return
	}
	if req.Size > h.maxAssetBytes() {
		WriteErrorDetails(w, r, http.StatusRequestEntityTooLarge, "asset_too_large",
			fmt.Sprintf("an asset may be at most %d bytes (CONFIG_MAX_ASSET_BYTES)", h.maxAssetBytes()),
			map[string]any{"field": "size", "max_bytes": h.maxAssetBytes()})
		return
	}
	meta, verr := asset.Parse(req.Kind, req.Platform, req.Tags)
	if verr != nil {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", verr.Message, fieldDetails{verr.Field})
		return
	}
	// An image is one small request whose bytes are checked before they are stored
	// (images.go). A session's chunks are never read that way, so it cannot make one.
	if meta.Kind == ImageKind {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
			"an image is uploaded in one request: POST "+assetsPath+"?mode=image", fieldDetails{"kind"})
		return
	}
	id, err := newUploadID()
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	actor := actorFrom(r)
	u, err := h.Store.CreateUpload(r.Context(), store.Upload{
		UploadID: id, Name: req.Name, Meta: meta, Size: req.Size, SHA256: req.SHA256, CreatedBy: actor.ActorID,
	}, h.uploadTTL())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	w.Header().Set("Location", uploadsPath+"/"+id)
	writeJSON(w, http.StatusCreated, h.uploadResponseFrom(u, nil))
}

// uploadFromPath reads {id}, answering 404 for one that cannot exist.
func (h *Handlers) uploadFromPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !blob.ValidUploadID(id) {
		WriteError(w, r, http.StatusNotFound, "upload_not_found", "no such upload")
		return "", false
	}
	return id, true
}

// getUpload serves GET /assets/uploads/{id}.
func (h *Handlers) getUpload(w http.ResponseWriter, r *http.Request) {
	if !h.uploadsReady(w, r) {
		return
	}
	id, ok := h.uploadFromPath(w, r)
	if !ok {
		return
	}
	u, err := h.Store.GetUpload(r.Context(), id)
	if errors.Is(err, store.ErrUploadNotFound) {
		WriteError(w, r, http.StatusNotFound, "upload_not_found", "no such upload (it may have expired)")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.writeUpload(w, r, http.StatusOK, u)
}

// writeUpload writes a session, with its asset when complete.
func (h *Handlers) writeUpload(w http.ResponseWriter, r *http.Request, status int, u store.Upload) {
	var a *store.Asset
	if u.Status == store.UploadComplete && u.AssetID != "" {
		got, err := h.Store.AssetByID(r.Context(), u.AssetID)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		a = &got
	}
	writeJSON(w, status, h.uploadResponseFrom(u, a))
}

// parseContentRange reads a chunk's Content-Range against a session of size bytes.
func parseContentRange(v string, size int64) (first, last int64, msg string) {
	m := contentRangeRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, 0, "Content-Range must be bytes <first>-<last>/<size>"
	}
	first, err1 := strconv.ParseInt(m[1], 10, 64)
	last, err2 := strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil || last < first {
		return 0, 0, "Content-Range has an invalid byte range"
	}
	if m[3] != "*" {
		if total, err := strconv.ParseInt(m[3], 10, 64); err != nil || total != size {
			return 0, 0, fmt.Sprintf("Content-Range total must be the upload's size, %d", size)
		}
	}
	if last >= size {
		return 0, 0, fmt.Sprintf("Content-Range goes past the upload's size, %d", size)
	}
	return first, last, ""
}

// putChunk serves PUT /assets/uploads/{id}. The body is staged in full before the session
// is locked, so a slow client holds no database row; the append itself is a local copy.
func (h *Handlers) putChunk(w http.ResponseWriter, r *http.Request) {
	clearRequestDeadlines(w)
	if !h.uploadsReady(w, r) {
		return
	}
	id, ok := h.uploadFromPath(w, r)
	if !ok {
		return
	}
	u, err := h.Store.GetUpload(r.Context(), id)
	if errors.Is(err, store.ErrUploadNotFound) {
		WriteError(w, r, http.StatusNotFound, "upload_not_found", "no such upload (it may have expired)")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if u.Status != store.UploadOpen {
		writeUploadClosed(w, r, u)
		return
	}

	first, last, msg := parseContentRange(r.Header.Get("Content-Range"), u.Size)
	if msg != "" {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", msg, fieldDetails{"content_range"})
		return
	}
	n := last - first + 1
	if n > h.chunkMaxBytes() {
		WriteErrorDetails(w, r, http.StatusRequestEntityTooLarge, "body_too_large",
			fmt.Sprintf("a chunk may be at most %d bytes", h.chunkMaxBytes()),
			map[string]any{"chunk_max_bytes": h.chunkMaxBytes()})
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != n {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "Content-Length must equal the Content-Range's length", fieldDetails{"content_range"})
		return
	}
	if first != u.Received {
		writeOffsetMismatch(w, r, u.Received)
		return
	}

	chunk, err := h.Blobs.StageChunk(r.Context(), id, http.MaxBytesReader(w, r.Body, n+1), n)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, blob.ErrChunkTooLong) {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "the body's length must equal the Content-Range's length", fieldDetails{"content_range"})
			return
		}
		h.internalError(w, r, err)
		return
	}
	defer func() { _ = os.Remove(chunk) }()

	u, err = h.Store.AppendUpload(r.Context(), id, first, h.uploadTTL(), func(state []byte) ([]byte, int64, error) {
		next, err := h.Blobs.AppendChunk(id, first, state, chunk)
		return next, n, err
	})
	var off *store.OffsetError
	switch {
	case err == nil:
	case errors.As(err, &off):
		// Another request appended first (two clients, or a retry of a chunk that did arrive).
		writeOffsetMismatch(w, r, off.Received)
		return
	case errors.Is(err, store.ErrUploadNotFound):
		WriteError(w, r, http.StatusNotFound, "upload_not_found", "no such upload (it may have expired)")
		return
	case errors.Is(err, store.ErrUploadClosed):
		WriteError(w, r, http.StatusConflict, "upload_closed", "the upload is already complete or failed")
		return
	default:
		h.internalError(w, r, err)
		return
	}
	h.writeUpload(w, r, http.StatusOK, u)
}

func writeOffsetMismatch(w http.ResponseWriter, r *http.Request, received int64) {
	WriteErrorDetails(w, r, http.StatusConflict, "upload_offset_mismatch",
		fmt.Sprintf("the upload has %d bytes; send the chunk that starts there", received),
		map[string]any{"received_bytes": received})
}

func writeUploadClosed(w http.ResponseWriter, r *http.Request, u store.Upload) {
	WriteErrorDetails(w, r, http.StatusConflict, "upload_closed", "the upload is "+u.Status+" and takes no more chunks",
		map[string]any{"status": u.Status})
}

// completeUpload serves POST /assets/uploads/{id}/complete: every byte arrived, the saved
// hash state matches the declared SHA-256, the partial file becomes the blob and the asset
// is recorded (201, or 200 when the same bytes were already an asset). Completing twice
// answers the same asset. A hash mismatch fails the session (422 hash_mismatch) and drops
// its bytes: the client starts a new one.
func (h *Handlers) completeUpload(w http.ResponseWriter, r *http.Request) {
	clearRequestDeadlines(w)
	if !h.uploadsReady(w, r) {
		return
	}
	id, ok := h.uploadFromPath(w, r)
	if !ok {
		return
	}
	assets := h.assetStore()
	var (
		created  bool
		incomplt bool
		mismatch string
	)
	u, err := h.Store.FinishUpload(r.Context(), id, func(u store.Upload) (string, bool, error) {
		if u.Received != u.Size {
			incomplt = true
			return "", false, errIncomplete
		}
		got, err := blob.HashState(u.State)
		if err != nil {
			return "", false, err
		}
		if got != u.SHA256 {
			mismatch = got
			_ = h.Blobs.RemoveUpload(id)
			return "", true, nil
		}
		ref, err := h.Blobs.Adopt(id, u.SHA256, u.Size)
		if err != nil {
			return "", false, err
		}
		a, c, err := assets.CreateAsset(r.Context(), u.Name, u.Meta, ref, actorFrom(r))
		if err != nil {
			return "", false, err
		}
		created = c
		if h.PackUpload != nil {
			h.PackUpload(ref.Size)
		}
		return a.AssetID, false, nil
	})
	switch {
	case err == nil:
	case errors.Is(err, store.ErrUploadNotFound):
		WriteError(w, r, http.StatusNotFound, "upload_not_found", "no such upload (it may have expired)")
		return
	case incomplt:
		cur, gerr := h.Store.GetUpload(r.Context(), id)
		if gerr != nil {
			h.internalError(w, r, gerr)
			return
		}
		WriteErrorDetails(w, r, http.StatusConflict, "upload_incomplete",
			fmt.Sprintf("the upload has %d of %d bytes", cur.Received, cur.Size),
			map[string]any{"received_bytes": cur.Received, "size": cur.Size})
		return
	default:
		h.internalError(w, r, err)
		return
	}
	if mismatch != "" {
		WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "hash_mismatch",
			"the uploaded bytes do not hash to the declared sha256; start a new upload",
			map[string]any{"sha256": u.SHA256, "received_sha256": mismatch})
		return
	}
	if u.Status == store.UploadFailed {
		writeUploadClosed(w, r, u)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	h.writeCompleted(w, r, status, u, created)
}

// writeCompleted is writeUpload for a completion, with created set.
func (h *Handlers) writeCompleted(w http.ResponseWriter, r *http.Request, status int, u store.Upload, created bool) {
	got, err := h.Store.AssetByID(r.Context(), u.AssetID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	out := h.uploadResponseFrom(u, &got)
	out.Created = &created
	writeJSON(w, status, out)
}

var errIncomplete = errors.New("upload incomplete")

// abortUpload serves DELETE /assets/uploads/{id}: the session and its bytes go. Deleting a
// session that is already gone is not an error (204 either way), so an abort can be retried.
func (h *Handlers) abortUpload(w http.ResponseWriter, r *http.Request) {
	if !h.uploadsReady(w, r) {
		return
	}
	id, ok := h.uploadFromPath(w, r)
	if !ok {
		return
	}
	if _, err := h.Store.DeleteUpload(r.Context(), id); err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := h.Blobs.RemoveUpload(id); err != nil && h.Log != nil {
		h.Log.Warn("could not remove an aborted upload's files; the sweeper will", "upload_id", id, "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}
