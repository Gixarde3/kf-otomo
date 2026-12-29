package cdn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/blob"
	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

// memStore is an in-memory Store. Like R2, Put refuses a body that does not hash to the
// digest it was told, so a test can exercise the corrupt-file path.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	failPut bool
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Head(_ context.Context, key string) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	return int64(len(b)), ok, nil
}

func (m *memStore) Put(_ context.Context, key string, f *os.File, size int64, sha string, _ PutOptions) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPut {
		return fmt.Errorf("store unavailable")
	}
	b, err := io.ReadAll(io.NewSectionReader(f, 0, size))
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != sha {
		return fmt.Errorf("XAmzContentSHA256Mismatch")
	}
	m.objects[key] = b
	m.puts++
	return nil
}

func (m *memStore) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok
}

// writeBlob stores content under the blob volume layout and returns its Ref.
func writeBlob(t *testing.T, dir, content string) Ref {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, "blobs", sha[0:2], sha[2:4])
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, sha), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return Ref{SHA256: sha, Size: int64(len(content))}
}

// entryFor builds a channel entry whose manifest names the given blobs as config documents.
func entryFor(ch string, refs ...Ref) *manifest.Entry {
	var docs []string
	for i, r := range refs {
		docs = append(docs, fmt.Sprintf(`"ns%d":{"sha256":"%s","size":%d,"version":1}`, i, r.SHA256, r.Size))
	}
	body := `{"format":1,"channel":"` + ch + `","config":{` + strings.Join(docs, ",") + `},"packs":[]}`
	return &manifest.Entry{Channel: ch, Body: []byte(body)}
}

func newRoot(t *testing.T) (*blob.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := blob.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root, dir
}

func newSyncer(store Store, root *blob.Root, h *manifest.Holder) *Syncer {
	return &Syncer{
		Store: store, Blobs: root, Holder: h,
		Channels: []string{"live"}, PublicBase: "https://cdn.example.com/",
		Concurrency: 2, Redirect: true, present: map[string]struct{}{},
	}
}

func TestMirrorUploadsOnlyAllowedChannelsAndSkipsExisting(t *testing.T) {
	root, dir := newRoot(t)
	a, b := writeBlob(t, dir, "live-doc-a"), writeBlob(t, dir, "live-doc-b")
	secret := writeBlob(t, dir, "staging-only")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{
		"live": entryFor("live", a, b), "staging": entryFor("staging", secret),
	}))
	store := newMemStore()
	store.objects[BlobKey(a.SHA256)] = make([]byte, a.Size) // already mirrored, right size

	s := newSyncer(store, root, holder)
	if failed, _ := s.syncOnce(context.Background(), true); failed != 0 {
		t.Fatalf("failed = %d", failed)
	}
	if store.puts != 1 {
		t.Errorf("puts = %d, want 1 (the other live blob already exists)", store.puts)
	}
	if store.has(BlobKey(secret.SHA256)) {
		t.Error("a staging blob was mirrored although only live is allowed")
	}
	if got := s.Status().Present; got != 2 {
		t.Errorf("present = %d, want 2", got)
	}
}

func TestMirrorRefusesWrongSizeAndStoreErrors(t *testing.T) {
	root, dir := newRoot(t)
	r := writeBlob(t, dir, "doc")
	// The volume file changes after the manifest named it: same name, other size.
	if err := os.WriteFile(filepath.Join(dir, "blobs", r.SHA256[0:2], r.SHA256[2:4], r.SHA256), []byte("doc-longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", r)}))
	store := newMemStore()
	s := newSyncer(store, root, holder)
	if failed, _ := s.syncOnce(context.Background(), true); failed != 1 || store.puts != 0 {
		t.Fatalf("failed=%d puts=%d, want the mismatching blob refused", failed, store.puts)
	}
	if s.Status().Present != 0 {
		t.Error("a refused blob must not be marked present")
	}

	root2, dir2 := newRoot(t)
	r2 := writeBlob(t, dir2, "doc2")
	holder2 := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", r2)}))
	store2 := newMemStore()
	store2.failPut = true
	s2 := newSyncer(store2, root2, holder2)
	if failed, _ := s2.syncOnce(context.Background(), true); failed != 1 || s2.Status().Present != 0 {
		t.Fatalf("failed=%d present=%d", failed, s2.Status().Present)
	}
}

func TestRedirectGates(t *testing.T) {
	root, dir := newRoot(t)
	r := writeBlob(t, dir, "doc")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", r)}))
	killFile := filepath.Join(t.TempDir(), "off")
	s := newSyncer(newMemStore(), root, holder)
	s.DisableFile = killFile
	s.syncOnce(context.Background(), true)
	sha := r.SHA256

	if _, ok := s.RedirectURL(sha); ok {
		t.Fatal("must not redirect before the public address passed a probe")
	}
	s.healthy.Store(true)
	want := "https://cdn.example.com/blobs/" + sha[0:2] + "/" + sha[2:4] + "/" + sha
	if got, ok := s.RedirectURL(sha); !ok || got != want {
		t.Fatalf("RedirectURL = %q, %t; want %q", got, ok, want)
	}
	if _, ok := s.RedirectURL("00" + sha[2:]); ok {
		t.Error("a blob that was never mirrored must not redirect")
	}

	if err := os.WriteFile(killFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s.probeOnce(context.Background()) // notices the file; the canary probe itself fails (no server)
	s.healthy.Store(true)
	if _, ok := s.RedirectURL(sha); ok {
		t.Error("the kill-switch file must stop redirects")
	}
	_ = os.Remove(killFile)
	s.probeOnce(context.Background())
	s.healthy.Store(true)
	if _, ok := s.RedirectURL(sha); !ok {
		t.Error("removing the kill-switch file must resume redirects")
	}

	s.Redirect = false
	if _, ok := s.RedirectURL(sha); ok {
		t.Error("PATCH_CDN_REDIRECT=false must keep serving from Patch")
	}
	var nilSyncer *Syncer
	if _, ok := nilSyncer.RedirectURL(sha); ok {
		t.Error("a nil syncer must never redirect")
	}
}

func TestRunMirrorsNewReleasesAndHealthFollowsThePublicAddress(t *testing.T) {
	var mu sync.Mutex
	good := true
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ok := good
		mu.Unlock()
		if !ok {
			http.Error(w, "challenge", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, canaryBody)
	}))
	defer pub.Close()

	root, dir := newRoot(t)
	first := writeBlob(t, dir, "first")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", first)}))
	store := newMemStore()
	s := newSyncer(store, root, holder)
	s.PublicBase = pub.URL
	s.Concurrency = 1

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	waitFor(t, "first blob redirect", func() bool { _, ok := s.RedirectURL(first.SHA256); return ok })
	if !store.has(canaryKey) {
		t.Error("the canary object was not written")
	}

	// A new release is mirrored without a restart.
	second := writeBlob(t, dir, "second")
	holder.Publish(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", first, second)}))
	waitFor(t, "second blob redirect", func() bool { _, ok := s.RedirectURL(second.SHA256); return ok })

	// The public address stops serving the canary: redirects stop on the next probe.
	mu.Lock()
	good = false
	mu.Unlock()
	s.probeOnce(ctx)
	if _, ok := s.RedirectURL(first.SHA256); ok {
		t.Error("redirects must stop when the public address fails its probe")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRefsFromManifest(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	body := []byte(`{"config":{"game.balance":{"sha256":"` + sha + `","size":10,"version":1}},"packs":[{"name":"p","sha256":"` + sha + `","size":99}]}`)
	refs, err := RefsFromManifest(body)
	if err != nil || len(refs) != 2 {
		t.Fatalf("refs=%v err=%v", refs, err)
	}
	if _, err := RefsFromManifest([]byte(`{"config":{"x":{"sha256":"../../etc/passwd","size":1}}}`)); err == nil {
		t.Error("a malformed digest must be an error")
	}
	if BlobKey(sha) != "blobs/ab/ab/"+sha {
		t.Errorf("BlobKey = %q", BlobKey(sha))
	}
}

func TestShutdownDuringSyncIsNotAFailure(t *testing.T) {
	root, dir := newRoot(t)
	var refs []Ref
	for i := 0; i < 5; i++ {
		refs = append(refs, writeBlob(t, dir, fmt.Sprintf("doc-%d", i)))
	}
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": entryFor("live", refs...)}))
	obs := &countingObserver{}
	s := newSyncer(newMemStore(), root, holder)
	s.Obs = obs
	s.Concurrency = 1

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already shutting down
	if failed, _ := s.syncOnce(ctx, true); failed != 0 {
		t.Fatalf("failed = %d, want 0 on shutdown", failed)
	}
	if obs.errors != 0 {
		t.Errorf("error metric = %d, want none for a cancelled pass", obs.errors)
	}
}

type countingObserver struct{ errors int }

func (o *countingObserver) Upload(r string) {
	if r == "error" {
		o.errors++
	}
}
func (o *countingObserver) UploadBytes(int64) {}
func (o *countingObserver) Present(int)       {}
func (o *countingObserver) Probe(bool)        {}

func TestKillSwitchFailsClosed(t *testing.T) {
	s := newSyncer(newMemStore(), nil, nil)
	dir := t.TempDir()
	s.DisableFile = filepath.Join(dir, "disable")
	s.checkDisableFile()
	if s.Status().Disabled {
		t.Fatal("an absent file must leave redirects enabled")
	}
	if err := os.WriteFile(s.DisableFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s.checkDisableFile()
	if !s.Status().Disabled {
		t.Fatal("an existing file must disable redirects")
	}
}

func TestUploadTimeoutScalesWithSize(t *testing.T) {
	if uploadTimeout(0) < time.Minute || uploadTimeout(500<<20) <= uploadTimeout(1<<20) {
		t.Errorf("uploadTimeout = %v / %v", uploadTimeout(0), uploadTimeout(500<<20))
	}
}

// TestRefsFromManifestIncludesEveryAsset: assets for every platform and of every kind are
// mirrored, not only the legacy "packs" subset, and an asset that is also a legacy pack is
// listed once.
func TestRefsFromManifestIncludesEveryAsset(t *testing.T) {
	a, b := strings.Repeat("aa", 32), strings.Repeat("bb", 32)
	body := []byte(`{"config":{},"packs":[{"name":"p","sha256":"` + a + `","size":1}],` +
		`"assets":[{"name":"p","sha256":"` + a + `","size":1,"kind":"godot-pck","platform":"any"},` +
		`{"name":"w","sha256":"` + b + `","size":2,"kind":"raw","platform":"windows"}]}`)
	refs, err := RefsFromManifest(body)
	if err != nil || len(refs) != 2 || refs[0].SHA256 != a || refs[1].SHA256 != b {
		t.Fatalf("refs=%v err=%v", refs, err)
	}
}
