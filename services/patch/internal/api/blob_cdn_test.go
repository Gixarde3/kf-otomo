package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/patch/internal/blob"
)

type fakeRedirector map[string]string

func (f fakeRedirector) RedirectURL(sha string) (string, bool) {
	u, ok := f[sha]
	return u, ok
}

type recordingObserver struct{ results []string }

func (r *recordingObserver) BlobRequest(result string) { r.results = append(r.results, result) }

func TestBlobRedirectsOnlyWhatTheCDNHas(t *testing.T) {
	dir := t.TempDir()
	mirrored := strings.Repeat("ab", 32)
	local := strings.Repeat("cd", 32)
	for _, sha := range []string{mirrored, local} {
		p := filepath.Join(dir, "blobs", sha[0:2], sha[2:4])
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, sha), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := blob.NewRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	obs := &recordingObserver{}
	h := BlobWithCDN(root, obs, fakeRedirector{mirrored: "https://cdn.example.com/blobs/ab/ab/" + mirrored})

	get := func(method, sha string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/patch/v1/blob/"+sha, nil)
		req.SetPathValue("sha256", sha)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := get(method, mirrored)
		if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "https://cdn.example.com/") {
			t.Fatalf("%s mirrored blob: %d Location=%q", method, rec.Code, rec.Header().Get("Location"))
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("redirect Cache-Control = %q; it must not be cached, so turning the CDN off takes effect at once", cc)
		}
	}

	rec := get(http.MethodGet, local)
	if rec.Code != http.StatusOK || rec.Body.String() != "bytes" {
		t.Fatalf("a blob the CDN does not have must be served by Patch: %d %q", rec.Code, rec.Body.String())
	}
	if rec := get(http.MethodGet, "../../etc/passwd"); rec.Code != http.StatusBadRequest {
		t.Errorf("a malformed digest must still be refused before any redirect: %d", rec.Code)
	}
	if len(obs.results) < 3 || obs.results[0] != "302" {
		t.Errorf("metric results = %v, want the 302 counted", obs.results)
	}
}

func TestBlobWithoutCDNIsUnchanged(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ef", 32)
	p := filepath.Join(dir, "blobs", sha[0:2], sha[2:4])
	_ = os.MkdirAll(p, 0o755)
	_ = os.WriteFile(filepath.Join(p, sha), []byte("x"), 0o644)
	root, _ := blob.NewRoot(dir)

	req := httptest.NewRequest(http.MethodGet, "/patch/v1/blob/"+sha, nil)
	req.SetPathValue("sha256", sha)
	rec := httptest.NewRecorder()
	Blob(root, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

func TestBlobRevalidationIsAnsweredBeforeRedirect(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	h := BlobWithCDN(nil, nil, fakeRedirector{sha: "https://cdn.example.com/x"})
	req := httptest.NewRequest(http.MethodGet, "/patch/v1/blob/"+sha, nil)
	req.SetPathValue("sha256", sha)
	req.Header.Set("If-None-Match", `"`+sha+`"`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("matching If-None-Match = %d, want 304 (the CDN ETag differs, so redirecting would force a re-download)", rec.Code)
	}
}
