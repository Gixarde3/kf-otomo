// Asset upload and listing: design/02-config.md §5 rows POST and GET /assets, and their
// deprecated aliases POST and GET /packs (§4a).
//
// An asset is uploaded as its raw bytes, not as JSON, so this handler is the one place in
// the service that streams a request body instead of decoding it. The bytes go straight
// into blob.Store.Put and are never read: Config does not interpret an asset. What it
// knows about one is what the uploader declared in the query string (name, kind,
// platform, tags), validated by package asset.

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/asset"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// assetsPath and packsPath are registered in both the route table and
// Handlers.implemented; they are constants so the two cannot drift. packsPath is the
// deprecated name and serves exactly the same handlers.
const (
	assetsPath = "/api/admin/config/assets"
	packsPath  = "/api/admin/config/packs"
)

// maxPackBytesDefault mirrors CONFIG_MAX_PACK_BYTES's default when a handler is built
// with no configured cap (a test, or a half-wired server).
const maxPackBytesDefault = 536870912 // 512 MiB

// packNameRE is the name grammar from §5: a lowercase letter, then up to 63 more
// lowercase letters, digits or underscores.
var packNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// AssetStore is the subset of store.DB the asset handlers use. Keeping it an interface
// lets a handler test exercise the upload path without a database.
type AssetStore interface {
	CreateAsset(ctx context.Context, name string, meta asset.Meta, ref blob.Ref, actor store.Entry) (store.Asset, bool, error)
	ListAssets(ctx context.Context) ([]store.Asset, error)
}

// assetResponse is the wire shape for one asset. asset_id and pack_id carry the same
// value: pack_id is the deprecated name, kept for the deprecation window so a caller
// written against /packs keeps working. size is the byte length of the blob the SHA-256
// was computed over.
type assetResponse struct {
	AssetID    string    `json:"asset_id"`
	PackID     string    `json:"pack_id"`
	Name       string    `json:"name"`
	SHA256     string    `json:"sha256"`
	Size       int64     `json:"size"`
	Kind       string    `json:"kind"`
	Platform   string    `json:"platform"`
	Tags       []string  `json:"tags"`
	UploadedBy string    `json:"uploaded_by"`
	UploadedAt time.Time `json:"uploaded_at"`
}

// assetResponseFrom maps a store row onto the wire shape.
func assetResponseFrom(a store.Asset) assetResponse {
	tags := a.Tags
	if tags == nil {
		tags = []string{}
	}
	return assetResponse{
		AssetID:    a.AssetID,
		PackID:     a.AssetID,
		Name:       a.Name,
		SHA256:     a.SHA256,
		Size:       a.Size,
		Kind:       a.Kind,
		Platform:   a.Platform,
		Tags:       tags,
		UploadedBy: a.UploadedBy,
		UploadedAt: a.UploadedAt,
	}
}

// assetListResponse wraps the list under both names: "assets", and the deprecated
// "packs" with the same entries. Both are always arrays, empty included.
type assetListResponse struct {
	Assets []assetResponse `json:"assets"`
	Packs  []assetResponse `json:"packs"`
}

// uploadMeta reads and validates the upload's declared name and metadata from the query
// string: name, kind, platform, and tags as repeated tag= values, a comma list in tags=,
// or both. Absent kind and platform are the defaults (a Godot pack for any platform).
//
// mode=image selects the image rules (images.go) and records the asset as kind "image";
// naming kind=image selects them too, so no asset of that kind skips the check. Any other
// mode, or mode=image with another kind, is a 400.
func uploadMeta(r *http.Request) (string, asset.Meta, *asset.Error) {
	q := r.URL.Query()
	name := q.Get("name")
	if !packNameRE.MatchString(name) {
		return "", asset.Meta{}, &asset.Error{Field: "name", Message: "name must match " + packNameRE.String()}
	}
	kind := q.Get("kind")
	switch mode := q.Get("mode"); {
	case mode == "":
	case mode != imageMode:
		return "", asset.Meta{}, &asset.Error{Field: "mode", Message: `mode must be "image" or absent`}
	case kind != "" && kind != ImageKind:
		return "", asset.Meta{}, &asset.Error{Field: "kind", Message: `mode=image records kind "image"; leave kind out`}
	default:
		kind = ImageKind
	}
	tags := append(q["tag"], q["tags"]...)
	meta, err := asset.Parse(kind, q.Get("platform"), tags)
	if err != nil {
		return "", asset.Meta{}, err
	}
	return name, meta, nil
}

// createAsset serves POST /assets and POST /packs. Auth has already established the
// caller is live_ops.
//
// The request's read and write deadlines are cleared first. Config's server has a
// CONFIG_READ_TIMEOUT of 10s, which is a sensible budget for a JSON request and far too
// short for a 512 MiB upload that a slow client may take minutes to send; without this a
// large asset that got through Gateway would die here.
//
// Every query field is validated before a byte of the body is read, so a bad request
// never becomes a temp file.
func (h *Handlers) createAsset(w http.ResponseWriter, r *http.Request) {
	clearRequestDeadlines(w)

	name, meta, verr := uploadMeta(r)
	if verr != nil {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", verr.Message, fieldDetails{verr.Field})
		return
	}

	assets := h.assetStore()
	if h.Blobs == nil {
		h.internalError(w, r, errors.New("no blob store configured"))
		return
	}
	if assets == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}

	image := meta.Kind == ImageKind
	limit := h.maxPackBytes()
	if image {
		limit = MaxImageBytes
	}
	var body io.Reader = http.MaxBytesReader(w, r.Body, limit)
	if image {
		var ok bool
		if body, ok = imageUploadBody(w, r, body); !ok {
			return
		}
	}
	ref, err := h.Blobs.Put(r.Context(), body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			if image {
				writeImageTooLarge(w, r)
				return
			}
			WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
			return
		}
		h.internalError(w, r, err)
		return
	}

	a, created, err := assets.CreateAsset(r.Context(), name, meta, ref, actorFrom(r))
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	if h.PackUpload != nil {
		h.PackUpload(ref.Size)
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, assetResponseFrom(a))
}

// listAssets serves GET /assets and GET /packs.
func (h *Handlers) listAssets(w http.ResponseWriter, r *http.Request) {
	assets := h.assetStore()
	if assets == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}

	list, err := assets.ListAssets(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	items := make([]assetResponse, 0, len(list))
	for _, a := range list {
		items = append(items, assetResponseFrom(a))
	}
	writeJSON(w, http.StatusOK, assetListResponse{Assets: items, Packs: items})
}

// assetStore returns the asset store the handlers should use: an explicit test fake when
// one is set, otherwise the shared database handle. A nil *store.DB must not be returned
// as a non-nil interface, because the caller tests the result for nil.
func (h *Handlers) assetStore() AssetStore {
	if h.Assets != nil {
		return h.Assets
	}
	if h.Store == nil {
		return nil
	}
	return h.Store
}

// maxPackBytes is the configured cap, or the §7 default when none is set.
func (h *Handlers) maxPackBytes() int64 {
	if h.MaxPackBytes > 0 {
		return h.MaxPackBytes
	}
	return maxPackBytesDefault
}

// clearRequestDeadlines removes the server's per-request read and write deadlines so a
// large, slow upload is not cut off mid-stream. A ResponseWriter that does not support
// deadline control (httptest, for one) returns ErrNotSupported; that is not an error
// here, because there is no deadline to clear.
func clearRequestDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
}
