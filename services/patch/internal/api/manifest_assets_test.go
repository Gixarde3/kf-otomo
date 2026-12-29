package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

const (
	viewShaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	viewShaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// viewEntry is a live entry built the way the loader builds one: the stored manifest as
// the format-1 body, and its format-2 documents derived from it.
func viewEntry(t *testing.T) *manifest.Entry {
	t.Helper()
	raw := `{"format":1,"channel":"live","release_id":9,"created_at":"2026-10-01T09:00:00Z","min_client_version":"1.0.0","config":{},` +
		`"assets":[{"name":"base","sha256":"` + viewShaA + `","size":1,"kind":"godot-pck","platform":"any"},` +
		`{"name":"win","sha256":"` + viewShaB + `","size":2,"kind":"raw","platform":"windows"}],` +
		`"packs":[{"name":"base","sha256":"` + viewShaA + `","size":1}]}`
	body, err := manifest.Canonical([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	full, views, err := manifest.AssetDocuments(body)
	if err != nil {
		t.Fatal(err)
	}
	return &manifest.Entry{Channel: "live", ReleaseID: 9, Body: body, ETag: `"stored"`, MinClientVersion: "1.0.0",
		Assets: full, Views: views}
}

func serveQuery(h http.HandlerFunc, query, ifNoneMatch string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/patch/v1/live/manifest"+query, nil)
	req.SetPathValue("channel", "live")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestManifestWithoutQueryIsUnchanged: no query, ?format=1 and an unrelated parameter
// all get the stored bytes and the stored ETag, exactly as before views existed.
func TestManifestWithoutQueryIsUnchanged(t *testing.T) {
	e := viewEntry(t)
	h := Manifest(holderWith(map[string]*manifest.Entry{"live": e}), nil, nil)
	for _, q := range []string{"", "?format=1", "?unrelated=x"} {
		rec := serveQuery(h, q, "")
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), e.Body) || rec.Header().Get("ETag") != `"stored"` {
			t.Fatalf("%q: %d etag %s body %s", q, rec.Code, rec.Header().Get("ETag"), rec.Body)
		}
	}
}

// TestManifestPlatformView: ?platform=windows (with or without format=2) is format 2 with
// windows' and any's assets, its own ETag, and the release's minimum version header.
func TestManifestPlatformView(t *testing.T) {
	e := viewEntry(t)
	h := Manifest(holderWith(map[string]*manifest.Entry{"live": e}), nil, nil)
	for _, q := range []string{"?platform=windows", "?format=2&platform=windows"} {
		rec := serveQuery(h, q, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		if got := rec.Header().Get("ETag"); got != e.Views["windows"].ETag || got == e.ETag {
			t.Fatalf("%s: ETag %s", q, got)
		}
		if rec.Header().Get("X-Min-Client-Version") != "1.0.0" {
			t.Fatalf("%s: no minimum version header", q)
		}
		var doc struct {
			Format    int               `json:"format"`
			ReleaseID int64             `json:"release_id"`
			Platform  string            `json:"platform"`
			Assets    []json.RawMessage `json:"assets"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Format != 2 || doc.ReleaseID != 9 || doc.Platform != "windows" || len(doc.Assets) != 2 {
			t.Fatalf("%s: %s", q, rec.Body)
		}
	}

	rec := serveQuery(h, "?platform=linux", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), viewShaB) || !strings.Contains(rec.Body.String(), viewShaA) {
		t.Fatalf("linux view: %s", rec.Body)
	}
	rec = serveQuery(h, "?format=2", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), viewShaB) || rec.Header().Get("ETag") != e.Assets.ETag {
		t.Fatalf("full format 2: %s", rec.Body)
	}
}

// TestManifestViewRevalidation: a view's own ETag gets a 304; the stored manifest's ETag
// does not validate a view, and a view's does not validate the stored manifest.
func TestManifestViewRevalidation(t *testing.T) {
	e := viewEntry(t)
	h := Manifest(holderWith(map[string]*manifest.Entry{"live": e}), nil, nil)
	if rec := serveQuery(h, "?platform=windows", e.Views["windows"].ETag); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("view 304: %d", rec.Code)
	}
	if rec := serveQuery(h, "?platform=windows", e.ETag); rec.Code != http.StatusOK {
		t.Fatalf("stored ETag validated a view: %d", rec.Code)
	}
	if rec := serveQuery(h, "", e.Views["windows"].ETag); rec.Code != http.StatusOK {
		t.Fatalf("view ETag validated the stored manifest: %d", rec.Code)
	}
}

// TestManifestQueryRefusals: an unknown platform or format, a platform with format 1, an
// empty platform and a repeated parameter are each a 400 validation_failed.
func TestManifestQueryRefusals(t *testing.T) {
	h := Manifest(holderWith(map[string]*manifest.Entry{"live": viewEntry(t)}), nil, nil)
	for _, q := range []string{
		"?platform=switch", "?platform=Windows", "?platform=", "?format=3", "?format=two",
		"?format=1&platform=windows", "?platform=windows&platform=linux", "?format=2&format=2",
	} {
		rec := serveQuery(h, q, "")
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "validation_failed" {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body)
		}
	}
}

// TestManifestViewNotLoaded: an entry without derived views (one built by hand, as in
// older tests) answers 503 for a view and still serves format 1.
func TestManifestViewNotLoaded(t *testing.T) {
	h := Manifest(holderWith(map[string]*manifest.Entry{
		"live": {Channel: "live", Body: []byte(`{}`), ETag: `"x"`},
	}), nil, nil)
	if rec := serveQuery(h, "?platform=windows", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("view: %d", rec.Code)
	}
	if rec := serveQuery(h, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("format 1: %d", rec.Code)
	}
}

// TestManifestQueryTable pins manifestQuery's negotiation table.
func TestManifestQueryTable(t *testing.T) {
	for _, tt := range []struct {
		q        string
		format   int
		platform string
		bad      bool
	}{
		{"", 1, "", false},
		{"format=1", 1, "", false},
		{"format=2", 2, "", false},
		{"platform=any", 2, "any", false},
		{"platform=ios&format=2", 2, "ios", false},
		{"format=1&platform=ios", 0, "", true},
		{"platform=nope", 0, "", true},
	} {
		req := httptest.NewRequest(http.MethodGet, "/x?"+tt.q, nil)
		f, p, problem := manifestQuery(req)
		if (problem != "") != tt.bad || (!tt.bad && (f != tt.format || p != tt.platform)) {
			t.Errorf("%q = %d %q %q", tt.q, f, p, problem)
		}
	}
}
