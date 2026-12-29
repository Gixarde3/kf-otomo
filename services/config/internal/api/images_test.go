package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// Smallest headers the sniff accepts, followed by filler: the check reads signatures,
// not whole files.
var (
	testPNG  = append(append([]byte{}, pngSignature...), []byte("\x00\x00\x00\rIHDR rest of a png")...)
	testWebP = []byte("RIFF\x10\x00\x00\x00WEBPVP8 rest of a webp")
)

func newImageBlobs(t *testing.T) (*blob.Store, string) {
	t.Helper()
	root := t.TempDir()
	blobs, err := blob.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return blobs, root
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// imageServer routes GET /images/{sha256} through a real ServeMux, because the handler
// reads the hash with PathValue.
func imageServer(blobs *blob.Store) http.Handler {
	rt := Route{Method: http.MethodGet, Path: imagesPath}
	mux := http.NewServeMux()
	mux.Handle(rt.Pattern(), (&Handlers{Blobs: blobs}).For(rt))
	return mux
}

func TestImageType(t *testing.T) {
	tests := []struct {
		name string
		head []byte
		want string
	}{
		{"png", testPNG, "image/png"},
		{"webp", testWebP, "image/webp"},
		{"empty", nil, ""},
		{"truncated png", pngSignature[:7], ""},
		{"riff but not webp", []byte("RIFF\x10\x00\x00\x00WAVEfmt "), ""},
		{"short riff", []byte("RIFF\x10\x00\x00\x00WEB"), ""},
		{"gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00"), ""},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0, 1}, ""},
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg">`), ""},
		{"html", []byte("<!doctype html><script>"), ""},
		{"godot pack", []byte("GDPC\x02\x00\x00\x00\x04\x00\x00\x00"), ""},
	}
	for _, tt := range tests {
		if got := ImageType(tt.head); got != tt.want {
			t.Errorf("%s: ImageType = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestGetImageServesOnlyImages: a PNG or WebP comes back with its own type, nosniff and
// the full bytes; any other stored blob, an unknown hash and a malformed one are all the
// same 404, and never carry an image type.
func TestGetImageServesOnlyImages(t *testing.T) {
	blobs, _ := newImageBlobs(t)
	ctx := t.Context()
	put := func(b []byte) string {
		ref, err := blobs.PutBytes(ctx, b)
		if err != nil {
			t.Fatalf("PutBytes: %v", err)
		}
		return ref.SHA256
	}
	pngSHA, webpSHA := put(testPNG), put(testWebP)
	htmlSHA := put([]byte("<!doctype html><script>alert(1)</script>"))
	jsonSHA := put([]byte(`{"rows":[]}`))
	bigSHA := put(append(append([]byte{}, testPNG...), make([]byte, MaxImageBytes)...))

	server := imageServer(blobs)
	get := func(sha string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/admin/config/images/"+sha, nil))
		return w
	}

	for sha, want := range map[string]struct {
		body []byte
		typ  string
	}{pngSHA: {testPNG, "image/png"}, webpSHA: {testWebP, "image/webp"}} {
		w := get(sha)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200 (%s)", want.typ, w.Code, w.Body.String())
		}
		if got := w.Header().Get("Content-Type"); got != want.typ {
			t.Errorf("Content-Type = %q, want %q", got, want.typ)
		}
		if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := w.Header().Get("ETag"); got != `"`+sha+`"` {
			t.Errorf("ETag = %q", got)
		}
		if !bytes.Equal(w.Body.Bytes(), want.body) {
			t.Errorf("%s: body differs from what was stored", want.typ)
		}
	}

	refused := map[string]string{
		"html":          htmlSHA,
		"json document": jsonSHA,
		"over the cap":  bigSHA,
		"unknown":       strings.Repeat("ab", 32),
		"uppercase":     strings.ToUpper(pngSHA),
		"short":         pngSHA[:10],
		"not hex":       strings.Repeat("zz", 32),
	}
	for name, sha := range refused {
		w := get(sha)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, w.Code)
			continue
		}
		if strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
			t.Errorf("%s: a refusal carried an image type", name)
		}
	}
}

func TestGetImageRevalidates(t *testing.T) {
	blobs, _ := newImageBlobs(t)
	ref, err := blobs.PutBytes(t.Context(), testPNG)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/admin/config/images/"+ref.SHA256, nil)
	req.Header.Set("If-None-Match", `"`+ref.SHA256+`"`)
	w := httptest.NewRecorder()
	imageServer(blobs).ServeHTTP(w, req)
	if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Fatalf("status = %d with %d body bytes, want an empty 304", w.Code, w.Body.Len())
	}
}

// TestImageUpload: mode=image (or kind=image) accepts PNG and WebP, records kind
// "image", and refuses anything else with 415 before a blob exists, so every image
// asset is one GET /images will serve.
func TestImageUpload(t *testing.T) {
	blobs, root := newImageBlobs(t)
	assets := &fakePackStore{}
	handler := (&Handlers{Blobs: blobs, Assets: assets, MaxPackBytes: 1 << 30}).
		For(Route{Method: http.MethodPost, Path: assetsPath})
	post := func(query string, body []byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, assetsPath+"?name=icon&"+query, bytes.NewReader(body)))
		return w
	}

	for _, tc := range []struct {
		query string
		body  []byte
	}{{"mode=image", testPNG}, {"mode=image", testWebP}, {"kind=image", testPNG}, {"mode=image&kind=image", testWebP}} {
		w := post(tc.query, tc.body)
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d (%s)", tc.query, w.Code, w.Body.String())
		}
		if ok, _ := blobs.Exists(shaOf(tc.body)); !ok {
			t.Errorf("%s: the image was not stored", tc.query)
		}
	}
	for _, a := range assets.packs {
		if a.Kind != ImageKind {
			t.Errorf("asset kind = %q, want %q", a.Kind, ImageKind)
		}
	}

	before := countFiles(t, root)
	for name, tc := range map[string]struct {
		query string
		body  []byte
		want  int
		code  string
	}{
		"html":                {"mode=image", []byte("<!doctype html><script>"), http.StatusUnsupportedMediaType, "unsupported_image"},
		"svg":                 {"mode=image", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), http.StatusUnsupportedMediaType, "unsupported_image"},
		"empty":               {"mode=image", nil, http.StatusUnsupportedMediaType, "unsupported_image"},
		"kind=image as pack":  {"kind=image", []byte("GDPC\x02\x00\x00\x00\x04\x00\x00\x00"), http.StatusUnsupportedMediaType, "unsupported_image"},
		"too large":           {"mode=image", append(append([]byte{}, testPNG...), make([]byte, MaxImageBytes)...), http.StatusRequestEntityTooLarge, "body_too_large"},
		"unknown mode":        {"mode=video", testPNG, http.StatusBadRequest, "validation_failed"},
		"mode with pack kind": {"mode=image&kind=godot-pck", testPNG, http.StatusBadRequest, "validation_failed"},
	} {
		w := post(tc.query, tc.body)
		if w.Code != tc.want {
			t.Errorf("%s: status = %d, want %d (%s)", name, w.Code, tc.want, w.Body.String())
			continue
		}
		if code, _ := errorEnvelope(t, w); code != tc.code {
			t.Errorf("%s: code = %q, want %q", name, code, tc.code)
		}
	}
	if after := countFiles(t, root); after != before {
		t.Errorf("refused image uploads left %d files behind", after-before)
	}

	// An ordinary asset upload is untouched by the image rules.
	if w := post("kind=raw", []byte("<!doctype html>")); w.Code != http.StatusCreated {
		t.Errorf("a non-image asset: status = %d, want 201", w.Code)
	}
}

// TestChunkedUploadRefusesImages: an upload session's chunks are never sniffed, so a
// session that asks for kind "image" is refused before it exists. Otherwise it would be
// a way to store an image asset whose bytes nobody checked. The refusal comes before any
// database call, so a zero store is enough here; the session tests in internal/server
// need Postgres.
func TestChunkedUploadRefusesImages(t *testing.T) {
	blobs, root := newImageBlobs(t)
	handler := (&Handlers{Store: &store.DB{}, Blobs: blobs}).
		For(Route{Method: http.MethodPost, Path: uploadsPath})

	before := countFiles(t, root)
	body := `{"name":"icon","size":` + strconv.Itoa(len(testPNG)) + `,"sha256":"` + shaOf(testPNG) + `","kind":"image"}`
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, uploadsPath, strings.NewReader(body)))

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
	code, message := errorEnvelope(t, w)
	if code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
	if !strings.Contains(message, "mode=image") {
		t.Errorf("message %q does not point at the single-request image upload", message)
	}
	if after := countFiles(t, root); after != before {
		t.Errorf("the refused session left %d files behind", after-before)
	}
}
