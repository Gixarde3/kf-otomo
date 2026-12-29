package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

func TestIncludeArchived(t *testing.T) {
	for query, want := range map[string]bool{
		"": false, "include_archived=1": true, "include_archived=true": true,
		"include_archived=0": false, "include_archived=false": false, "include_archived=yes": false,
	} {
		r := httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
		if got := includeArchived(r); got != want {
			t.Errorf("includeArchived(%q) = %v, want %v", query, got, want)
		}
	}
}

func TestWriteArchivedIsA409WithAStableCode(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/x", nil)
	if !writeArchived(w, r, fmt.Errorf("wrapped: %w", store.ErrNamespaceArchived)) {
		t.Fatal("did not recognise ErrNamespaceArchived")
	}
	// Publish reports the offending namespace through a typed error that unwraps to it.
	if !writeArchived(httptest.NewRecorder(), r, &store.ArchivedTargetError{Namespace: "x"}) {
		t.Error("did not recognise ArchivedTargetError")
	}
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	if code, _ := errorEnvelope(t, w); code != "namespace_archived" {
		t.Errorf("code = %q, want namespace_archived", code)
	}
	if writeArchived(httptest.NewRecorder(), r, fmt.Errorf("boom")) {
		t.Error("claimed an unrelated error")
	}
}

// TestArchiveBodyValidation covers what is answered before the store is consulted: the
// body is optional, but when present it is a strict object with a bounded reason.
func TestArchiveBodyValidation(t *testing.T) {
	long := `{"reason":"` + strings.Repeat("x", maxArchiveReason+1) + `"}`
	for _, tt := range []struct {
		name, body string
		want       int
	}{
		{"unknown field", `{"why":"x"}`, http.StatusBadRequest},
		{"not json", `{`, http.StatusBadRequest},
		{"trailing data", `{} {}`, http.StatusBadRequest},
		{"reason too long", long, http.StatusBadRequest},
		// No store is configured here, so a request that passes validation reaches the
		// store check and is a 500: proof the body was accepted.
		{"no body", ``, http.StatusInternalServerError},
		{"empty object", `{}`, http.StatusInternalServerError},
		{"reason", `{"reason":"retired sample"}`, http.StatusInternalServerError},
		{"reason at limit", `{"reason":"` + strings.Repeat("x", maxArchiveReason) + `"}`, http.StatusInternalServerError},
	} {
		for _, path := range []string{archivePath, unarchivePath} {
			t.Run(tt.name+" "+path[strings.LastIndex(path, "/")+1:], func(t *testing.T) {
				h := (&Handlers{}).implemented()[http.MethodPost+" "+path]
				if h == nil {
					t.Fatalf("no handler registered for %s", path)
				}
				req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(tt.body))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != tt.want {
					t.Errorf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
				}
			})
		}
	}
}

func TestNamespaceItemCarriesArchiveState(t *testing.T) {
	at := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)

	active, _ := json.Marshal(namespaceItemFrom(store.Namespace{Name: "a"}))
	if !strings.Contains(string(active), `"archived_at":null`) || strings.Contains(string(active), "archive_reason") {
		t.Errorf("active item = %s, want archived_at null and no reason", active)
	}

	archived, _ := json.Marshal(namespaceItemFrom(store.Namespace{
		Name: "a", ArchivedAt: &at, ArchivedByName: "Ana", ArchiveReason: "sample",
	}))
	for _, want := range []string{`"archived_at":"2026-11-06T10:00:00Z"`, `"archived_by_name":"Ana"`, `"archive_reason":"sample"`} {
		if !strings.Contains(string(archived), want) {
			t.Errorf("archived item = %s, missing %s", archived, want)
		}
	}
}

func TestArchiveRoutesAreAdminOnly(t *testing.T) {
	want := map[string]bool{archivePath: false, unarchivePath: false}
	for _, rt := range Routes() {
		if rt.Method == http.MethodPost {
			if _, ok := want[rt.Path]; ok {
				want[rt.Path] = true
				if rt.MinRole != auth.RoleAdmin {
					t.Errorf("%s needs %v, want admin", rt.Path, rt.MinRole)
				}
			}
		}
	}
	for path, found := range want {
		if !found {
			t.Errorf("%s is not in the route table", path)
		}
	}
}

func TestReleaseResponseReportsSkippedArchived(t *testing.T) {
	with, _ := json.Marshal(releaseResponseFrom(store.Release{ReleaseID: 1, SkippedArchived: []string{"sample.old"}}))
	if !strings.Contains(string(with), `"skipped_archived":["sample.old"]`) {
		t.Errorf("promote response = %s, want skipped_archived", with)
	}
	without, _ := json.Marshal(releaseResponseFrom(store.Release{ReleaseID: 1}))
	if strings.Contains(string(without), "skipped_archived") {
		t.Errorf("ordinary release response = %s, want no skipped_archived", without)
	}
}
