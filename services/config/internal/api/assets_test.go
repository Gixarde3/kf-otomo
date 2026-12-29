package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/asset"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// fakePackStore is a DB-free AssetStore. The asset handlers only need it to report what
// a real transaction would have written; the database contract itself is covered by the
// server package's DB-backed test.
type fakePackStore struct {
	mu    sync.Mutex
	packs []store.Asset
}

func (f *fakePackStore) CreateAsset(_ context.Context, name string, meta asset.Meta, ref blob.Ref, actor store.Entry) (store.Asset, bool, error) {
	p := store.Asset{
		AssetID:    "00000000-0000-0000-0000-000000000001",
		Name:       name,
		SHA256:     ref.SHA256,
		Size:       ref.Size,
		Kind:       meta.Kind,
		Platform:   meta.Platform,
		Tags:       meta.Tags,
		UploadedBy: actor.ActorID,
		UploadedAt: time.Unix(0, 0).UTC(),
	}
	f.mu.Lock()
	f.packs = append(f.packs, p)
	f.mu.Unlock()
	return p, true, nil
}

func (f *fakePackStore) ListAssets(context.Context) ([]store.Asset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.Asset(nil), f.packs...), nil
}

// packHandler wires the POST route with the given blob store, asset store and cap.
func packHandler(blobs *blob.Store, packs AssetStore, maxBytes int64) http.Handler {
	return (&Handlers{Blobs: blobs, Assets: packs, MaxPackBytes: maxBytes}).
		For(Route{Method: http.MethodPost, Path: packsPath})
}

func countFiles(t *testing.T, root string) int {
	t.Helper()

	n := 0
	if err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return n
}

// TestCreatePackValidatesName checks the §5 name grammar at its edges: missing, empty,
// uppercase, a leading digit, a dash and one character past the 64-character limit.
func TestCreatePackValidatesName(t *testing.T) {
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	handler := packHandler(blobs, &fakePackStore{}, 1<<20)
	valid64 := "a" + strings.Repeat("b", 63)

	tests := []struct {
		name string
		want int
	}{
		{"", http.StatusBadRequest},
		{"Pack", http.StatusBadRequest},
		{"1pack", http.StatusBadRequest},
		{"has-dash", http.StatusBadRequest},
		{strings.Repeat("a", 65), http.StatusBadRequest},
		{"pack", http.StatusCreated},
		{"pack_name_2", http.StatusCreated},
		{valid64, http.StatusCreated},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost,
				packsPath+"?name="+url.QueryEscape(tt.name), strings.NewReader("GDPCbody"))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
			if tt.want == http.StatusBadRequest {
				if code, _ := errorEnvelope(t, w); code != "validation_failed" {
					t.Errorf("code = %q, want validation_failed", code)
				}
			}
		})
	}
}

// TestCreateAssetAcceptsOpaqueBytes: Config does not interpret an asset, so any body is
// accepted on either route, including one that is not a Godot pack and an empty one, and
// the stored blob is byte-for-byte the body.
func TestCreateAssetAcceptsOpaqueBytes(t *testing.T) {
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	for _, path := range []string{assetsPath, packsPath} {
		handler := (&Handlers{Blobs: blobs, Assets: &fakePackStore{}, MaxPackBytes: 1 << 20}).
			For(Route{Method: http.MethodPost, Path: path})
		for _, body := range []string{"", "G", "NOPE", "PK\x03\x04zip", "\x00\xff binary"} {
			req := httptest.NewRequest(http.MethodPost, path+"?name=blob&kind=raw", strings.NewReader(body))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusCreated {
				t.Fatalf("%s %q: status = %d, want 201 (%s)", path, body, w.Code, w.Body.String())
			}
			sum := sha256.Sum256([]byte(body))
			rc, size, err := blobs.Open(hex.EncodeToString(sum[:]))
			if err != nil || size != int64(len(body)) {
				t.Fatalf("%s %q: stored blob size %d err %v", path, body, size, err)
			}
			_ = rc.Close()
		}
	}
}

// TestCreateAssetMetadata: kind, platform and tags come from the query string, default
// to a Godot pack for any platform, are normalised, and a bad value is a 400 naming the
// field before any byte reaches the blob store.
func TestCreateAssetMetadata(t *testing.T) {
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	handler := (&Handlers{Blobs: blobs, Assets: &fakePackStore{}, MaxPackBytes: 1 << 20}).
		For(Route{Method: http.MethodPost, Path: assetsPath})

	post := func(query, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, assetsPath+"?name=a&"+query, strings.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	w := post("", "defaults")
	if w.Code != http.StatusCreated {
		t.Fatalf("defaults: %d %s", w.Code, w.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["kind"] != "godot-pck" || got["platform"] != "any" || fmt.Sprint(got["tags"]) != "[]" {
		t.Fatalf("defaults = %v", got)
	}
	if got["asset_id"] == nil || got["asset_id"] != got["pack_id"] {
		t.Fatalf("asset_id %v and its alias pack_id %v differ", got["asset_id"], got["pack_id"])
	}

	w = post("kind=unity-bundle&platform=windows&tag=hd&tags=dlc,hd", "typed")
	if w.Code != http.StatusCreated {
		t.Fatalf("typed: %d %s", w.Code, w.Body.String())
	}
	got = nil
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["kind"] != "unity-bundle" || got["platform"] != "windows" || fmt.Sprint(got["tags"]) != "[dlc hd]" {
		t.Fatalf("typed = %v", got)
	}

	before := countFiles(t, root)
	for _, tt := range []struct{ query, field string }{
		{"kind=Bad", "kind"},
		{"platform=win", "platform"},
		{"tag=has%20space", "tags"},
	} {
		w := post(tt.query, "refused")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d", tt.query, w.Code)
		}
		var env struct {
			Error struct {
				Code    string            `json:"code"`
				Details map[string]string `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Error.Code != "validation_failed" || env.Error.Details["field"] != tt.field {
			t.Fatalf("%s: %s", tt.query, w.Body.String())
		}
	}
	if after := countFiles(t, root); after != before {
		t.Fatalf("refused uploads left %d files", after-before)
	}
}

// TestListAssetsCarriesBothNames: the list is under "assets" and its deprecated alias
// "packs", with the same entries, on both routes.
func TestListAssetsCarriesBothNames(t *testing.T) {
	fake := &fakePackStore{packs: []store.Asset{{AssetID: "id-1", Name: "maps", SHA256: strings.Repeat("a", 64),
		Size: 3, Kind: "godot-pck", Platform: "any"}}}
	for _, path := range []string{assetsPath, packsPath} {
		handler := (&Handlers{Assets: fake}).For(Route{Method: http.MethodGet, Path: path})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, w.Code)
		}
		var body struct {
			Assets []map[string]any `json:"assets"`
			Packs  []map[string]any `json:"packs"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Assets) != 1 || len(body.Packs) != 1 || body.Assets[0]["asset_id"] != "id-1" ||
			body.Packs[0]["pack_id"] != "id-1" || fmt.Sprint(body.Assets[0]["tags"]) != "[]" {
			t.Fatalf("%s: %s", path, w.Body.String())
		}
	}
}

// TestCreatePackOverCapLeavesNothingBehind checks that MaxBytesReader's error, which
// blob.Put wraps, is still recognised as a 413, and that the temp file Put opened is
// cleaned up.
func TestCreatePackOverCapLeavesNothingBehind(t *testing.T) {
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	handler := packHandler(blobs, &fakePackStore{}, 16)

	req := httptest.NewRequest(http.MethodPost, packsPath+"?name=pack",
		strings.NewReader("GDPC"+strings.Repeat("x", 100)))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", w.Code, w.Body.String())
	}
	if code, _ := errorEnvelope(t, w); code != "body_too_large" {
		t.Errorf("code = %q, want body_too_large", code)
	}
	if got := countFiles(t, root); got != 0 {
		t.Errorf("%d files left under the blob root after a capped body, want 0", got)
	}
}

// TestCreatePackStoresTheWholeBody proves the handler passes the body through untouched:
// the bytes Put reads are the whole body, and the response's sha256 is the hash of
// exactly those bytes.
func TestCreatePackStoresTheWholeBody(t *testing.T) {
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	var uploaded int64
	h := &Handlers{
		Blobs:        blobs,
		Assets:       &fakePackStore{},
		MaxPackBytes: 1 << 20,
		PackUpload:   func(n int64) { uploaded = n },
	}
	handler := h.For(Route{Method: http.MethodPost, Path: packsPath})

	body := "GDPCsmall-body"
	req := httptest.NewRequest(http.MethodPost, packsPath+"?name=small_pack", strings.NewReader(body))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	sum := sha256.Sum256([]byte(body))
	wantSHA := hex.EncodeToString(sum[:])
	if !strings.Contains(w.Body.String(), `"sha256":"`+wantSHA+`"`) {
		t.Errorf("response does not carry sha256 %s: %s", wantSHA, w.Body.String())
	}
	if uploaded != int64(len(body)) {
		t.Errorf("PackUpload got %d bytes, want %d", uploaded, len(body))
	}

	rc, size, err := blobs.Open(wantSHA)
	if err != nil {
		t.Fatalf("Open stored blob: %v", err)
	}
	defer rc.Close()
	stored, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read stored blob: %v", err)
	}
	if string(stored) != body || size != int64(len(body)) {
		t.Errorf("stored blob = %q (%d bytes), want %q (%d bytes)", stored, size, body, len(body))
	}
	if got := countFiles(t, root); got != 1 {
		t.Errorf("%d files under the blob root, want the one committed blob", got)
	}
}

// packGenerator produces a body on the fly and hashes it as it goes, so the test
// never holds the body in memory.
type packGenerator struct {
	header    []byte
	headerOff int
	bodyLeft  int64
	pattern   [64]byte
	patternAt int
	h         hash.Hash
}

func newPackGenerator(bodySize int64) *packGenerator {
	g := &packGenerator{header: []byte("GDPC"), bodyLeft: bodySize}
	g.h = sha256.New()
	for i := range g.pattern {
		g.pattern[i] = byte('a' + i%26)
	}
	return g
}

func (g *packGenerator) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if g.headerOff < len(g.header) {
			n += copy(p[n:], g.header[g.headerOff:])
			g.headerOff = len(g.header)
			continue
		}
		if g.bodyLeft == 0 {
			break
		}
		c := len(p) - n
		if int64(c) > g.bodyLeft {
			c = int(g.bodyLeft)
		}
		for i := 0; i < c; i++ {
			p[n+i] = g.pattern[g.patternAt]
			g.patternAt++
			if g.patternAt == len(g.pattern) {
				g.patternAt = 0
			}
		}
		g.bodyLeft -= int64(c)
		n += c
	}
	_, _ = g.h.Write(p[:n])
	if g.bodyLeft == 0 && g.headerOff == len(g.header) {
		return n, io.EOF
	}
	return n, nil
}

func (g *packGenerator) sha() string {
	return hex.EncodeToString(g.h.Sum(nil))
}

// TestCreatePackStreamsWithoutBuffering is the memory contract: a 64 MiB pack fed by a
// reader that produces bytes on demand must not be materialised. The request goes
// through the real handler and blob store, and the stored hash must match the hash the
// generator computed alongside the bytes.
func TestCreatePackStreamsWithoutBuffering(t *testing.T) {
	const bodySize = 64 << 20

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	handler := packHandler(blobs, &fakePackStore{}, 1<<30)

	gen := newPackGenerator(bodySize)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	req := httptest.NewRequest(http.MethodPost, packsPath+"?name=big_pack", gen)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	runtime.ReadMemStats(&after)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 16<<20 {
		t.Errorf("TotalAlloc grew by %d bytes over the request, want < 16 MiB", grew)
	}

	wantSHA := gen.sha()
	rc, size, err := blobs.Open(wantSHA)
	if err != nil {
		t.Fatalf("Open stored blob %s: %v", wantSHA, err)
	}
	defer rc.Close()
	if size != bodySize+int64(len("GDPC")) {
		t.Errorf("stored size = %d, want %d", size, bodySize+len("GDPC"))
	}
	// Reading the blob back is not part of the memory measurement; it only confirms the
	// content is the bytes the generator produced.
	got := sha256.New()
	if _, err := io.Copy(got, rc); err != nil {
		t.Fatalf("hash stored blob: %v", err)
	}
	if hex.EncodeToString(got.Sum(nil)) != wantSHA {
		t.Errorf("stored blob hashes to %s, want %s", hex.EncodeToString(got.Sum(nil)), wantSHA)
	}
}
