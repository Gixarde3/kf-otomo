// GET /internal/config/releases/{id}/bundle — a whole published release as one
// deterministic, size-capped gzipped tar, for a game server that loads masters at
// start-up and hot-reloads them without reading files off disk.
//
// The route lives on the internal API listener (CONFIG_INTERNAL_ADDR), not on the staff
// listener: a game server is not staff, and the staff routes verify a token from a
// different trust domain. It is authenticated by a D4 service key (internal/servicekey),
// admits the gameserver role only, and is never routed to by either gateway, so a player
// token has no path to it and a player JWT presented as a service key is a 401.
//
// The audience rule is exclusion, not refusal, and §4 is why: a release's server manifest
// holds the server-audience namespaces a publish selected and nothing else, so the
// artefact is built from that manifest and a client-only namespace cannot appear in it.
// The handler re-checks each entry's audience against config_namespace anyway — a stored
// manifest that named a client namespace is a corrupted row, and the honest answer is a
// 500 rather than shipping client configuration to a server.
//
// Two routes on this listener, one artefact:
//
//	GET /internal/config/releases/{id}/bundle   — that release, for a server that pins one
//	GET /internal/config/channels/{ch}/bundle   — the release the channel currently serves
//
// The second exists because a server that *follows* a channel has no other way to learn
// which release is head: the history route is on the staff listener behind a staff token,
// and a game server is not staff. It resolves the head id and then builds exactly what the
// by-id route builds, so the two answers for one release are byte-identical and share one
// cache entry — the channel route names a release, it does not define a second flavour of
// artefact.
//
// Everything a caller needs to decide "did anything change?" is in the headers: a strong
// ETag over the release revision and the archive digest, the archive's own digest, and
// Cache-Control: no-cache, exactly as Patch's manifest and the ops snapshot answer.

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/bundle"
	"github.com/otomo-live/otomo/services/config/internal/servicekey"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// BundlePath is the bundle route on the internal API listener. The id is the release id:
// releases are immutable, so a release id names one artefact for ever, which is what lets
// a game server pin a release instead of chasing a channel head.
const BundlePath = "/internal/config/releases/{id}/bundle"

// ChannelBundlePath is the same artefact addressed by channel instead of release id, for a
// server that follows whatever the channel publishes. The head is resolved per request, so
// an artefact fetched through this route is never a mix of two releases: one call reads one
// release's manifest and builds from it.
const ChannelBundlePath = "/internal/config/channels/{ch}/bundle"

// bundleResults are the outcomes config_bundle_requests_total is pre-initialised with, so
// every series exists at 0 before the first request and an alert on one does not have to
// wait for it to be created. 413 is the ceiling refusal; it is a distinct label because
// "a release outgrew the ceiling" is an operator problem, not a caller mistake.
var bundleResults = []string{"200", "304", "400", "401", "403", "404", "413", "500"}

// BundleResults exposes the label set to the server package, which owns the registry.
func BundleResults() []string {
	out := make([]string, len(bundleResults))
	copy(out, bundleResults)
	return out
}

// ReleaseReader is the subset of store.DB the bundle route reads. It is an interface so a
// handler test can describe a release without a database.
type ReleaseReader interface {
	BundleSource(ctx context.Context, releaseID int64) (store.BundleSource, error)
}

// BlobReader is the subset of blob.Store the bundle route reads. *blob.Store satisfies it.
type BlobReader interface {
	Open(sha string) (io.ReadCloser, int64, error)
}

// HeadReader is the subset of store.DB the channel route reads to find which release the
// channel serves. *store.DB satisfies it.
type HeadReader interface {
	HeadRelease(ctx context.Context, channel string) (int64, error)
}

// BundleDeps is everything the bundle route needs. Observe is filled in by the server
// package, which owns the Prometheus registry — the same seam Handlers.PackUpload uses,
// so this package stays free of registry imports.
//
// Heads is only needed by the channel route. A nil Heads leaves ChannelBundle answering
// 500 rather than silently serving whatever release happens to be newest, because "the
// head" is a stored fact and guessing it would make a rollback invisible.
type BundleDeps struct {
	Keys     *servicekey.Keys
	Releases ReleaseReader
	Heads    HeadReader
	Blobs    BlobReader
	Cache    *bundle.Cache
	MaxBytes int64
	Observe  func(result string, bytes int64, build time.Duration)
	Log      *slog.Logger
}

// refusal is one route's answer when it cannot name a release. status 500 carries err for
// the log and nothing else, so an internal failure reads the same on both routes.
type refusal struct {
	status  int
	code    string
	message string
	err     error
}

// Bundle returns the handler for one release, addressed by its id.
//
// The deps are captured by value, so a nil Keys, a nil Cache and a nil Observe all behave
// as "not configured": Keys admits nobody (every request 401), a nil cache rebuilds every
// time, and a nil Observe records nothing.
func Bundle(deps BundleDeps) http.HandlerFunc {
	return bundleRoute(deps, func(ctx context.Context, r *http.Request) (store.BundleSource, *refusal) {
		id, ok := parseReleaseID(r.PathValue("id"))
		if !ok {
			return store.BundleSource{}, &refusal{status: http.StatusBadRequest,
				code: "validation_failed", message: "release id must be a positive integer"}
		}
		return deps.release(ctx, id)
	})
}

// ChannelBundle returns the handler for the release a channel currently serves.
//
// It shares the by-id route's authorisation, audience check, cache and headers; the only
// difference is where the release id comes from. A caller therefore cannot tell the two
// apart except by which id it asked for, and a conditional request works identically — a
// server polling a channel pays a lookup and a 304 until the channel moves.
func ChannelBundle(deps BundleDeps) http.HandlerFunc {
	return bundleRoute(deps, func(ctx context.Context, r *http.Request) (store.BundleSource, *refusal) {
		ch := r.PathValue("ch")
		if !validChannel(ch) {
			return store.BundleSource{}, &refusal{status: http.StatusBadRequest,
				code: "validation_failed", message: "channel must be one of dev, staging or live"}
		}
		if deps.Heads == nil {
			return store.BundleSource{}, &refusal{status: http.StatusInternalServerError,
				err: errors.New("channel bundle route assembled without a head reader")}
		}
		id, err := deps.Heads.HeadRelease(ctx, ch)
		if err != nil {
			if errors.Is(err, store.ErrChannelNotFound) {
				return store.BundleSource{}, &refusal{status: http.StatusNotFound,
					code: "not_found", message: fmt.Sprintf("channel %s has no published release", ch)}
			}
			return store.BundleSource{}, &refusal{status: http.StatusInternalServerError, err: err}
		}
		return deps.release(ctx, id)
	})
}

// release reads one release's bundle source, mapping the store's sentinels onto the
// envelope both routes answer with.
func (deps BundleDeps) release(ctx context.Context, id int64) (store.BundleSource, *refusal) {
	if deps.Releases == nil || deps.Blobs == nil {
		return store.BundleSource{}, &refusal{status: http.StatusInternalServerError,
			err: errors.New("bundle route assembled without a release reader or blob store")}
	}
	src, err := deps.Releases.BundleSource(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrReleaseNotFound) {
			return store.BundleSource{}, &refusal{status: http.StatusNotFound,
				code: "not_found", message: fmt.Sprintf("no such release: %d", id)}
		}
		return store.BundleSource{}, &refusal{status: http.StatusInternalServerError, err: err}
	}
	return src, nil
}

// bundleRoute is the one implementation behind both paths: authorise, resolve a release,
// then build and answer it.
func bundleRoute(deps BundleDeps, resolve func(context.Context, *http.Request) (store.BundleSource, *refusal)) http.HandlerFunc {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	observe := func(result string, bytes int64, build time.Duration) {
		if deps.Observe != nil {
			deps.Observe(result, bytes, build)
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		// Authorisation first, before anything about the release: an unauthenticated
		// caller learns nothing from this route, not even whether a release exists.
		if _, status := deps.Keys.Authorize(r.Header.Get("Authorization"), servicekey.BundleRoles...); status != 0 {
			observe(strconv.Itoa(status), 0, 0)
			code, message := "unauthorized", "a service key is required"
			if status == http.StatusForbidden {
				code, message = "forbidden", "this service key may not read configuration bundles"
			}
			WriteError(w, r, status, code, message)
			return
		}

		src, refused := resolve(r.Context(), r)
		if refused != nil {
			observe(strconv.Itoa(refused.status), 0, 0)
			if refused.err != nil {
				deps.internalError(w, r, log, refused.err)
				return
			}
			WriteError(w, r, refused.status, refused.code, refused.message)
			return
		}

		// Exclusion is the audience rule; this is the check that the exclusion actually
		// held. Nothing is written before it passes, so a corrupted manifest cannot leak
		// a client document by way of an error page either.
		for _, e := range src.Entries {
			if e.Audience != "server" {
				observe("500", 0, 0)
				deps.internalError(w, r, log, fmt.Errorf(
					"release %d server manifest names namespace %q with audience %q; a server bundle may only carry server-audience namespaces",
					src.ReleaseID, e.Namespace, e.Audience))
				return
			}
		}

		key := bundle.Key(src.ReleaseID, src.ServerManifestSHA256)
		built, cached := deps.Cache.Lookup(key)

		// A validator hit answers a conditional request without rebuilding, which is the
		// whole point of caching the ETag separately from the body: a release too large
		// for the cache's byte budget still answers 304 for the price of a lookup.
		if cached && ifNoneMatch(r.Header.Get("If-None-Match"), built.ETag) {
			observe("304", 0, 0)
			writeBundleHeaders(w, built, src)
			w.WriteHeader(http.StatusNotModified)
			return
		}

		// build is zero when nothing was assembled — a validator hit, or a request that
		// was refused before it got this far — and the server records no sample for it.
		var build time.Duration
		if !cached || built.Body == nil {
			buildStart := time.Now()
			assembled, err := deps.assemble(r.Context(), src)
			build = time.Since(buildStart)
			if err != nil {
				var tooLarge *bundle.TooLargeError
				if errors.As(err, &tooLarge) {
					observe("413", 0, build)
					WriteError(w, r, http.StatusRequestEntityTooLarge, "bundle_too_large", fmt.Sprintf(
						"release %d is larger than the %s bundle ceiling CONFIG_BUNDLE_MAX_BYTES sets; publish a smaller release or raise the limit",
						tooLarge.ReleaseID, limitPhrase(tooLarge.Limit)))
					return
				}
				observe("500", 0, build)
				deps.internalError(w, r, log, err)
				return
			}
			built = assembled
			deps.Cache.Put(key, built)
		}

		writeBundleHeaders(w, built, src)

		if ifNoneMatch(r.Header.Get("If-None-Match"), built.ETag) {
			observe("304", 0, 0)
			w.WriteHeader(http.StatusNotModified)
			return
		}

		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(built.Body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			observe("200", int64(len(built.Body)), build)
			return
		}
		// The body is already complete in memory and its length is stated above, so a
		// write error here can only mean the client went away mid-download. There is
		// nothing to correct and nothing to retry: the digest the client was given will
		// not match a partial file, which is the failure it is there to catch.
		_, _ = w.Write(built.Body)
		observe("200", int64(len(built.Body)), build)
	}
}

// assemble reads each selected document from the blob store, verifies it against the
// content address the release recorded, and builds the archive.
//
// The hash check is what makes the Digest header worth anything: the client's only way to
// trust the archive is that this service read the exact bytes the release named, so a blob
// that has been truncated or edited on the volume is refused here rather than shipped
// under a digest that would then vouch for it.
func (deps BundleDeps) assemble(ctx context.Context, src store.BundleSource) (bundle.Built, error) {
	docs := make([]bundle.Doc, 0, len(src.Entries))
	for _, e := range src.Entries {
		body, err := deps.readBlob(e.SHA256)
		if err != nil {
			return bundle.Built{}, fmt.Errorf("release %d namespace %s: %w", src.ReleaseID, e.Namespace, err)
		}
		if int64(len(body)) != e.Size {
			return bundle.Built{}, fmt.Errorf("release %d namespace %s: blob %s is %d bytes, the release recorded %d",
				src.ReleaseID, e.Namespace, e.SHA256, len(body), e.Size)
		}
		if got := bundle.DigestHex(body); got != e.SHA256 {
			return bundle.Built{}, fmt.Errorf("release %d namespace %s: blob %s hashes to %s",
				src.ReleaseID, e.Namespace, e.SHA256, got)
		}
		docs = append(docs, bundle.Doc{
			Namespace: e.Namespace,
			Audience:  e.Audience,
			Version:   e.Version,
			SHA256:    e.SHA256,
			Body:      body,
		})
	}

	return bundle.Build(bundle.Source{
		ReleaseID:            src.ReleaseID,
		Channel:              src.Channel,
		CreatedAt:            src.CreatedAt,
		MinClientVersion:     src.MinClientVersion,
		ServerManifestSHA256: src.ServerManifestSHA256,
		Docs:                 docs,
	}, deps.MaxBytes)
}

// readBlob reads one document from the blob store. Documents are config files, not content
// packs: the ceiling on the artefact is what bounds this, so it reads the blob whole.
func (deps BundleDeps) readBlob(sha string) ([]byte, error) {
	rc, _, err := deps.Blobs.Open(sha)
	if err != nil {
		return nil, fmt.Errorf("open blob %s: %w", sha, err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", sha, err)
	}
	return body, nil
}

// writeBundleHeaders sets every header a 200 and a 304 share. Validators go on both, so a
// caller that is already up to date still learns which release and which digest it holds.
func writeBundleHeaders(w http.ResponseWriter, built bundle.Built, src store.BundleSource) {
	h := w.Header()
	h.Set("ETag", built.ETag)
	h.Set("Digest", "sha-256="+built.Digest)
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Otomo-Release", strconv.FormatInt(src.ReleaseID, 10))
	// Which channel the release was published on. A server that follows a channel needs
	// it to log what it is running; it is not part of the artefact, so it is a header.
	h.Set("X-Otomo-Channel", src.Channel)
	// A cache key an intermediary honours: the artefact is one release, so its name says
	// which one without a query string.
	h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("config-release-%d.tar.gz", src.ReleaseID)))
}

// internalError logs err and answers the COM-5 envelope without leaking it. It mirrors
// Handlers.internalError so a 500 reads the same on every listener.
func (deps BundleDeps) internalError(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	log.LogAttrs(r.Context(), slog.LevelError, "internal error",
		slog.String("operation", "config bundle"),
		slog.Any("error", err),
		slog.String("request_id", RequestID(r.Context())))
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}

// parseReleaseID reads the path id. Ids are positive, so a zero, a negative number or
// anything that is not a number is a validation failure rather than a lookup.
func parseReleaseID(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// ifNoneMatch applies If-None-Match's weak comparison (RFC 9110 §13.1.2): "*" matches,
// and a W/ prefix on either side is ignored. Our validator is strong, but a proxy that
// weakens it on the way through must not turn a 304 into a full download.
func ifNoneMatch(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

// limitPhrase renders a byte count the way the refusal needs it: the readable form when
// there is one — 512 MiB is how the default is documented — and the exact count alongside it
// only when the two differ, so the message never says "64 bytes (64 bytes)".
func limitPhrase(n int64) string {
	const mib = 1 << 20
	if n >= mib && n%mib == 0 {
		return fmt.Sprintf("%d MiB (%d bytes)", n/mib, n)
	}
	return fmt.Sprintf("%d bytes", n)
}
