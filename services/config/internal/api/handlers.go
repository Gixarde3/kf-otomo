// Handlers is the seam between the route table and the code behind each route.
//
// Routes() states which paths exist and the least role that may call them; Handlers
// states which of them are implemented. A route with no entry here stays behind
// NotImplemented, so the 501 placeholders shrink one ticket at a time without the
// route table — or the role boundaries it encodes — moving.

package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// Handlers carries everything a route handler needs from outside this package. Store
// is the Postgres access layer and Log is the process logger; both may be nil in a
// server built with a zero-value Deps, and For still answers every route — with
// NotImplemented, so a half-wired server fails closed rather than panicking.
//
// Schemas is the compiled-validator cache. A nil *schema.Cache is valid: it compiles on
// every call instead of caching, which keeps a test or a half-wired server correct.
//
// Blobs is the content-addressed store a version's canonical bytes are written to. It
// may be nil, in which case cutting a version fails closed with a 500.
type Handlers struct {
	Store   *store.DB
	Log     *slog.Logger
	Schemas *schema.Cache
	Blobs   *blob.Store

	// Assets is the subset of Store the asset handlers use. It exists so a handler
	// test can supply a fake and exercise the streaming path without a database;
	// production leaves it nil and assetStore() falls back to Store.
	Assets AssetStore

	// MaxPackBytes caps an asset upload body. Zero means the built-in default, which
	// mirrors CONFIG_MAX_PACK_BYTES's own default.
	MaxPackBytes int64

	// MaxAssetBytes caps the declared size of a chunked upload (CONFIG_MAX_ASSET_BYTES),
	// UploadChunkMaxBytes one chunk (CONFIG_UPLOAD_CHUNK_MAX_BYTES) and UploadTTL how long
	// an untouched session lives (CONFIG_UPLOAD_TTL). Zero means the built-in default.
	MaxAssetBytes       int64
	UploadChunkMaxBytes int64
	UploadTTL           time.Duration

	// PackUpload, when set, is called once per successful asset upload with the number
	// of bytes read. It is the seam that lets the server layer add them to its
	// Prometheus counter without this package importing the registry.
	PackUpload func(bytes int64)

	// Published, when set, is called once per successful release publish with the
	// channel published to. Rollback and promote are not publishes and never call it.
	Published func(channel string)

	// ApprovalChannels are the channels (CONFIG_APPROVAL_CHANNELS) whose direct publish,
	// promote and rollback are refused to non-admins in favour of a proposal. Empty means
	// no channel requires approval.
	ApprovalChannels []string

	// ValidationFailed, when set, is called once each time a document is found invalid
	// against its namespace schema. Malformed requests are not validation failures and
	// never call it.
	ValidationFailed func()
}

// For returns the handler for rt's pattern, or NotImplemented when the pattern has no
// implementation yet. A nil *Handlers is valid and returns NotImplemented for every
// route, which is what lets a test build Deps without any handlers and keep asserting
// the pre-implementation 501.
func (h *Handlers) For(rt Route) http.Handler {
	if h == nil {
		return http.HandlerFunc(NotImplemented)
	}
	if handler, ok := h.implemented()[rt.Pattern()]; ok {
		return handler
	}
	return http.HandlerFunc(NotImplemented)
}

// implemented is the map from ServeMux pattern to handler. For is called once per
// route while the mux is assembled, not per request, so building the map on each call
// costs nothing that matters.
func (h *Handlers) implemented() map[string]http.Handler {
	return map[string]http.Handler{
		http.MethodGet + " " + namespacesPath:  http.HandlerFunc(h.listNamespaces),
		http.MethodPost + " " + namespacesPath: http.HandlerFunc(h.createNamespace),
		http.MethodPost + " " + archivePath:    http.HandlerFunc(h.archiveNamespace),
		http.MethodPost + " " + unarchivePath:  http.HandlerFunc(h.unarchiveNamespace),

		http.MethodGet + " " + schemasPath:   http.HandlerFunc(h.getSchema),
		http.MethodPut + " " + schemasPath:   http.HandlerFunc(h.replaceSchema),
		http.MethodPatch + " " + schemasPath: http.HandlerFunc(h.patchSchema),

		http.MethodGet + " " + draftsPath:   http.HandlerFunc(h.getDraft),
		http.MethodPut + " " + draftsPath:   http.HandlerFunc(h.saveDraft),
		http.MethodPatch + " " + draftsPath: http.HandlerFunc(h.patchDraft),

		http.MethodPost + " " + draftValidatePath: http.HandlerFunc(h.validateDraft),

		http.MethodPost + " " + versionsPath: http.HandlerFunc(h.createVersion),
		http.MethodGet + " " + versionsPath:  http.HandlerFunc(h.listVersions),
		http.MethodGet + " " + versionPath:   http.HandlerFunc(h.getVersion),
		http.MethodGet + " " + diffPath:      http.HandlerFunc(h.diffVersions),

		http.MethodPost + " " + assetsPath: http.HandlerFunc(h.createAsset),
		http.MethodGet + " " + assetsPath:  http.HandlerFunc(h.listAssets),
		http.MethodPost + " " + packsPath:  http.HandlerFunc(h.createAsset),
		http.MethodGet + " " + packsPath:   http.HandlerFunc(h.listAssets),

		http.MethodGet + " " + imagesPath: http.HandlerFunc(h.getImage),

		http.MethodPost + " " + uploadsPath:        http.HandlerFunc(h.createUpload),
		http.MethodGet + " " + uploadPath:          http.HandlerFunc(h.getUpload),
		http.MethodPut + " " + uploadPath:          http.HandlerFunc(h.putChunk),
		http.MethodDelete + " " + uploadPath:       http.HandlerFunc(h.abortUpload),
		http.MethodPost + " " + uploadCompletePath: http.HandlerFunc(h.completeUpload),

		http.MethodPost + " " + releasesPath:            http.HandlerFunc(h.publishRelease),
		http.MethodPost + " " + liveReleasesPath:        http.HandlerFunc(h.publishRelease),
		http.MethodGet + " " + releasesPath:             http.HandlerFunc(h.listReleases),
		http.MethodGet + " " + suggestPath:              http.HandlerFunc(h.suggestRelease),
		http.MethodPost + " " + rollbackPath:            http.HandlerFunc(h.rollbackRelease),
		http.MethodPost + " " + promotePath:             http.HandlerFunc(h.promoteRelease),
		http.MethodPost + " " + clientUpdatePath:        http.HandlerFunc(h.republishClientUpdate),
		http.MethodPost + " " + clientUpdatePreviewPath: http.HandlerFunc(h.previewClientUpdate),

		http.MethodPost + " " + proposalsPath:        http.HandlerFunc(h.createProposal),
		http.MethodGet + " " + proposalsPath:         http.HandlerFunc(h.listProposals),
		http.MethodGet + " " + proposalPath:          http.HandlerFunc(h.getProposal),
		http.MethodPost + " " + proposalWithdrawPath: http.HandlerFunc(h.withdrawProposal),
		http.MethodPost + " " + proposalApprovePath:  http.HandlerFunc(h.approveProposal),
		http.MethodPost + " " + proposalRejectPath:   http.HandlerFunc(h.rejectProposal),

		http.MethodGet + " " + auditPath: http.HandlerFunc(h.listAudit),
	}
}
