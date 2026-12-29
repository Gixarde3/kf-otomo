// Package cdn mirrors the content Patch serves to an S3-compatible object store behind a
// CDN (Cloudflare R2 first) and tells the blob route when it may send clients there.
//
// The rules that keep this safe:
//
//   - Patch stays the source of truth. A blob is redirected to the CDN only after it was
//     uploaded, verified by size, and the public CDN address was recently seen serving a
//     canary object. Anything else is served by Patch exactly as without a CDN.
//   - Nothing here is on the request path or blocks serving. Upload failures are logged,
//     counted and retried; they never make a request fail.
//   - Blobs are content-addressed and immutable, so they never go stale and need no purge.
package cdn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/blob"
	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

const (
	blobCacheControl = "public, max-age=31536000, immutable"
	blobContentType  = "application/octet-stream"

	// canaryKey and canaryBody are the probe object. It lives under a prefix no blob
	// uses, and its content is fixed so a probe can tell the real object from an error page.
	canaryKey  = "_otomo/canary.txt"
	canaryBody = "otomo-cdn-canary-v1\n"

	retryInterval = time.Minute
	probeInterval = 30 * time.Second
)

// Observer receives the sync events. The server metrics registry implements it.
type Observer interface {
	Upload(result string) // "ok", "error", "skipped" (already present)
	UploadBytes(n int64)
	Present(n int)
	Probe(ok bool)
}

// Syncer keeps the CDN in step with the releases Patch serves and answers the blob
// route's one question: may this blob be fetched from the CDN?
type Syncer struct {
	Store       Store
	Blobs       *blob.Root
	Holder      *manifest.Holder
	Channels    []string // only these channels blobs are mirrored; default live
	PublicBase  string   // https://cdn.example.com, no trailing slash
	Concurrency int
	Redirect    bool   // PATCH_CDN_REDIRECT: false uploads but never redirects
	DisableFile string // if this file exists, redirects stop at once (operator kill switch)
	Log         *slog.Logger
	Obs         Observer
	HTTP        *http.Client // probes PublicBase
	// Exclusive, when set, runs the uploads of a pass only while this copy holds a lock no
	// other copy holds (store.TryExclusive under store.CDNLockKey), reporting false when it
	// did not run them. Without it every copy of Patch uploads every missing blob: correct,
	// since blobs are content-addressed, but N times the bandwidth (design/38-replica-audit.md,
	// the patch section). A copy that does not hold the lock still asks the bucket what is
	// there, so it redirects to what the holder has uploaded. Nil uploads on every copy.
	Exclusive func(ctx context.Context, fn func(context.Context)) (bool, error)

	mu      sync.RWMutex
	present map[string]struct{}

	healthy  atomic.Bool // last canary probe succeeded
	disabled atomic.Bool // DisableFile exists, or could not be checked

	fails         map[string]int // consecutive failures per blob, guarded by mu
	canaryFailing atomic.Bool    // last canary write or check failed
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Syncer) obs() Observer {
	if s.Obs != nil {
		return s.Obs
	}
	return nopObserver{}
}

type nopObserver struct{}

func (nopObserver) Upload(string)     {}
func (nopObserver) UploadBytes(int64) {}
func (nopObserver) Present(int)       {}
func (nopObserver) Probe(bool)        {}

// PublicURL is where a client fetches blob sha from.
func (s *Syncer) PublicURL(sha string) string {
	return strings.TrimRight(s.PublicBase, "/") + "/" + BlobKey(sha)
}

// RedirectURL returns the CDN address for sha when the blob route should redirect to it.
// All of these must hold: redirects are enabled, no kill-switch file, the public address
// served the canary on the last probe, and the blob is confirmed uploaded.
func (s *Syncer) RedirectURL(sha string) (string, bool) {
	if s == nil || !s.Redirect || s.disabled.Load() || !s.healthy.Load() {
		return "", false
	}
	s.mu.RLock()
	_, ok := s.present[sha]
	s.mu.RUnlock()
	if !ok {
		return "", false
	}
	return s.PublicURL(sha), true
}

// Status is a snapshot for logs and tests.
type Status struct {
	Present  int
	Healthy  bool
	Disabled bool
}

// Status returns the current counters.
func (s *Syncer) Status() Status {
	s.mu.RLock()
	n := len(s.present)
	s.mu.RUnlock()
	return Status{Present: n, Healthy: s.healthy.Load(), Disabled: s.disabled.Load()}
}

// Run starts the worker and blocks until ctx is cancelled. Call it in a goroutine.
func (s *Syncer) Run(ctx context.Context) {
	s.mu.Lock()
	if s.present == nil {
		s.present = map[string]struct{}{}
	}
	s.mu.Unlock()
	if s.Concurrency <= 0 {
		s.Concurrency = 2
	}

	go s.probeLoop(ctx)
	go s.watchDisableFile(ctx)

	streak := 0
	for {
		changed := s.Holder.Changed() // taken before reading, so a publish in between still wakes us
		failed, pending := s.pass(ctx)
		if ctx.Err() != nil {
			return
		}
		// A pass with failures is retried, backing off from a minute to a quarter of an hour
		// so a permanently broken blob or a long R2 outage does not retry and log forever.
		// Blobs another copy has yet to upload are looked for again every minute.
		var retry <-chan time.Time
		switch {
		case failed > 0:
			delay := retryInterval << min(streak, 4)
			streak++
			retry = time.After(delay)
		case pending > 0:
			streak = 0
			retry = time.After(retryInterval)
		default:
			streak = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-retry:
		}
	}
}

// wanted returns every blob the allowed channels current releases name, once each.
func (s *Syncer) wanted() []Ref {
	set := s.Holder.Load()
	seen := map[string]struct{}{}
	var out []Ref
	for _, ch := range s.Channels {
		e, ok := set.Get(ch)
		if !ok {
			continue
		}
		refs, err := RefsFromManifest(e.Body)
		if err != nil {
			s.log().Error("cdn: cannot read the files a manifest names", slog.String("channel", ch), slog.Any("error", err))
			continue
		}
		for _, r := range refs {
			if _, dup := seen[r.SHA256]; dup {
				continue
			}
			seen[r.SHA256] = struct{}{}
			out = append(out, r)
		}
	}
	return out
}

// errNotUploaded is what mirror returns, without uploading, for a blob the bucket does not
// have yet when this copy is only looking.
var errNotUploaded = errors.New("not in the bucket yet")

// pass runs one sync, uploading only under Exclusive when there is one. It returns how many
// blobs failed and how many are waiting for another copy to upload them.
func (s *Syncer) pass(ctx context.Context) (failed, pending int) {
	if s.Exclusive == nil {
		return s.syncOnce(ctx, true)
	}
	ran, err := s.Exclusive(ctx, func(ctx context.Context) { failed, pending = s.syncOnce(ctx, true) })
	if ran {
		return failed, pending
	}
	if err != nil && ctx.Err() == nil {
		s.log().Warn("cdn: cannot take the upload lock; only looking for blobs this pass", slog.Any("error", err))
	}
	return s.syncOnce(ctx, false)
}

// syncOnce mirrors whatever is missing, or with upload false only records what the bucket
// already has, and returns how many blobs failed and how many it left for an upload.
func (s *Syncer) syncOnce(ctx context.Context, upload bool) (int, int) {
	refs := s.wanted()
	var (
		wg      sync.WaitGroup
		sem     = make(chan struct{}, s.Concurrency)
		failed  atomic.Int64
		pending atomic.Int64
	)
	for _, r := range refs {
		s.mu.RLock()
		_, have := s.present[r.SHA256]
		s.mu.RUnlock()
		if have {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			// Shutting down: stop starting work instead of failing every remaining blob.
			wg.Wait()
			return int(failed.Load()), int(pending.Load())
		}
		wg.Add(1)
		go func(r Ref) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := s.mirror(ctx, r, upload); err != nil {
				if ctx.Err() != nil {
					return // cancelled by shutdown, not a failure
				}
				if errors.Is(err, errNotUploaded) {
					pending.Add(1)
					return
				}
				failed.Add(1)
				s.obs().Upload("error")
				s.warnBlob(r.SHA256, err)
			}
		}(r)
	}
	wg.Wait()
	s.mu.RLock()
	n := len(s.present)
	s.mu.RUnlock()
	s.obs().Present(n)
	return int(failed.Load()), int(pending.Load())
}

// warnBlob logs a failed blob on its first, second, fourth, eighth... failure only, so a
// blob that can never be mirrored does not write a line every retry.
func (s *Syncer) warnBlob(sha string, err error) {
	s.mu.Lock()
	if s.fails == nil {
		s.fails = map[string]int{}
	}
	s.fails[sha]++
	n := s.fails[sha]
	s.mu.Unlock()
	if n&(n-1) == 0 { // a power of two
		s.log().Warn("cdn: could not mirror blob; clients keep getting it from Patch",
			slog.String("sha256", sha), slog.Int("failures", n), slog.Any("error", err))
	}
}

// uploadTimeout bounds one upload attempt: a fixed allowance plus time for the bytes at a
// pessimistic 1 MiB/s, so a stalled connection is abandoned and retried rather than
// holding a worker (and with it the whole pass) forever.
func uploadTimeout(size int64) time.Duration {
	return 2*time.Minute + time.Duration(size/(1<<20))*time.Second
}

// mirror makes sure one blob is in the store with the right size, uploading it if not (or,
// with upload false, returning errNotUploaded).
func (s *Syncer) mirror(ctx context.Context, r Ref, upload bool) error {
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout(r.Size))
	defer cancel()
	key := BlobKey(r.SHA256)
	size, found, err := s.Store.Head(ctx, key)
	if err != nil {
		return err
	}
	if found && size == r.Size {
		s.mark(r.SHA256)
		s.obs().Upload("skipped")
		return nil
	}
	if !upload {
		return errNotUploaded
	}

	f, info, err := s.Blobs.Open(r.SHA256)
	if err != nil {
		return fmt.Errorf("open local blob: %w", err)
	}
	defer f.Close()
	if info.Size() != r.Size {
		// The volume and the manifest disagree: publishing this would mirror a wrong file.
		return fmt.Errorf("local blob is %d bytes, manifest says %d", info.Size(), r.Size)
	}
	if err := s.Store.Put(ctx, key, f, info.Size(), r.SHA256, PutOptions{
		ContentType: blobContentType, CacheControl: blobCacheControl,
	}); err != nil {
		return err
	}
	got, found, err := s.Store.Head(ctx, key)
	if err != nil {
		return err
	}
	if !found || got != r.Size {
		return fmt.Errorf("store has %d bytes (found=%t) after upload, want %d", got, found, r.Size)
	}
	s.mark(r.SHA256)
	s.obs().Upload("ok")
	s.obs().UploadBytes(info.Size())
	s.log().Info("cdn: mirrored blob", slog.String("sha256", r.SHA256), slog.Int64("bytes", info.Size()))
	return nil
}

func (s *Syncer) mark(sha string) {
	s.mu.Lock()
	s.present[sha] = struct{}{}
	s.mu.Unlock()
}

// probeLoop uploads the canary, then keeps checking that the public address serves it.
// It also watches the kill-switch file. Both run on one timer.
func (s *Syncer) probeLoop(ctx context.Context) {
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	for {
		s.probeOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// watchDisableFile polls the kill-switch file on its own short timer, separate from the
// probe, so a slow or hung call to the bucket can never delay the switch.
func (s *Syncer) watchDisableFile(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		s.checkDisableFile()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkDisableFile fails closed: only a file that is definitely absent leaves redirects on.
// A permission error or any other failure to look counts as "disabled".
func (s *Syncer) checkDisableFile() {
	if s.DisableFile == "" {
		return
	}
	_, err := os.Stat(s.DisableFile)
	now := err == nil || !errors.Is(err, fs.ErrNotExist)
	if was := s.disabled.Swap(now); was != now {
		s.log().Warn("cdn: kill-switch state changed", slog.String("file", s.DisableFile), slog.Bool("redirects_disabled", now))
	}
}

func (s *Syncer) probeOnce(ctx context.Context) {
	s.checkDisableFile()

	// Make sure the canary exists (idempotent, a few bytes). Every call to the bucket here
	// has its own deadline: a hung API must not freeze the health flag at a stale true.
	hctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	size, found, err := s.Store.Head(hctx, canaryKey)
	if err == nil && (!found || size != int64(len(canaryBody))) {
		err = s.putCanary(hctx)
	}
	cancel()
	s.noteCanary(err)

	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ok := s.probePublic(pctx)
	cancel()
	if was := s.healthy.Swap(ok); was != ok {
		s.log().Warn("cdn: public address health changed; redirects follow it", slog.Bool("healthy", ok))
	}
	s.obs().Probe(ok)
}

func (s *Syncer) putCanary(ctx context.Context) error {
	f, err := os.CreateTemp("", "otomo-canary-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.WriteString(canaryBody); err != nil {
		return err
	}
	return s.Store.Put(ctx, canaryKey, f, int64(len(canaryBody)), fmt.Sprintf("%x", sum256([]byte(canaryBody))),
		PutOptions{ContentType: "text/plain", CacheControl: "no-cache"})
}

// probePublic fetches the canary through the public address, the same path a client uses.
// A WAF challenge, a wrong domain mapping or an outage all fail it, and redirects stop.
func (s *Syncer) probePublic(ctx context.Context) bool {
	c := s.HTTP
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.PublicBase, "/")+"/"+canaryKey, nil)
	if err != nil {
		return false
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return err == nil && bytes.Equal(body, []byte(canaryBody))
}

// noteCanary logs only when the canary state changes, so wrong credentials say so once
// instead of every probe.
func (s *Syncer) noteCanary(err error) {
	failing := err != nil
	if was := s.canaryFailing.Swap(failing); was != failing {
		if failing {
			s.log().Warn("cdn: cannot reach or write the bucket; redirects follow the public probe only", slog.Any("error", err))
		} else {
			s.log().Info("cdn: the bucket is reachable again")
		}
	}
}
