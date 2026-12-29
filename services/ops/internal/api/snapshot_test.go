package api_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

type snapFixture struct {
	handler http.HandlerFunc
	built   *snapshot.Built
	keys    map[servicekey.Role]string
	counts  func(result string) float64
}

func writeKey(t *testing.T, dir, name string) (string, string) {
	t.Helper()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	text := base64.RawURLEncoding.EncodeToString(raw)
	path := filepath.Join(dir, name+".key")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, text
}

func newSnapFixture(t *testing.T) *snapFixture {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range []servicekey.Role{servicekey.RoleGateway, servicekey.RoleAuth, servicekey.RoleSession, servicekey.RoleGameServer, "dashboard"} {
		paths[role], texts[role] = writeKey(t, dir, "ops_"+string(role))
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}
	f := &snapFixture{keys: texts}
	seed := snapshot.MaintenanceRow{Revision: 812, Mode: "off", Title: []byte(`{}`), Message: []byte(`{}`),
		UpdatedBy: "system", UpdatedAt: time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)}
	s, err := snapshot.Assemble(seed, nil, snapshot.UpdateGateRow{Gates: []byte(`[]`)})
	if err != nil {
		t.Fatal(err)
	}
	f.built = &snapshot.Built{Snapshot: s, BuiltAt: time.Now()}
	requests := api.NewSnapshotRequests()
	f.counts = func(result string) float64 { return testutil.ToFloat64(requests.WithLabelValues(result)) }
	f.handler = api.Snapshot(api.SnapshotDeps{
		Keys: keys,
		Current: func() (snapshot.Built, bool) {
			if f.built == nil {
				return snapshot.Built{}, false
			}
			return *f.built, true
		},
		Now:      func() time.Time { return time.Date(2026, 10, 25, 18, 0, 0, 0, time.FixedZone("JST", 9*3600)) },
		Requests: requests,
	})
	return f
}

func (f *snapFixture) get(header map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, api.SnapshotPath, nil)
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func code(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("not a COM-5 body: %s", w.Body)
	}
	return env.Error.Code
}

// TestSnapshotKeyChecksAre401403And200 is 02-ops-gates R4 and §18 manual step 1's
// first half.
func TestSnapshotKeyChecksAre401403And200(t *testing.T) {
	f := newSnapFixture(t)
	if w := f.get(nil); w.Code != http.StatusUnauthorized || code(t, w) != "unauthorized" {
		t.Errorf("no key: %d %s, want 401 unauthorized", w.Code, w.Body)
	}
	if w := f.get(map[string]string{"Authorization": "Bearer " + f.keys["dashboard"]}); w.Code != http.StatusForbidden || code(t, w) != "forbidden" {
		t.Errorf("another role's key: %d %s, want 403 forbidden", w.Code, w.Body)
	}
	// The optional game_server reader is admitted like the required enforcers.
	for _, role := range []servicekey.Role{servicekey.RoleGateway, servicekey.RoleAuth, servicekey.RoleSession, servicekey.RoleGameServer} {
		if w := f.get(map[string]string{"Authorization": "Bearer " + f.keys[role]}); w.Code != http.StatusOK {
			t.Errorf("%s key: %d, want 200", role, w.Code)
		}
	}
	if f.counts("401") != 1 || f.counts("403") != 1 || f.counts("200") != 4 {
		t.Errorf("ops_snapshot_requests_total: 401=%v 403=%v 200=%v", f.counts("401"), f.counts("403"), f.counts("200"))
	}
}

// TestSnapshotETagAnd304 is R7: a strong ETag naming the revision, a matching
// If-None-Match answers 304 with no body, and no-cache rides on both.
func TestSnapshotETagAnd304(t *testing.T) {
	f := newSnapFixture(t)
	auth := "Bearer " + f.keys[servicekey.RoleGateway]
	w := f.get(map[string]string{"Authorization": auth})
	if w.Code != http.StatusOK || w.Header().Get("ETag") != `"812"` || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("200: ETag %q Cache-Control %q", w.Header().Get("ETag"), w.Header().Get("Cache-Control"))
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	for _, inm := range []string{`"812"`, `W/"812"`, `"700", "812"`, `*`} {
		w := f.get(map[string]string{"Authorization": auth, "If-None-Match": inm})
		if w.Code != http.StatusNotModified || w.Body.Len() != 0 {
			t.Errorf("If-None-Match %s: %d with %d body bytes, want 304 and no body", inm, w.Code, w.Body.Len())
		}
		if w.Header().Get("ETag") != `"812"` || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("304 headers: ETag %q Cache-Control %q", w.Header().Get("ETag"), w.Header().Get("Cache-Control"))
		}
	}
	if w := f.get(map[string]string{"Authorization": auth, "If-None-Match": `"811"`}); w.Code != http.StatusOK {
		t.Errorf("a stale ETag got %d, want 200 with the new body", w.Code)
	}
	// Without a key there is no ETag either: nothing about the policy leaks.
	if w := f.get(map[string]string{"If-None-Match": `"812"`}); w.Code != http.StatusUnauthorized || w.Header().Get("ETag") != "" {
		t.Errorf("no key with If-None-Match: %d ETag %q, want 401 and no ETag", w.Code, w.Header().Get("ETag"))
	}
}

func TestSnapshotBodyCarriesUTCServerTimeAndTheRevision(t *testing.T) {
	f := newSnapFixture(t)
	w := f.get(map[string]string{"Authorization": "Bearer " + f.keys[servicekey.RoleSession]})
	var body struct {
		Schema     int    `json:"schema"`
		Revision   int64  `json:"revision"`
		ServerTime string `json:"server_time"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Schema != 1 || body.Revision != 812 || body.ServerTime != "2026-10-25T09:00:00Z" {
		t.Errorf("body = %+v, want schema 1, revision 812, server_time in UTC", body)
	}
}

func TestSnapshotBeforeTheFirstBuildIs503(t *testing.T) {
	f := newSnapFixture(t)
	f.built = nil
	if w := f.get(map[string]string{"Authorization": "Bearer " + f.keys[servicekey.RoleAuth]}); w.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first build: %d, want 503", w.Code)
	}
	if f.counts("503") != 1 {
		t.Error("the 503 was not counted")
	}
}
