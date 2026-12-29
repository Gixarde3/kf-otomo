package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

type suggestBody struct {
	Channel          string `json:"channel"`
	BaseReleaseID    int64  `json:"base_release_id"`
	NextVersion      string `json:"next_version"`
	SuggestedTitle   string `json:"suggested_title"`
	SuggestedMessage string `json:"suggested_message"`
	Changes          []struct {
		Namespace string   `json:"namespace"`
		Status    string   `json:"status"`
		Added     int      `json:"added"`
		Removed   int      `json:"removed"`
		Changed   int      `json:"changed"`
		Paths     []string `json:"paths"`
	} `json:"changes"`
	Warnings []string `json:"warnings"`
}

// TestReleaseSuggestOverTheLiveServer drives GET /releases/suggest against a real
// database: the role bars, validation, a diff between the head's version and the latest,
// and that no document value reaches the message.
func TestReleaseSuggestOverTheLiveServer(t *testing.T) {
	db := openTestDB(t)
	lockDevHead(t, db)
	original := devHead(t, db)
	t.Cleanup(func() { restoreDevHead(t, db, original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h := newHarness(t, nil, &api.Handlers{
		Store: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schemas: &schema.Cache{}, Blobs: blobs,
	})
	viewer := h.token(t, []string{"viewer"}, nil)
	liveOps := h.token(t, []string{"live_ops"}, nil)

	if r := h.do(t, h.public, http.MethodGet, "/api/admin/config/releases/suggest?channel=dev", ""); r.status != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", r.status)
	}
	for _, bad := range []string{"", "?channel=prod", "?channel=dev&versions=nope", "?channel=dev&versions=a:x"} {
		r := h.do(t, h.public, http.MethodGet, "/api/admin/config/releases/suggest"+bad, viewer)
		if r.status != http.StatusBadRequest {
			t.Errorf("%q = %d, want 400 (%s)", bad, r.status, r.body)
		}
	}

	ctx := context.Background()
	name := fmt.Sprintf("srv.suggest_%d", time.Now().UnixNano())
	actor, version, _ := publishFixture(t, db, blobs, name)

	// Publish version 1 so the head carries it.
	body := fmt.Sprintf(`{"base_release_id":%d,"versions":[{"namespace":%q,"version":%d}],"packs":[],"min_client_version":"1.4.0","message":"first"}`,
		original, name, version)
	if r := h.doJSON(t, http.MethodPost, "/api/admin/config/channels/dev/releases", liveOps, body); r.status != http.StatusCreated {
		t.Fatalf("publish = %d (%s)", r.status, r.body)
	}

	// Version 2 adds one key, changes one and removes none.
	saved, err := db.SaveDraft(ctx, name, []byte(`{"level":2,"apiToken":"SUPER-SECRET-VALUE","extra":true}`), 2, actor)
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	if _, err := db.CreateVersion(ctx, name, saved.Revision, "v2", actor, func(b []byte, _ int, _ []byte) ([]byte, string, error) {
		c, err := schema.Canonical(b)
		if err != nil {
			return nil, "", err
		}
		ref, err := blobs.PutBytes(ctx, c)
		if err != nil {
			return nil, "", err
		}
		return c, ref.SHA256, nil
	}); err != nil {
		t.Fatalf("CreateVersion: %v", err)
	}

	r := h.do(t, h.public, http.MethodGet, "/api/admin/config/releases/suggest?channel=dev", viewer)
	if r.status != http.StatusOK {
		t.Fatalf("suggest = %d (%s)", r.status, r.body)
	}
	if strings.Contains(r.body, "SUPER-SECRET-VALUE") {
		t.Fatalf("a document value leaked into the response: %s", r.body)
	}
	var got suggestBody
	if err := json.Unmarshal([]byte(r.body), &got); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if got.NextVersion != "1.4.0" || got.Channel != "dev" || got.BaseReleaseID == 0 {
		t.Errorf("version/base = %q/%d", got.NextVersion, got.BaseReleaseID)
	}
	found := false
	for _, c := range got.Changes {
		if c.Namespace != name {
			continue
		}
		found = true
		if c.Status != "changed" || c.Added != 2 || c.Changed != 1 || c.Removed != 0 {
			t.Errorf("change = %+v, want +2 / 1 changed", c)
		}
	}
	if !found {
		t.Fatalf("namespace %s missing from changes: %s", name, r.body)
	}

	// Pinning the namespace to the head's version leaves it out of the changes.
	pinned := h.do(t, h.public, http.MethodGet,
		fmt.Sprintf("/api/admin/config/releases/suggest?channel=dev&versions=%s:%d", name, version), viewer)
	var pin suggestBody
	_ = json.Unmarshal([]byte(pinned.body), &pin)
	for _, c := range pin.Changes {
		if c.Namespace == name {
			t.Errorf("pinned namespace still reported as changed: %+v", c)
		}
	}

	// A lowered minimum client version is a warning, never silent.
	low := h.do(t, h.public, http.MethodGet, "/api/admin/config/releases/suggest?channel=dev&min_client_version=1.0.0", viewer)
	var lowBody suggestBody
	_ = json.Unmarshal([]byte(low.body), &lowBody)
	warned := false
	for _, w := range lowBody.Warnings {
		warned = warned || strings.Contains(w, "Lowers the oldest allowed game version")
	}
	if lowBody.NextVersion != "1.0.0" || !warned {
		t.Errorf("lowered gate: version %q warnings %v", lowBody.NextVersion, lowBody.Warnings)
	}
}
